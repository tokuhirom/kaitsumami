// Package ai talks to OpenAI-compatible transcription and chat APIs, such
// as Sakura AI Engine.
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Segment is a timestamped piece of a transcript, relative to the audio
// file that was sent.
type Segment struct {
	Start, End float64
	Text       string
}

// Transcript is the result for one audio file. Segments is nil when the
// provider returns text only, as Sakura AI Engine does.
type Transcript struct {
	Text     string
	Segments []Segment
}

// Transcriber turns one audio file into text. language is a two-letter
// code; hint biases the spelling of proper nouns.
type Transcriber interface {
	Transcribe(ctx context.Context, path, language, hint string, attempt AttemptFunc) (Transcript, error)
}

// Chatter answers one prompt.
type Chatter interface {
	Chat(ctx context.Context, system, user string, attempt AttemptFunc) (string, error)
}

// Attempt describes one request that was, or may have been, billed.
type Attempt struct {
	OK           bool // false: no answer came back, e.g. a timeout
	InputTokens  int
	OutputTokens int
}

// AttemptFunc is told about every billable request, retries included.
// Requests the API refused with an HTTP error are not reported.
type AttemptFunc func(Attempt)

// Error is a failure reported by the API or the connection.
type Error struct {
	StatusCode int // 0: no response
	Message    string
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.StatusCode == 0 {
		return "AI API に接続できません: " + e.Message
	}
	return fmt.Sprintf("AI API が HTTP %d を返しました: %s", e.StatusCode, e.Message)
}

