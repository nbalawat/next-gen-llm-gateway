// Command mcp-gateway is the MCP gateway data plane.
//
// Mounts the Streamable HTTP MCP ingress at /mcp. Upstream MCP servers
// are declared via a YAML manifest (default: /etc/mcp-gateway/upstreams.yaml,
// override via -upstreams). For v1 only stdio upstreams are supported;
// HTTP and SSE upstream transports come in a later phase.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/protocol"
	mcpreg "github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/registry"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/server"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/mcp/upstream/stdio"
)

type upstreamDecl struct {
	ID             string            `json:"id"`
	Transport      string            `json:"transport"`
	Argv           []string          `json:"argv,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	URL            string            `json:"url,omitempty"`
	SensitiveTools []string          `json:"sensitive_tools,omitempty"`
	DryRunTarget   string            `json:"dry_run_target,omitempty"`
}

func main() {
	addr := flag.String("addr", env("MCP_GATEWAY_ADDR", ":8090"), "HTTP listen address")
	manifestPath := flag.String("upstreams", env("MCP_GATEWAY_UPSTREAMS", ""), "path to JSON manifest of upstream MCP servers")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	gatewayInfo := protocol.Implementation{Name: "agent-mcp-gateway", Version: "0.1.0"}
	reg := mcpreg.New()
	dispatcher := server.NewDispatcher(reg)

	// Load and wire upstreams.
	if *manifestPath != "" {
		if err := loadAndWireUpstreams(*manifestPath, reg, dispatcher, logger); err != nil {
			logger.Error("upstreams init failed", "err", err)
			os.Exit(2)
		}
	} else {
		logger.Warn("no upstream manifest configured; gateway starts with empty registry",
			"set", "MCP_GATEWAY_UPSTREAMS or -upstreams=<path>")
	}

	// Bootstrap upstreams: Initialize + ListTools each so registry is populated.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := dispatcher.Bootstrap(ctx, gatewayInfo); err != nil {
		logger.Warn("dispatcher bootstrap had partial failures", "err", err)
	}
	logger.Info("upstreams bootstrapped",
		"servers", reg.ListServers(),
		"tools", len(reg.ListTools()),
	)

	mcp := server.NewServer(dispatcher, server.NewMemorySessionStore(), gatewayInfo, logger)

	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})
	mux.HandleFunc("/v1/registry", func(w http.ResponseWriter, _ *http.Request) {
		var tools []map[string]any
		for _, t := range reg.ListTools() {
			tools = append(tools, map[string]any{
				"server_id":      t.ServerID,
				"qualified_name": t.QualifiedName,
				"name":           t.Tool.Name,
				"description":    t.Tool.Description,
				"sensitive":      t.Sensitive,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"servers": reg.ListServers(),
			"tools":   tools,
		})
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		logger.Info("mcp-gateway listening", "addr", *addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutdown signal received; draining")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	if err := dispatcher.CloseAll(); err != nil {
		logger.Warn("closing upstreams", "err", err)
	}
	logger.Info("clean shutdown complete")
}

func loadAndWireUpstreams(path string, reg *mcpreg.Registry, d *server.Dispatcher, logger *slog.Logger) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read manifest %q: %w", path, err)
	}
	var manifest struct {
		Upstreams []upstreamDecl `json:"upstreams"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return fmt.Errorf("parse manifest %q: %w", path, err)
	}
	for _, u := range manifest.Upstreams {
		if u.ID == "" {
			return fmt.Errorf("manifest entry without id: %+v", u)
		}
		sensitive := map[string]bool{}
		for _, name := range u.SensitiveTools {
			sensitive[name] = true
		}
		switch strings.ToLower(u.Transport) {
		case "stdio":
			if len(u.Argv) == 0 {
				return fmt.Errorf("stdio upstream %q needs argv", u.ID)
			}
			env := osEnvWithOverlay(u.Env)
			client, _, err := stdio.NewSubprocessClient(context.Background(), u.Argv, env, stdio.Config{Logger: logger.With("server", u.ID)})
			if err != nil {
				return fmt.Errorf("upstream %q: %w", u.ID, err)
			}
			reg.RegisterServer(mcpreg.UpstreamServer{
				ID:             u.ID,
				Transport:      mcpreg.TransportStdio,
				Argv:           u.Argv,
				SensitiveTools: sensitive,
				DryRunTarget:   u.DryRunTarget,
			})
			d.Clients[u.ID] = client
		default:
			return fmt.Errorf("upstream %q: transport %q not yet supported", u.ID, u.Transport)
		}
	}
	return nil
}

func osEnvWithOverlay(overlay map[string]string) []string {
	env := os.Environ()
	for k, v := range overlay {
		env = append(env, k+"="+v)
	}
	return env
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
