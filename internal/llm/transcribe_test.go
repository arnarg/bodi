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

func TestTranscribeSendsBase64JSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/audio/transcriptions" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer key" {
			t.Errorf("authorization = %q", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		b, _ := json.Marshal(body)
		if want := `{"input_audio":{"data":"YWFj","format":"aac"},"model":"stt"}`; string(b) != want {
			t.Errorf("body = %s, want %s", b, want)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"Let's have pizza.","usage":{"seconds":2.5,"input_tokens":20,"output_tokens":5,"cost":0.0001}}`))
	}))
	defer srv.Close()

	res, err := NewOpenAI(srv.URL+"/api/v1", "key", "").Transcribe(context.Background(), "stt", Audio{Format: "aac", Data: []byte("aac")})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Let's have pizza." || res.Seconds != 2.5 || res.Usage != (Usage{TokensIn: 20, TokensOut: 5}) {
		t.Errorf("transcription = %+v", res)
	}
}

func TestTranscribeUploadsMultipart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("authorization = %q, want none without a key", got)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		if got := r.FormValue("model"); got != "parakeet" {
			t.Errorf("model = %q", got)
		}
		if got := r.FormValue("response_format"); got != "json" {
			t.Errorf("response_format = %q", got)
		}
		f, h, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(f)
		if h.Filename != "voice.aac" || h.Header.Get("Content-Type") != "audio/aac" || string(data) != "aac" {
			t.Errorf("file = %s (%s): %q", h.Filename, h.Header.Get("Content-Type"), data)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"Let's have pizza.","duration":2.5}`))
	}))
	defer srv.Close()

	res, err := NewTranscriber(srv.URL+"/v1", "", true).Transcribe(context.Background(), "parakeet", Audio{Format: "aac", Data: []byte("aac")})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Let's have pizza." || res.Seconds != 2.5 || res.Usage != (Usage{}) {
		t.Errorf("transcription = %+v", res)
	}
}

func TestTranscribeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"model does not support transcription"}}`))
	}))
	defer srv.Close()

	_, err := NewOpenAI(srv.URL, "key", "").Transcribe(context.Background(), "chat", Audio{Format: "aac", Data: []byte("aac")})
	if err == nil || !strings.Contains(err.Error(), "400 Bad Request: model does not support transcription") {
		t.Fatalf("err = %v, want the provider's reason", err)
	}
}
