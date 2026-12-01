package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A voice note goes out as a proper multipart upload (model, file part with its name and content type) and the
// transcript comes back trimmed.
func TestTranscribePostsMultipartAndReadsText(t *testing.T) {
	audio := []byte("OggS-opus-bytes")
	var model, filename, mime, auth string
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/audio/transcriptions") {
			t.Errorf("wrong path: %s", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		_ = r.ParseMultipartForm(1 << 20)
		model = r.FormValue("model")
		fh := r.MultipartForm.File["file"][0]
		filename, mime = fh.Filename, fh.Header.Get("Content-Type")
		f, _ := fh.Open()
		body, _ = io.ReadAll(f)
		_ = f.Close()
		_ = json.NewEncoder(w).Encode(map[string]any{"text": "  hello there  "})
	}))
	defer srv.Close()
	got, err := NewClient().Transcribe(context.Background(), Endpoint{BaseURL: srv.URL + "/v1", APIKey: "sk-test", Model: "whisper-large-v3"}, audio, "voice.oga", "audio/ogg")
	if err != nil {
		t.Fatal(err)
	}
	if got != "hello there" {
		t.Fatalf("transcript=%q", got)
	}
	if model != "whisper-large-v3" || filename != "voice.oga" || mime != "audio/ogg" || string(body) != string(audio) || auth != "Bearer sk-test" {
		t.Fatalf("request: model=%q filename=%q mime=%q auth=%q body=%q", model, filename, mime, auth, body)
	}
}

// An endpoint with no model of its own sends the default, and a provider without /audio/transcriptions fails
// with an error that names the fix, not a bare status line.
func TestTranscribeDefaultsTheModelAndExplainsAMissingEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		if r.FormValue("model") != "whisper-1" {
			t.Errorf("default model not sent: %q", r.FormValue("model"))
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	_, err := NewClient().Transcribe(context.Background(), Endpoint{BaseURL: srv.URL}, []byte("x"), "voice.oga", "audio/ogg")
	if err == nil || !strings.Contains(err.Error(), "/audio/transcriptions") || !strings.Contains(err.Error(), "whisper-1") {
		t.Fatalf("a missing endpoint must be explained: %v", err)
	}
}
