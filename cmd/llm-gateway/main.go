// Command llm-gateway is the LLM gateway data plane.
//
// Wired components:
//   - Ingress: Anthropic Messages (/v1/messages), OpenAI Chat Completions
//     (/v1/chat/completions), OpenAI Embeddings (/v1/embeddings).
//   - Auth middleware: HS256 JWT verification, mTLS via XFCC header.
//   - Adapters: Anthropic, OpenAI, Gemini, Ollama (configured per env var).
//   - Router: alias resolution with failover + commit-on-first-token.
//   - PII filter chain (regex + Luhn), capability check, audit log.
//
// Configuration is via environment variables; switching to YAML is a
// later phase. Providers are enabled when their API keys are set, or
// when a reachable Ollama URL is configured for local-first workflows.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/nbalawat/agent-mcp-llm-gateway/internal/audit"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/auth"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/anthropic"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/gemini"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/ollama"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/adapters/openai"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/embeddings"
	anthropicingress "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/ingress/anthropic"
	embedingress "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/ingress/embeddings"
	openaiingress "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/ingress/openai"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/router"
	"github.com/nbalawat/agent-mcp-llm-gateway/internal/registry"
)

func main() {
	addr := flag.String("addr", env("LLM_GATEWAY_ADDR", ":8080"), "HTTP listen address")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	// Build provider adapters.
	providers, providerNames := buildProviders(logger)
	reg := buildRegistry(providerNames)
	rt := router.New(reg, providers...)

	// Build the embeddings resolver (separate from chat dispatch).
	embedResolver := buildEmbeddingResolver(logger)

	// Audit sink: in-memory for v1; Postgres in a later phase.
	auditSink := audit.NewMemorySink()
	auditRecorder := audit.NewRecorder(auditSink)

	// Auth middleware: HS256 JWT (operator supplies secret via env).
	authMW := buildAuthMiddleware()

	logger.Info("gateway configured",
		"providers", providerNames,
		"aliases", reg.List(),
		"auth_required", authMW.RequireAuth,
	)

	mux := http.NewServeMux()
	mux.Handle("/v1/messages", authMW.Wrap(auditWrap(auditRecorder, "/v1/messages", anthropicingress.NewHandler(rt))))
	mux.Handle("/v1/chat/completions", authMW.Wrap(auditWrap(auditRecorder, "/v1/chat/completions", openaiingress.NewHandler(rt))))
	mux.Handle("/v1/embeddings", authMW.Wrap(auditWrap(auditRecorder, "/v1/embeddings", embedingress.NewHandler(embedResolver))))

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})
	mux.HandleFunc("/v1/registry", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := json.Marshal(map[string]any{
			"aliases":   reg.List(),
			"providers": providerNames,
		})
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/v1/audit", func(w http.ResponseWriter, r *http.Request) {
		// Diagnostic endpoint: dumps the audit chain as NDJSON. In prod
		// this is replaced by SIEM export.
		events, _ := auditSink.Read(r.Context(), 0, 0)
		w.Header().Set("Content-Type", "application/x-ndjson")
		enc := json.NewEncoder(w)
		for _, e := range events {
			_ = enc.Encode(e)
		}
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		logger.Info("llm-gateway listening", "addr", *addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutdown signal received; draining")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown error", "err", err)
		os.Exit(1)
	}
	logger.Info("clean shutdown complete")
}

