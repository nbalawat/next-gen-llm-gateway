// Package multimodal handles non-chat OpenAI-compatible endpoints:
// audio transcription, text-to-speech, and image generation. Each
// surface has its own request/response shape (different from chat
// completions) and a corresponding real OpenAI-compatible adapter.
//
// The adapters target OpenAI's wire format because it is the de-facto
// standard mirrored by Ollama (audio: yes; image: limited), local
// TTS services (Coqui, Bark via OpenAI-compat wrappers), and other
// providers. Each adapter is configured with a BaseURL + APIKey just
// like the chat adapter.
package multimodal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

// ---- Transcription (Whisper-style) ----

// TranscribeRequest is the in-gateway shape for /v1/audio/transcriptions.
type TranscribeRequest struct {
	Model          string
	Audio          []byte
	AudioFilename  string // optional, used in the multipart filename
	Language       string
	Prompt         string
	ResponseFormat string // "json", "text", "verbose_json", "srt", "vtt"
	Temperature    *float64
	User           string
}

// TranscribeResponse mirrors OpenAI's response. Text is always present.
type TranscribeResponse struct {
	Text     string  `json:"text"`
	Language string  `json:"language,omitempty"`
	Duration float64 `json:"duration,omitempty"`
}

// Transcriber is implemented by any provider that produces text from audio.
type Transcriber interface {
	Name() string
	Transcribe(ctx context.Context, req *TranscribeRequest) (*TranscribeResponse, error)
}

// ---- Speech (TTS) ----

// SpeakRequest is the in-gateway shape for /v1/audio/speech.
type SpeakRequest struct {
	Model          string
	Input          string
	Voice          string  // e.g. "alloy", "echo", "fable", "onyx", "nova", "shimmer"
	ResponseFormat string  // "mp3", "opus", "aac", "flac", "wav", "pcm"
	Speed          float64 // 0.25 - 4.0
}

// SpeakResponse carries the raw audio bytes plus content-type metadata.
type SpeakResponse struct {
	Audio       []byte
	ContentType string
}

// Speaker is implemented by any provider that produces audio from text.
type Speaker interface {
	Name() string
	Speak(ctx context.Context, req *SpeakRequest) (*SpeakResponse, error)
}

// ---- Image generation ----

// ImageRequest is the in-gateway shape for /v1/images/generations.
type ImageRequest struct {
	Model          string
	Prompt         string
	N              int    // number of images; default 1
	Size           string // e.g. "1024x1024", "1792x1024", "1024x1792"
	Quality        string // "standard" or "hd"
	Style          string // "vivid" or "natural"
	ResponseFormat string // "url" or "b64_json"
	User           string
}

// ImageResponse carries one or more generated images.
type ImageResponse struct {
	Created int64
	Images  []ImageItem
}

// ImageItem is either a URL or a base64-encoded blob.
type ImageItem struct {
	URL           string
	B64JSON       string
	RevisedPrompt string
}

// Generator is implemented by any provider that produces images from text.
type Generator interface {
	Name() string
	GenerateImage(ctx context.Context, req *ImageRequest) (*ImageResponse, error)
}

// ---- OpenAI-compatible adapter ----

// OpenAICompatConfig configures the adapter.
type OpenAICompatConfig struct {
	APIKey       string
	BaseURL      string // default "https://api.openai.com"
	HTTPClient   *http.Client
	ProviderName string // default "openai-multimodal"
}

// OpenAICompat is a real adapter implementing Transcriber, Speaker, and Generator.
type OpenAICompat struct {
	cfg    OpenAICompatConfig
	client *http.Client
}

// NewOpenAICompat constructs the adapter.
func NewOpenAICompat(cfg OpenAICompatConfig) *OpenAICompat {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.openai.com"
	}
	if cfg.ProviderName == "" {
		cfg.ProviderName = "openai-multimodal"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Minute}
	}
	return &OpenAICompat{cfg: cfg, client: cfg.HTTPClient}
}

func (a *OpenAICompat) Name() string { return a.cfg.ProviderName }

