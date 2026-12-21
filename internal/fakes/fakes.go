// Package fakes provides in-process stand-ins for the outside services, for
// tests and for trying kaitsumami without an API key.
package fakes

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// AI mimics the two Sakura AI Engine endpoints kaitsumami uses.
type AI struct {
	// Key, when set, is the only accepted bearer token.
	Key string
	// Say returns the transcript for the n-th audio file (from 0). Nil uses
	// a canned sentence.
	Say func(n int, language string) string
	// FailTranscribe, when set, may return an HTTP status for the n-th
	// request instead of an answer; 0 answers normally.
	FailTranscribe func(n int) int

	mu         sync.Mutex
	languages  []string
	hints      []string
	audioBytes []int
	prompts    []string
}

// Summary is what the fake chat model answers to the final prompt.
const Summary = `フィードリーダーの作り直しと、SQLite の使い方について話した回です。
■ フィードリーダー
・取得は並列にし、書き込みは1本に絞っている。
・304 が返るときは1行の更新だけで済ませる。
■ バックアップ
・VACUUM INTO なら動かしたまま取れる。`

func (a *AI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a.Key != "" && r.Header.Get("Authorization") != "Bearer "+a.Key {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/audio/transcriptions"):
		f, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "file is required", http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(f)
		lang := r.FormValue("language")
		a.mu.Lock()
		n := len(a.languages)
		a.languages = append(a.languages, lang)
		a.hints = append(a.hints, r.FormValue("prompt"))
		a.audioBytes = append(a.audioBytes, len(b))
		a.mu.Unlock()
		if a.FailTranscribe != nil {
			if status := a.FailTranscribe(n); status != 0 {
				http.Error(w, "fake failure", status)
				return
			}
		}
		text := fmt.Sprintf("これは%d番目の区切りの文字起こしです。フィードリーダーを Go と SQLite で作り直した話をしています。", n+1)
		if a.Say != nil {
			text = a.Say(n, lang)
		} else if lang != "ja" {
			text = fmt.Sprintf("This is part %d of the transcript. We talk about building a feed reader in Go with SQLite.", n+1)
		}
		writeJSON(w, map[string]string{"text": text, "model": r.FormValue("model")})
	case strings.HasSuffix(r.URL.Path, "/chat/completions"):
		var req struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		a.prompts = append(a.prompts, req.Messages[1].Content)
		a.mu.Unlock()
		text := Summary
		if strings.Contains(req.Messages[0].Content, "区間に分けて") {
			text = "・この区間の要点。"
		}
		writeJSON(w, map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": text}, "finish_reason": "stop"}},
			"usage":   map[string]int{"prompt_tokens": 2000, "completion_tokens": 400},
		})
	default:
		http.NotFound(w, r)
	}
}

// Transcriptions returns the language and hint of every transcription
// request so far.
func (a *AI) Transcriptions() (languages, hints []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.languages...), append([]string(nil), a.hints...)
}

// Prompts returns the user message of every chat request so far.
func (a *AI) Prompts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.prompts...)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// S3 is an in-memory bucket speaking just enough of the S3 protocol for the
// AWS SDK calls internal/remotebackup makes (path-style addressing).
type S3 struct {
	Bucket string

	mu      sync.Mutex
	objects map[string][]byte
}

// Keys lists the stored object keys.
func (s *S3) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Object returns a stored object's content.
func (s *S3) Object(key string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objects[key]
}

func (s *S3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != s.Bucket {
		http.Error(w, `<Error><Code>NoSuchBucket</Code></Error>`, http.StatusNotFound)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		http.Error(w, `<Error><Code>AccessDenied</Code></Error>`, http.StatusForbidden)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.objects == nil {
		s.objects = map[string][]byte{}
	}
	switch {
	case r.Method == http.MethodPut:
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.objects[key] = b
	case r.Method == http.MethodDelete:
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && key == "":
		type object struct {
			Key  string
			Size int
		}
		out := struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []object
		}{}
		for k, v := range s.objects {
			if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
				out.Contents = append(out.Contents, object{k, len(v)})
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(out)
	case r.Method == http.MethodGet:
		b, ok := s.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code></Error>`))
			return
		}
		_, _ = w.Write(b)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// Episode is one item of a fake show.
type Episode struct {
	GUID, Title, AudioPath, Notes, Date, Duration string
}

// FeedXML renders a podcast feed. host is the origin audio is served from.
func FeedXML(host, title, language, description string, eps []Episode) string {
	esc := func(s string) string {
		var sb strings.Builder
		_ = xml.EscapeText(&sb, []byte(s))
		return sb.String()
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel>
<title>%s</title><link>%s/</link><language>%s</language><description>%s</description>
`, esc(title), host, language, esc(description))
	for _, e := range eps {
		fmt.Fprintf(&sb, `<item><guid isPermaLink="false">%s</guid><title>%s</title><link>%s/ep/%s</link><pubDate>%s</pubDate>
<itunes:duration>%s</itunes:duration><description>%s</description><enclosure url="%s%s" type="audio/mpeg" length="1"/></item>
`, esc(e.GUID), esc(e.Title), host, esc(e.GUID), e.Date, e.Duration, esc(e.Notes), host, e.AudioPath)
	}
	sb.WriteString("</channel></rss>")
	return sb.String()
}