// auditWrap wraps a Handler with a deferred audit-record call. v1
// records only the request-arrival event; the full lifecycle (resolved
// model, cost, outcome) requires plumbing through the dispatcher.
func auditWrap(rec *audit.Recorder, route string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ev := rec.RequestStart(r.Context(), audit.BodyDigestHeader(r), route)
		start := time.Now()
		// Run the handler.
		sw := &statusRecorder{ResponseWriter: w, code: 200}
		next.ServeHTTP(sw, r)
		ev.LatencyMillis = time.Since(start).Milliseconds()
		switch {
		case sw.code >= 500:
			ev.Outcome = audit.OutcomeUpstreamError
		case sw.code == http.StatusUnprocessableEntity:
			ev.Outcome = audit.OutcomeCapabilityRefused
		case sw.code == http.StatusUnauthorized:
			ev.Outcome = audit.OutcomePolicyDenied
		case sw.code >= 400:
			ev.Outcome = audit.Outcome("client_error")
		default:
			ev.Outcome = audit.OutcomeOK
		}
		if _, err := rec.Record(r.Context(), ev); err != nil {
			slog.Default().Warn("audit write failed", "err", err)
		}
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(c int) {
	s.code = c
	s.ResponseWriter.WriteHeader(c)
}

func buildProviders(logger *slog.Logger) ([]adapters.Provider, []string) {
	var ps []adapters.Provider
	var names []string

	if k := os.Getenv("ANTHROPIC_API_KEY"); k != "" {
		ps = append(ps, anthropic.New(anthropic.Config{APIKey: k}))
		names = append(names, "anthropic-direct")
		logger.Info("provider enabled", "name", "anthropic-direct")
	}
	if k := os.Getenv("OPENAI_API_KEY"); k != "" {
		ps = append(ps, openai.New(openai.Config{APIKey: k}))
		names = append(names, "openai-direct")
		logger.Info("provider enabled", "name", "openai-direct")
	}
	if k := os.Getenv("GEMINI_API_KEY"); k != "" {
		ps = append(ps, gemini.New(gemini.Config{APIKey: k}))
		names = append(names, "gemini-aistudio")
		logger.Info("provider enabled", "name", "gemini-aistudio")
	}
	if u := os.Getenv("OLLAMA_HOST"); u != "" {
		ps = append(ps, ollama.New(ollama.Config{BaseURL: u}))
		names = append(names, "ollama")
		logger.Info("provider enabled", "name", "ollama", "url", u)
	} else if !strings.EqualFold(os.Getenv("LLM_GATEWAY_SKIP_DEFAULT_OLLAMA"), "true") {
		ps = append(ps, ollama.New(ollama.Config{}))
		names = append(names, "ollama")
		logger.Info("provider enabled", "name", "ollama", "url", "http://localhost:11434 (default)")
	}

	if len(ps) == 0 {
		logger.Warn("no providers configured; the gateway will return 404 on every model request",
			"hint", "set ANTHROPIC_API_KEY, OPENAI_API_KEY, GEMINI_API_KEY, or run Ollama locally")
	}

	return ps, names
}

func buildEmbeddingResolver(logger *slog.Logger) embedingress.Resolver {
	byModel := map[string]embeddings.Embedder{}
	var fallback embeddings.Embedder

	if k := os.Getenv("OPENAI_API_KEY"); k != "" {
		e := embeddings.NewOpenAICompat(embeddings.OpenAICompatConfig{
			APIKey:       k,
			ProviderName: "openai-embeddings",
		})
		for _, m := range []string{
			"text-embedding-3-small", "text-embedding-3-large", "text-embedding-ada-002",
		} {
			byModel[m] = e
		}
		fallback = e
		logger.Info("embeddings provider enabled", "name", "openai-embeddings")
	}
	if u := os.Getenv("OLLAMA_HOST"); u != "" {
		e := embeddings.NewOpenAICompat(embeddings.OpenAICompatConfig{
			BaseURL:      u,
			ProviderName: "ollama-embeddings",
		})
		for _, m := range []string{"nomic-embed-text", "mxbai-embed-large"} {
			byModel[m] = e
		}
		if fallback == nil {
			fallback = e
		}
		logger.Info("embeddings provider enabled", "name", "ollama-embeddings", "url", u)
	}

	return embedingress.NewModelMappedResolver(byModel, fallback)
}

func buildAuthMiddleware() *auth.Middleware {
	secret := os.Getenv("GATEWAY_JWT_SECRET")
	require := strings.EqualFold(os.Getenv("GATEWAY_REQUIRE_AUTH"), "true")
	var v auth.Verifier
	if secret != "" {
		v = &auth.HS256Verifier{
			Secret:   []byte(secret),
			Issuer:   os.Getenv("GATEWAY_JWT_ISSUER"),
			Audience: os.Getenv("GATEWAY_JWT_AUDIENCE"),
		}
	}
	return &auth.Middleware{Verifier: v, RequireAuth: require}
}

func buildRegistry(enabled []string) *registry.MemoryRegistry {
	en := map[string]bool{}
	for _, n := range enabled {
		en[n] = true
	}
	filter := func(rs ...registry.Resolution) []registry.Resolution {
		out := rs[:0]
		for _, r := range rs {
			if en[r.Provider] {
				out = append(out, r)
			}
		}
		return out
	}

	reg := registry.NewMemoryRegistry()

	if rs := filter(
		registry.Resolution{Provider: "anthropic-direct", Model: "claude-opus-4-7"},
		registry.Resolution{Provider: "openai-direct", Model: "o3"},
		registry.Resolution{Provider: "gemini-aistudio", Model: "gemini-2.5-pro"},
	); len(rs) > 0 {
		reg.Add(registry.ModelEntry{
			Alias:       "tier-1-reasoning",
			Resolutions: rs,
			Price: map[string]registry.Price{
				"anthropic-direct/claude-opus-4-7": {InputPerMTok: 15.00, OutputPerMTok: 75.00, Currency: "USD"},
				"openai-direct/o3":                 {InputPerMTok: 60.00, OutputPerMTok: 240.00, Currency: "USD"},
				"gemini-aistudio/gemini-2.5-pro":   {InputPerMTok: 1.25, OutputPerMTok: 10.00, Currency: "USD"},
			},
		})
	}

	if rs := filter(
		registry.Resolution{Provider: "anthropic-direct", Model: "claude-haiku-4-5"},
		registry.Resolution{Provider: "openai-direct", Model: "gpt-4o-mini"},
		registry.Resolution{Provider: "gemini-aistudio", Model: "gemini-2.5-flash"},
		registry.Resolution{Provider: "ollama", Model: "llama3.1"},
	); len(rs) > 0 {
		reg.Add(registry.ModelEntry{
			Alias:       "fast-chat",
			Resolutions: rs,
		})
	}

	if rs := filter(registry.Resolution{Provider: "ollama", Model: "llama3.1"}); len(rs) > 0 {
		reg.Add(registry.ModelEntry{Alias: "local-only", Resolutions: rs})
	}

	for _, pname := range enabled {
		switch pname {
		case "anthropic-direct":
			for _, m := range []string{"claude-opus-4-7", "claude-sonnet-4-6", "claude-haiku-4-5"} {
				reg.Add(registry.ModelEntry{Alias: m, Resolutions: []registry.Resolution{{Provider: pname, Model: m}}})
			}
		case "openai-direct":
			for _, m := range []string{"gpt-4o", "gpt-4o-mini", "o3", "o3-mini"} {
				reg.Add(registry.ModelEntry{Alias: m, Resolutions: []registry.Resolution{{Provider: pname, Model: m}}})
			}
		case "gemini-aistudio":
			for _, m := range []string{"gemini-2.5-pro", "gemini-2.5-flash"} {
				reg.Add(registry.ModelEntry{Alias: m, Resolutions: []registry.Resolution{{Provider: pname, Model: m}}})
			}
		case "ollama":
			for _, m := range []string{"llama3.1", "llava"} {
				reg.Add(registry.ModelEntry{Alias: m, Resolutions: []registry.Resolution{{Provider: pname, Model: m}}})
			}
		}
	}

	return reg
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
