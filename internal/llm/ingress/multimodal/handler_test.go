package multimodal

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mm "github.com/nbalawat/agent-mcp-llm-gateway/internal/llm/multimodal"
)

// newRealAdapter spins a real httptest.Server that mimics OpenAI's
// multimodal endpoints (separate handlers per path) and returns a real
// OpenAICompat adapter pointed at it.
func newRealAdapter(t *testing.T) *mm.OpenAICompat {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"transcribed text","language":"en"}`))
		case "/v1/audio/speech":
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte{0xff, 0xfb, 0x90, 0x00})
		case "/v1/images/generations":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1700000000,"data":[{"url":"https://x/1.png"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return mm.NewOpenAICompat(mm.OpenAICompatConfig{BaseURL: srv.URL})
}

func mountIngress(t *testing.T, adapter *mm.OpenAICompat) *httptest.Server {
	t.Helper()
	h := NewHandler(FixedResolvers(adapter))
	mux := http.NewServeMux()
	h.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestIngress_Transcriptions_RealRoundTrip(t *testing.T) {
	srv := mountIngress(t, newRealAdapter(t))

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "whisper-1")
	fw, _ := mw.CreateFormFile("file", "voice.wav")
	_, _ = fw.Write([]byte("RIFFAUDIO"))
	_ = mw.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/transcriptions", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	if got["text"] != "transcribed text" {
		t.Errorf("text: %v", got["text"])
	}
}

func TestIngress_Speech_RealRoundTrip(t *testing.T) {
	srv := mountIngress(t, newRealAdapter(t))
	body := strings.NewReader(`{"model":"tts-1","input":"hi","voice":"alloy"}`)
	resp, err := http.Post(srv.URL+"/v1/audio/speech", "application/json", body)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	if resp.Header.Get("Content-Type") != "audio/mpeg" {
		t.Errorf("content-type: %q", resp.Header.Get("Content-Type"))
	}
	audio, _ := io.ReadAll(resp.Body)
	if len(audio) == 0 || audio[0] != 0xff {
		t.Errorf("audio bytes: %x", audio)
	}
}

func TestIngress_Images_RealRoundTrip(t *testing.T) {
	srv := mountIngress(t, newRealAdapter(t))
	body := strings.NewReader(`{"model":"dall-e-3","prompt":"a diagram","n":1}`)
	resp, err := http.Post(srv.URL+"/v1/images/generations", "application/json", body)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	data := got["data"].([]any)
	if len(data) != 1 {
		t.Fatalf("data: %v", data)
	}
}

func TestIngress_RejectsMissingFields(t *testing.T) {
	srv := mountIngress(t, newRealAdapter(t))

	// transcriptions without model
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "x.wav")
	_, _ = fw.Write([]byte("x"))
	_ = mw.Close()
	r1, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/audio/transcriptions", &buf)
	r1.Header.Set("Content-Type", mw.FormDataContentType())
	resp1, _ := http.DefaultClient.Do(r1)
	_ = resp1.Body.Close()
	if resp1.StatusCode != 400 {
		t.Errorf("transcribe missing model: status %d", resp1.StatusCode)
	}

	// speech without voice
	resp2, _ := http.Post(srv.URL+"/v1/audio/speech", "application/json", strings.NewReader(`{"model":"m","input":"i"}`))
	_ = resp2.Body.Close()
	if resp2.StatusCode != 400 {
		t.Errorf("speech missing voice: status %d", resp2.StatusCode)
	}

	// images without prompt
	resp3, _ := http.Post(srv.URL+"/v1/images/generations", "application/json", strings.NewReader(`{"model":"x"}`))
	_ = resp3.Body.Close()
	if resp3.StatusCode != 400 {
		t.Errorf("images missing prompt: status %d", resp3.StatusCode)
	}
}
