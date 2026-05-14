package multimodal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTranscriberServer(t *testing.T) (string, *transcribeCapture) {
	t.Helper()
	cap := &transcribeCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct := r.Header.Get("Content-Type")
		mt, params, err := mime.ParseMediaType(ct)
		if err != nil || mt != "multipart/form-data" {
			t.Errorf("expected multipart/form-data, got %q", ct)
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("read part: %v", err)
			}
			body, _ := io.ReadAll(part)
			switch part.FormName() {
			case "model":
				cap.model = string(body)
			case "file":
				cap.fileBytes = body
				cap.fileName = part.FileName()
			case "language":
				cap.language = string(body)
			}
			_ = part.Close()
		}
		_, _ = w.Write([]byte(`{"text":"hello world","language":"en","duration":1.2}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, cap
}

type transcribeCapture struct {
	model     string
	language  string
	fileBytes []byte
	fileName  string
}

func TestTranscribe_PostsRealMultipart(t *testing.T) {
	url, cap := newTranscriberServer(t)
	a := NewOpenAICompat(OpenAICompatConfig{BaseURL: url})
	resp, err := a.Transcribe(context.Background(), &TranscribeRequest{
		Model:         "whisper-1",
		Audio:         []byte("RIFF\x00\x00\x00\x00WAVE..."),
		AudioFilename: "voice.wav",
		Language:      "en",
	})
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if resp.Text != "hello world" {
		t.Errorf("text: %q", resp.Text)
	}
	if cap.model != "whisper-1" {
		t.Errorf("model field: %q", cap.model)
	}
	if cap.fileName != "voice.wav" {
		t.Errorf("file name: %q", cap.fileName)
	}
	if !strings.HasPrefix(string(cap.fileBytes), "RIFF") {
		t.Errorf("file bytes lost: %q", cap.fileBytes[:8])
	}
	if cap.language != "en" {
		t.Errorf("language: %q", cap.language)
	}
}

func TestTranscribe_TextResponseFormat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("just plain text\n"))
	}))
	t.Cleanup(srv.Close)
	a := NewOpenAICompat(OpenAICompatConfig{BaseURL: srv.URL})
	resp, err := a.Transcribe(context.Background(), &TranscribeRequest{
		Model:          "whisper-1",
		Audio:          []byte("..."),
		ResponseFormat: "text",
	})
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if resp.Text != "just plain text" {
		t.Errorf("text: %q", resp.Text)
	}
}

func TestTranscribe_RejectsEmpty(t *testing.T) {
	a := NewOpenAICompat(OpenAICompatConfig{})
	if _, err := a.Transcribe(context.Background(), &TranscribeRequest{Audio: []byte("x")}); err == nil {
		t.Error("expected error on missing model")
	}
	if _, err := a.Transcribe(context.Background(), &TranscribeRequest{Model: "m"}); err == nil {
		t.Error("expected error on missing audio")
	}
}

func TestSpeak_ReturnsAudioBytes(t *testing.T) {
	canned := []byte{0xff, 0xfb, 0x90, 0x00} // MP3 frame header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var got map[string]any
		_ = json.Unmarshal(body, &got)
		if got["model"] != "tts-1" || got["voice"] != "alloy" {
			t.Errorf("body: %v", got)
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(canned)
	}))
	t.Cleanup(srv.Close)
	a := NewOpenAICompat(OpenAICompatConfig{BaseURL: srv.URL})
	resp, err := a.Speak(context.Background(), &SpeakRequest{
		Model: "tts-1", Input: "hi", Voice: "alloy",
	})
	if err != nil {
		t.Fatalf("speak: %v", err)
	}
	if resp.ContentType != "audio/mpeg" {
		t.Errorf("content-type: %q", resp.ContentType)
	}
	if string(resp.Audio) != string(canned) {
		t.Errorf("audio bytes mismatch")
	}
}

func TestSpeak_RejectsEmpty(t *testing.T) {
	a := NewOpenAICompat(OpenAICompatConfig{})
	if _, err := a.Speak(context.Background(), &SpeakRequest{Input: "x", Voice: "v"}); err == nil {
		t.Error("missing model: should error")
	}
}

func TestGenerateImage_ParsesBothURLAndB64(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
            "created": 1700000000,
            "data": [
                {"url": "https://x/1.png", "revised_prompt": "rev1"},
                {"b64_json": "iVBORw0KGgo="}
            ]
        }`))
	}))
	t.Cleanup(srv.Close)
	a := NewOpenAICompat(OpenAICompatConfig{BaseURL: srv.URL})
	resp, err := a.GenerateImage(context.Background(), &ImageRequest{
		Model: "dall-e-3", Prompt: "an enterprise diagram", N: 2,
	})
	if err != nil {
		t.Fatalf("image: %v", err)
	}
	if len(resp.Images) != 2 {
		t.Fatalf("images: %d", len(resp.Images))
	}
	if resp.Images[0].URL != "https://x/1.png" || resp.Images[0].RevisedPrompt != "rev1" {
		t.Errorf("image 0: %+v", resp.Images[0])
	}
	if resp.Images[1].B64JSON != "iVBORw0KGgo=" {
		t.Errorf("image 1: %+v", resp.Images[1])
	}
}

func TestAPIError_Propagates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	}))
	t.Cleanup(srv.Close)
	a := NewOpenAICompat(OpenAICompatConfig{BaseURL: srv.URL})
	_, err := a.GenerateImage(context.Background(), &ImageRequest{Model: "x", Prompt: "p"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 429 {
		t.Errorf("expected APIError 429, got %v", err)
	}
}
