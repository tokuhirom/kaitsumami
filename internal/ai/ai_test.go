package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func audioFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "chunk0000.mp3")
	if err := os.WriteFile(p, []byte("audio-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTranscribe_Request(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer key" {
			t.Errorf("unexpected request %s %v", r.URL, r.Header)
		}
		for k, want := range map[string]string{"model": "whisper-large-v3-turbo", "language": "en", "prompt": "Go, SQLite"} {
			if got := r.FormValue(k); got != want {
				t.Errorf("%s = %q, want %q", k, got, want)
			}
		}
		// Not in Sakura's API spec, so it must not be sent by default.
		if _, ok := r.MultipartForm.Value["response_format"]; ok {
			t.Error("response_format was sent")
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := io.ReadAll(f); string(b) != "audio-bytes" {
			t.Errorf("file = %q", b)
		}
		_, _ = w.Write([]byte(`{"text":" hello ","model":"whisper-large-v3-turbo"}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1", APIKey: "key", Model: "whisper-large-v3-turbo"}
	var got []Attempt
	tr, err := c.Transcribe(context.Background(), audioFile(t), "en", "Go, SQLite", func(a Attempt) { got = append(got, a) })
	if err != nil || tr.Text != "hello" || tr.Segments != nil {
		t.Fatalf("Transcribe = %+v, %v", tr, err)
	}
	if len(got) != 1 || !got[0].OK {
		t.Errorf("attempts = %+v", got)
	}
}

func TestTranscribe_KeepsSegments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("response_format") != "verbose_json" {
			t.Error("response_format missing")
		}
		_, _ = w.Write([]byte(`{"text":"a b","segments":[{"start":0,"end":1.5,"text":" a "},{"start":1.5,"end":3,"text":"b"}]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, ResponseFormat: "verbose_json"}
	tr, err := c.Transcribe(context.Background(), audioFile(t), "", "", func(Attempt) {})
	if err != nil || len(tr.Segments) != 2 || tr.Segments[1].Start != 1.5 || tr.Segments[0].Text != "a" {
		t.Fatalf("Transcribe = %+v, %v", tr, err)
	}
}

func TestChat_RetriesAndReportsUsage(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if calls == 2 { // drop the connection: no answer, possibly billed
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["model"] != "gpt-oss-120b" || req["reasoning_effort"] != "low" {
			t.Errorf("request = %v", req)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"要約"}}],"usage":{"prompt_tokens":100,"completion_tokens":20}}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Model: "gpt-oss-120b", ReasoningEffort: "low", Backoff: time.Millisecond}
	var got []Attempt
	text, err := c.Chat(context.Background(), "s", "u", func(a Attempt) { got = append(got, a) })
	if err != nil || text != "要約" {
		t.Fatalf("Chat = %q, %v", text, err)
	}
	want := []Attempt{{}, {OK: true, InputTokens: 100, OutputTokens: 20}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("attempts = %+v, want %+v", got, want)
	}
}

func TestErrors(t *testing.T) {
	for _, tt := range []struct {
		status    int
		header    string
		calls     int
		permanent bool
	}{
		{http.StatusBadRequest, "", 1, true},
		{http.StatusUnauthorized, "", 1, false},
		{http.StatusTooManyRequests, "", 3, false},
		{http.StatusTooManyRequests, "300", 1, false}, // too long to wait inline
	} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if tt.header != "" {
				w.Header().Set("Retry-After", tt.header)
			}
			w.WriteHeader(tt.status)
		}))
		c := &Client{BaseURL: srv.URL, Backoff: time.Millisecond}
		_, err := c.Chat(context.Background(), "s", "u", func(a Attempt) { t.Errorf("%d: billed %+v", tt.status, a) })
		srv.Close()
		var e *Error
		if !errors.As(err, &e) || e.Permanent() != tt.permanent || calls != tt.calls {
			t.Errorf("status %d: err = %v, calls = %d", tt.status, err, calls)
		}
	}
}

func TestChat_EmptyAnswerIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":""},"finish_reason":"length"}],"usage":{"completion_tokens":6000}}`))
	}))
	defer srv.Close()
	var billed int
	_, err := (&Client{BaseURL: srv.URL}).Chat(context.Background(), "s", "u", func(a Attempt) { billed += a.OutputTokens })
	if err == nil || billed != 6000 {
		t.Fatalf("err = %v, billed = %d", err, billed)
	}
}