// Transcribe submits a multipart/form-data request to /v1/audio/transcriptions.
func (a *OpenAICompat) Transcribe(ctx context.Context, req *TranscribeRequest) (*TranscribeResponse, error) {
	if req.Model == "" {
		return nil, errors.New("multimodal: model required")
	}
	if len(req.Audio) == 0 {
		return nil, errors.New("multimodal: audio bytes required")
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := writeFormField(mw, "model", req.Model); err != nil {
		return nil, err
	}
	if req.Language != "" {
		_ = writeFormField(mw, "language", req.Language)
	}
	if req.Prompt != "" {
		_ = writeFormField(mw, "prompt", req.Prompt)
	}
	if req.ResponseFormat != "" {
		_ = writeFormField(mw, "response_format", req.ResponseFormat)
	}
	if req.Temperature != nil {
		_ = writeFormField(mw, "temperature", fmt.Sprintf("%g", *req.Temperature))
	}
	if req.User != "" {
		_ = writeFormField(mw, "user", req.User)
	}
	filename := req.AudioFilename
	if filename == "" {
		filename = "audio.bin"
	}
	hdr := textproto.MIMEHeader{}
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	hdr.Set("Content-Type", "application/octet-stream")
	fw, err := mw.CreatePart(hdr)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(req.Audio); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	url := strings.TrimRight(a.cfg.BaseURL, "/") + "/v1/audio/transcriptions"
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &buf)
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", mw.FormDataContentType())
	if a.cfg.APIKey != "" {
		hr.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)
	}
	resp, err := a.client.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("multimodal: transcribe do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(errBody)}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	// response_format=text returns plain text; default is JSON.
	if req.ResponseFormat == "text" {
		return &TranscribeResponse{Text: strings.TrimSpace(string(raw))}, nil
	}
	var out TranscribeResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("multimodal: transcribe parse: %w", err)
	}
	return &out, nil
}

// Speak posts a JSON body to /v1/audio/speech and returns the raw audio bytes.
func (a *OpenAICompat) Speak(ctx context.Context, req *SpeakRequest) (*SpeakResponse, error) {
	if req.Model == "" || req.Input == "" || req.Voice == "" {
		return nil, errors.New("multimodal: model, input, voice required")
	}
	body, err := json.Marshal(map[string]any{
		"model":           req.Model,
		"input":           req.Input,
		"voice":           req.Voice,
		"response_format": nonEmptyStr(req.ResponseFormat, "mp3"),
		"speed":           nonZeroFloat(req.Speed, 1.0),
	})
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(a.cfg.BaseURL, "/") + "/v1/audio/speech"
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	if a.cfg.APIKey != "" {
		hr.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)
	}
	resp, err := a.client.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("multimodal: speak do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(errBody)}
	}
	audio, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &SpeakResponse{Audio: audio, ContentType: resp.Header.Get("Content-Type")}, nil
}

// GenerateImage posts a JSON body to /v1/images/generations.
func (a *OpenAICompat) GenerateImage(ctx context.Context, req *ImageRequest) (*ImageResponse, error) {
	if req.Model == "" || req.Prompt == "" {
		return nil, errors.New("multimodal: model and prompt required")
	}
	payload := map[string]any{
		"model":  req.Model,
		"prompt": req.Prompt,
	}
	if req.N > 0 {
		payload["n"] = req.N
	}
	if req.Size != "" {
		payload["size"] = req.Size
	}
	if req.Quality != "" {
		payload["quality"] = req.Quality
	}
	if req.Style != "" {
		payload["style"] = req.Style
	}
	if req.ResponseFormat != "" {
		payload["response_format"] = req.ResponseFormat
	}
	if req.User != "" {
		payload["user"] = req.User
	}
	body, _ := json.Marshal(payload)

	url := strings.TrimRight(a.cfg.BaseURL, "/") + "/v1/images/generations"
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	if a.cfg.APIKey != "" {
		hr.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)
	}
	resp, err := a.client.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("multimodal: image do: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &APIError{StatusCode: resp.StatusCode, Body: string(errBody)}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var wire struct {
		Created int64 `json:"created"`
		Data    []struct {
			URL           string `json:"url,omitempty"`
			B64JSON       string `json:"b64_json,omitempty"`
			RevisedPrompt string `json:"revised_prompt,omitempty"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("multimodal: image parse: %w", err)
	}
	out := &ImageResponse{Created: wire.Created, Images: make([]ImageItem, len(wire.Data))}
	for i, d := range wire.Data {
		out.Images[i] = ImageItem{URL: d.URL, B64JSON: d.B64JSON, RevisedPrompt: d.RevisedPrompt}
	}
	return out, nil
}

// APIError mirrors the chat-adapter error type.
type APIError struct {
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("multimodal: api error %d: %s", e.StatusCode, e.Body)
}

func (e *APIError) HTTPStatus() int { return e.StatusCode }

func writeFormField(mw *multipart.Writer, name, value string) error {
	fw, err := mw.CreateFormField(name)
	if err != nil {
		return err
	}
	_, err = io.WriteString(fw, value)
	return err
}

func nonEmptyStr(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

func nonZeroFloat(v, fallback float64) float64 {
	if v != 0 {
		return v
	}
	return fallback
}

// Compile-time assertions.
var _ Transcriber = (*OpenAICompat)(nil)
var _ Speaker = (*OpenAICompat)(nil)
var _ Generator = (*OpenAICompat)(nil)
