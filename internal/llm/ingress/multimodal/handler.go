// Package multimodal serves the gateway's three non-chat OpenAI-
// compatible endpoints: /v1/audio/transcriptions, /v1/audio/speech,
// and /v1/images/generations.
package multimodal

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	mm "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/multimodal"
)

// Resolvers selects the backing adapter for each modality and model.
type Resolvers struct {
	Transcriber func(model string) (mm.Transcriber, error)
	Speaker     func(model string) (mm.Speaker, error)
	Generator   func(model string) (mm.Generator, error)
}

// Handler is the http.Handler factory.
type Handler struct {
	R Resolvers
}

func NewHandler(r Resolvers) *Handler { return &Handler{R: r} }

// Routes returns method-and-path → http.Handler mappings the caller
// can mount into a ServeMux.
func (h *Handler) Routes() map[string]http.Handler {
	return map[string]http.Handler{
		"POST /v1/audio/transcriptions": http.HandlerFunc(h.transcriptions),
		"POST /v1/audio/speech":         http.HandlerFunc(h.speech),
		"POST /v1/images/generations":   http.HandlerFunc(h.images),
	}
}

// Mount installs the routes on the supplied mux. Uses Go 1.22+ pattern
// matching ("METHOD /path") so method routing is enforced.
func (h *Handler) Mount(mux *http.ServeMux) {
	for pattern, hh := range h.Routes() {
		mux.Handle(pattern, hh)
	}
}

// ---- /v1/audio/transcriptions ----

func (h *Handler) transcriptions(w http.ResponseWriter, r *http.Request) {
	const maxAudioBytes = 50 << 20 // 50 MiB cap
	if err := r.ParseMultipartForm(maxAudioBytes); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	model := r.FormValue("model")
	if model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "file is required")
		return
	}
	defer file.Close()
	audio, err := io.ReadAll(io.LimitReader(file, maxAudioBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read_error", err.Error())
		return
	}
	req := &mm.TranscribeRequest{
		Model:          model,
		Audio:          audio,
		AudioFilename:  header.Filename,
		Language:       r.FormValue("language"),
		Prompt:         r.FormValue("prompt"),
		ResponseFormat: r.FormValue("response_format"),
		User:           r.FormValue("user"),
	}
	if t := r.FormValue("temperature"); t != "" {
		f, err := strconv.ParseFloat(t, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "temperature: "+err.Error())
			return
		}
		req.Temperature = &f
	}

	tr, err := h.R.Transcriber(model)
	if err != nil {
		writeError(w, http.StatusNotFound, "model_not_found", err.Error())
		return
	}
	resp, err := tr.Transcribe(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}

	if req.ResponseFormat == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, resp.Text)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"text":     resp.Text,
		"language": resp.Language,
		"duration": resp.Duration,
	})
}

// ---- /v1/audio/speech ----

func (h *Handler) speech(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read_error", err.Error())
		return
	}
	var in struct {
		Model          string  `json:"model"`
		Input          string  `json:"input"`
		Voice          string  `json:"voice"`
		ResponseFormat string  `json:"response_format,omitempty"`
		Speed          float64 `json:"speed,omitempty"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if in.Model == "" || in.Input == "" || in.Voice == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "model, input, voice are required")
		return
	}
	sp, err := h.R.Speaker(in.Model)
	if err != nil {
		writeError(w, http.StatusNotFound, "model_not_found", err.Error())
		return
	}
	resp, err := sp.Speak(r.Context(), &mm.SpeakRequest{
		Model:          in.Model,
		Input:          in.Input,
		Voice:          in.Voice,
		ResponseFormat: in.ResponseFormat,
		Speed:          in.Speed,
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	ct := resp.ContentType
	if ct == "" {
		ct = contentTypeForFormat(in.ResponseFormat)
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resp.Audio)
}

// ---- /v1/images/generations ----

func (h *Handler) images(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read_error", err.Error())
		return
	}
	var in struct {
		Model          string `json:"model"`
		Prompt         string `json:"prompt"`
		N              int    `json:"n,omitempty"`
		Size           string `json:"size,omitempty"`
		Quality        string `json:"quality,omitempty"`
		Style          string `json:"style,omitempty"`
		ResponseFormat string `json:"response_format,omitempty"`
		User           string `json:"user,omitempty"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if in.Model == "" || in.Prompt == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "model and prompt are required")
		return
	}
	gen, err := h.R.Generator(in.Model)
	if err != nil {
		writeError(w, http.StatusNotFound, "model_not_found", err.Error())
		return
	}
	resp, err := gen.GenerateImage(r.Context(), &mm.ImageRequest{
		Model: in.Model, Prompt: in.Prompt, N: in.N,
		Size: in.Size, Quality: in.Quality, Style: in.Style,
		ResponseFormat: in.ResponseFormat, User: in.User,
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	data := make([]map[string]any, len(resp.Images))
	for i, img := range resp.Images {
		item := map[string]any{}
		if img.URL != "" {
			item["url"] = img.URL
		}
		if img.B64JSON != "" {
			item["b64_json"] = img.B64JSON
		}
		if img.RevisedPrompt != "" {
			item["revised_prompt"] = img.RevisedPrompt
		}
		data[i] = item
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"created": resp.Created,
		"data":    data,
	})
}

func contentTypeForFormat(format string) string {
	switch format {
	case "opus":
		return "audio/opus"
	case "aac":
		return "audio/aac"
	case "flac":
		return "audio/flac"
	case "wav":
		return "audio/wav"
	case "pcm":
		return "audio/pcm"
	case "", "mp3":
		return "audio/mpeg"
	}
	return "application/octet-stream"
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"type": code, "message": message},
	})
}

// FixedResolvers returns a Resolvers struct where the same instance
// serves any model — useful when a single OpenAICompat adapter handles
// everything (the typical deployment).
func FixedResolvers(adapter *mm.OpenAICompat) Resolvers {
	return Resolvers{
		Transcriber: func(_ string) (mm.Transcriber, error) {
			if adapter == nil {
				return nil, fmt.Errorf("no transcriber configured")
			}
			return adapter, nil
		},
		Speaker: func(_ string) (mm.Speaker, error) {
			if adapter == nil {
				return nil, fmt.Errorf("no speaker configured")
			}
			return adapter, nil
		},
		Generator: func(_ string) (mm.Generator, error) {
			if adapter == nil {
				return nil, fmt.Errorf("no image generator configured")
			}
			return adapter, nil
		},
	}
}
