package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Podcast is one show.
type Podcast struct {
	ID               int64
	FeedURL          string
	Title            string
	SiteURL          string
	ImageURL         string
	Description      string
	Language         string
	LanguageOverride string
	Active           bool
	ETag             string
	LastModified     string
	LastFetchedAt    time.Time
	LastError        string
}

// SpokenLanguage is the language handed to the transcription API.
func (p Podcast) SpokenLanguage() string {
	if p.LanguageOverride != "" {
		return p.LanguageOverride
	}
	return p.Language
}

// PodcastMeta is what a feed says about its show.
type PodcastMeta struct {
	Title, SiteURL, ImageURL, Description, Language string
}

const podcastCols = `id, feed_url, title, site_url, image_url, description, language, language_override,
	active, etag, last_modified, last_fetched_at, last_error`

type scanner interface{ Scan(dest ...any) error }

func scanPodcast(r scanner) (Podcast, error) {
	var p Podcast
	var fetched sql.NullInt64
	err := r.Scan(&p.ID, &p.FeedURL, &p.Title, &p.SiteURL, &p.ImageURL, &p.Description, &p.Language,
		&p.LanguageOverride, &p.Active, &p.ETag, &p.LastModified, &fetched, &p.LastError)
	p.LastFetchedAt = fromUnix(fetched)
	return p, err
}

func fromUnix(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.Unix(v.Int64, 0)
}

func toUnix(t time.Time) sql.NullInt64 {
	return sql.NullInt64{Int64: t.Unix(), Valid: !t.IsZero()}
}

// Subscribe adds feedURL, or reactivates it after an unsubscribe. meta may
// be sparse (an OPML import only knows the title). The feed is due at once.
func (s *Store) Subscribe(ctx context.Context, feedURL string, meta PodcastMeta, now time.Time) (int64, error) {
	var id int64
	err := s.Write.QueryRowContext(ctx, `
		INSERT INTO podcasts(feed_url, title, site_url, image_url, description, language, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(feed_url) DO UPDATE SET active = 1, next_fetch_at = 0, etag = '', last_modified = ''
		RETURNING id`,
		feedURL, meta.Title, meta.SiteURL, meta.ImageURL, meta.Description, meta.Language, now.Unix()).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("store: subscribe: %w", err)
	}
	return id, nil
}

// Unsubscribe stops scanning and processing a show but keeps what was
// already transcribed.
func (s *Store) Unsubscribe(ctx context.Context, id int64) error {
	return s.mustAffect(ctx, `UPDATE podcasts SET active = 0 WHERE id = ?`, id)
}

// SetLanguageOverride fixes the spoken language of a show; "" returns to
// the detected one.
func (s *Store) SetLanguageOverride(ctx context.Context, id int64, lang string) error {
	return s.mustAffect(ctx, `UPDATE podcasts SET language_override = ? WHERE id = ?`, lang, id)
}

// GetPodcast looks a show up by id, subscribed or not.
func (s *Store) GetPodcast(ctx context.Context, id int64) (Podcast, error) {
	p, err := scanPodcast(s.Read.QueryRowContext(ctx, `SELECT `+podcastCols+` FROM podcasts WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Podcast{}, ErrNotFound
	}
	if err != nil {
		return Podcast{}, fmt.Errorf("store: get podcast: %w", err)
	}
	return p, nil
}

// SubscribedID returns the id of an active subscription to feedURL, or 0.
func (s *Store) SubscribedID(ctx context.Context, feedURL string) (int64, error) {
	var id int64
	err := s.Read.QueryRowContext(ctx, `SELECT id FROM podcasts WHERE feed_url = ? AND active = 1`, feedURL).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// ListPodcasts returns the active subscriptions by title.
func (s *Store) ListPodcasts(ctx context.Context) ([]Podcast, error) {
	return s.queryPodcasts(ctx, `SELECT `+podcastCols+` FROM podcasts WHERE active = 1 ORDER BY title COLLATE NOCASE, id`)
}

// DuePodcasts returns the active shows whose next fetch time has passed.
func (s *Store) DuePodcasts(ctx context.Context, now time.Time) ([]Podcast, error) {
	return s.queryPodcasts(ctx,
		`SELECT `+podcastCols+` FROM podcasts WHERE active = 1 AND next_fetch_at <= ? ORDER BY next_fetch_at, id`, now.Unix())
}

func (s *Store) queryPodcasts(ctx context.Context, q string, args ...any) ([]Podcast, error) {
	rows, err := s.Read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list podcasts: %w", err)
	}
	defer rows.Close()
	var out []Podcast
	for rows.Next() {
		p, err := scanPodcast(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan podcast: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RecordFetchError notes a failed scan and schedules the next one.
func (s *Store) RecordFetchError(ctx context.Context, id int64, msg string, next time.Time) error {
	return s.mustAffect(ctx, `UPDATE podcasts SET last_error = ?, next_fetch_at = ? WHERE id = ?`, msg, next.Unix(), id)
}

// RecordNotModified notes a 304 and schedules the next scan.
func (s *Store) RecordNotModified(ctx context.Context, id int64, now, next time.Time) error {
	return s.mustAffect(ctx, `UPDATE podcasts SET last_error = '', last_fetched_at = ?, next_fetch_at = ? WHERE id = ?`,
		now.Unix(), next.Unix(), id)
}

func (s *Store) mustAffect(ctx context.Context, q string, args ...any) error {
	res, err := s.Write.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("store: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// HasPodcasts reports whether any show was ever added.
func (s *Store) HasPodcasts(ctx context.Context) (bool, error) {
	var any bool
	if err := s.Read.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM podcasts)`).Scan(&any); err != nil {
		return false, fmt.Errorf("store: has podcasts: %w", err)
	}
	return any, nil
}