// Permanent reports whether sending the same request again is pointless.
// Authentication errors aren't permanent: fixing the key fixes them.
func (e *Error) Permanent() bool {
	switch e.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

func (e *Error) retryNow() bool {
	return e.StatusCode == 0 || e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

const (
	maxTries       = 3
	maxInlineWait  = 30 * time.Second // longer waits go back to the queue
	maxAnswerBytes = 16 << 20
	maxChatTokens  = 6000 // includes the reasoning tokens of models such as gpt-oss
)

// Client implements Transcriber or Chatter against one endpoint.
type Client struct {
	BaseURL         string
	APIKey          string
	Model           string
	ResponseFormat  string        // transcription only; "" sends nothing
	ReasoningEffort string        // chat only; "" sends nothing
	Backoff         time.Duration // wait before the first retry, doubled each time; 0 = 2s
	HTTP            *http.Client  // nil = a client with a 10 minute timeout
}

var defaultHTTP = &http.Client{Timeout: 10 * time.Minute}

// Host names the provider in the usage history.
func (c *Client) Host() string {
	if u, err := url.Parse(c.BaseURL); err == nil {
		return u.Host
	}
	return c.BaseURL
}

// Transcribe implements Transcriber.
func (c *Client) Transcribe(ctx context.Context, path, language, hint string, attempt AttemptFunc) (Transcript, error) {
	audio, err := os.ReadFile(path)
	if err != nil {
		return Transcript{}, fmt.Errorf("ai: read audio: %w", err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fields := [][2]string{{"model", c.Model}}
	if language != "" {
		fields = append(fields, [2]string{"language", language})
	}
	if hint != "" {
		fields = append(fields, [2]string{"prompt", hint})
	}
	if c.ResponseFormat != "" {
		fields = append(fields, [2]string{"response_format", c.ResponseFormat})
	}
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return Transcript{}, fmt.Errorf("ai: build request: %w", err)
		}
	}
	fw, err := mw.CreateFormFile("file", filepath.Base(path))
	if err != nil {
		return Transcript{}, fmt.Errorf("ai: build request: %w", err)
	}
	if _, err := fw.Write(audio); err != nil {
		return Transcript{}, fmt.Errorf("ai: build request: %w", err)
	}
	if err := mw.Close(); err != nil {
		return Transcript{}, fmt.Errorf("ai: build request: %w", err)
	}

	b, err := c.post(ctx, "/audio/transcriptions", mw.FormDataContentType(), body.Bytes(), attempt)
	if err != nil {
		return Transcript{}, err
	}
	attempt(Attempt{OK: true})
	var doc struct {
		Text     *string `json:"text"`
		Segments []struct {
			Start float64 `json:"start"`
			End   float64 `json:"end"`
			Text  string  `json:"text"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(b, &doc); err != nil || doc.Text == nil {
		return Transcript{}, fmt.Errorf("文字起こしの応答を読めません: %s", snippet(b))
	}
	t := Transcript{Text: strings.TrimSpace(*doc.Text)}
	for _, s := range doc.Segments {
		if text := strings.TrimSpace(s.Text); text != "" {
			t.Segments = append(t.Segments, Segment{Start: s.Start, End: s.End, Text: text})
		}
	}
	return t, nil
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Chat implements Chatter.
func (c *Client) Chat(ctx context.Context, system, user string, attempt AttemptFunc) (string, error) {
	reqBody, err := json.Marshal(struct {
		Model           string        `json:"model"`
		Messages        []chatMessage `json:"messages"`
		Temperature     float64       `json:"temperature"`
		MaxTokens       int           `json:"max_tokens"`
		ReasoningEffort string        `json:"reasoning_effort,omitempty"`
	}{c.Model, []chatMessage{{"system", system}, {"user", user}}, 0.3, maxChatTokens, c.ReasoningEffort})
	if err != nil {
		return "", fmt.Errorf("ai: build request: %w", err)
	}
	b, err := c.post(ctx, "/chat/completions", "application/json", reqBody, attempt)
	if err != nil {
		return "", err
	}
	var doc struct {
		Choices []struct {
			Message      chatMessage `json:"message"`
			FinishReason string      `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	err = json.Unmarshal(b, &doc)
	attempt(Attempt{OK: true, InputTokens: doc.Usage.PromptTokens, OutputTokens: doc.Usage.CompletionTokens})
	if err != nil || len(doc.Choices) == 0 {
		return "", fmt.Errorf("要約の応答を読めません: %s", snippet(b))
	}
	text := strings.TrimSpace(doc.Choices[0].Message.Content)
	if text == "" {
		return "", fmt.Errorf("要約の応答が空です (finish_reason=%q)", doc.Choices[0].FinishReason)
	}
	return text, nil
}

// post sends one request, retrying short outages and throttling itself.
func (c *Client) post(ctx context.Context, path, contentType string, body []byte, attempt AttemptFunc) ([]byte, error) {
	backoff := c.Backoff
	if backoff == 0 {
		backoff = 2 * time.Second
	}
	for try := 1; ; try++ {
		b, err := c.postOnce(ctx, path, contentType, body)
		if err == nil {
			return b, nil
		}
		var apiErr *Error
		if !errors.As(err, &apiErr) {
			return nil, err
		}
		if apiErr.StatusCode == 0 {
			attempt(Attempt{})
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		wait := max(backoff, apiErr.RetryAfter)
		if try == maxTries || !apiErr.retryNow() || wait > maxInlineWait {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		backoff *= 2
	}
}

func (c *Client) postOnce(ctx context.Context, path, contentType string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("ai: build request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	client := c.HTTP
	if client == nil {
		client = defaultHTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drops the URL, which is noise in the UI
		}
		return nil, &Error{Message: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return nil, &Error{Message: err.Error()}
	}
	if resp.StatusCode/100 != 2 {
		e := &Error{StatusCode: resp.StatusCode, Message: snippet(b)}
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
			e.RetryAfter = time.Duration(min(secs, 86400)) * time.Second
		}
		return nil, e
	}
	return b, nil
}

func snippet(b []byte) string {
	s := strings.Join(strings.Fields(strings.ToValidUTF8(string(b), "")), " ")
	if utf8.RuneCountInString(s) > 200 {
		s = string([]rune(s)[:200]) + "…"
	}
	return s
}
