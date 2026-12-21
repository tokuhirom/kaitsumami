package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/tokuhirom/kaitsumami/internal/jst"
)

// APICall is one request to a paid API.
type APICall struct {
	EpisodeID    int64
	Kind         string // "transcribe" or "chat"
	Provider     string
	Model        string
	OK           bool
	AudioSec     float64
	InputTokens  int
	OutputTokens int
	YenPerMinute float64
	YenPer10kIn  float64
	YenPer10kOut float64
	Yen          float64
	CreatedAt    time.Time
}

// RecordCall appends c to the usage history.
func (s *Store) RecordCall(ctx context.Context, c APICall) error {
	_, err := s.Write.ExecContext(ctx, `
		INSERT INTO api_calls(episode_id, kind, provider, model, ok, audio_sec, input_tokens, output_tokens,
			yen_per_minute, yen_per_10k_in, yen_per_10k_out, yen, month, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sql.NullInt64{Int64: c.EpisodeID, Valid: c.EpisodeID != 0}, c.Kind, c.Provider, c.Model, c.OK, c.AudioSec,
		c.InputTokens, c.OutputTokens, c.YenPerMinute, c.YenPer10kIn, c.YenPer10kOut, c.Yen,
		jst.Month(c.CreatedAt), c.CreatedAt.Unix())
	if err != nil {
		return fmt.Errorf("store: record api call: %w", err)
	}
	return nil
}

// MonthUsage sums one JST calendar month.
type MonthUsage struct {
	Month           string
	Yen             float64
	TranscribeYen   float64
	ChatYen         float64
	AudioSec        float64
	TranscribeCalls int
	ChatCalls       int
}

// Usage returns the months that have any usage, newest first.
func (s *Store) Usage(ctx context.Context, limit int) ([]MonthUsage, error) {
	rows, err := s.Read.QueryContext(ctx, `
		SELECT month, SUM(yen), SUM(CASE WHEN kind = 'transcribe' THEN yen ELSE 0 END),
			SUM(CASE WHEN kind = 'chat' THEN yen ELSE 0 END), SUM(audio_sec),
			SUM(kind = 'transcribe'), SUM(kind = 'chat')
		FROM api_calls GROUP BY month ORDER BY month DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: usage: %w", err)
	}
	defer rows.Close()
	var out []MonthUsage
	for rows.Next() {
		var m MonthUsage
		if err := rows.Scan(&m.Month, &m.Yen, &m.TranscribeYen, &m.ChatYen, &m.AudioSec, &m.TranscribeCalls, &m.ChatCalls); err != nil {
			return nil, fmt.Errorf("store: usage: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MonthYen returns the estimated cost of the JST month containing now.
func (s *Store) MonthYen(ctx context.Context, now time.Time) (float64, error) {
	var yen float64
	err := s.Read.QueryRowContext(ctx, `SELECT COALESCE(SUM(yen), 0) FROM api_calls WHERE month = ?`, jst.Month(now)).Scan(&yen)
	if err != nil {
		return 0, fmt.Errorf("store: month cost: %w", err)
	}
	return yen, nil
}

// PodcastUsage is a show's estimated cost.
type PodcastUsage struct {
	PodcastID    int64
	Title        string
	Yen          float64 // all time
	ThisMonthYen float64
	Episodes     int
}

// UsageByPodcast returns the estimated cost per show, highest first,
// including shows no longer subscribed.
func (s *Store) UsageByPodcast(ctx context.Context, now time.Time) ([]PodcastUsage, error) {
	rows, err := s.Read.QueryContext(ctx, `
		SELECT p.id, p.title, SUM(c.yen), SUM(CASE WHEN c.month = ? THEN c.yen ELSE 0 END), COUNT(DISTINCT e.id)
		FROM api_calls c JOIN episodes e ON e.id = c.episode_id JOIN podcasts p ON p.id = e.podcast_id
		GROUP BY p.id ORDER BY 3 DESC, p.id`, jst.Month(now))
	if err != nil {
		return nil, fmt.Errorf("store: usage by podcast: %w", err)
	}
	defer rows.Close()
	var out []PodcastUsage
	for rows.Next() {
		var u PodcastUsage
		if err := rows.Scan(&u.PodcastID, &u.Title, &u.Yen, &u.ThisMonthYen, &u.Episodes); err != nil {
			return nil, fmt.Errorf("store: usage by podcast: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
