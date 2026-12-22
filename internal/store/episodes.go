package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Episode statuses.
const (
	StatusQueued  = "queued"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusFailed  = "failed"
	StatusSkipped = "skipped"
)

// MessageOld marks episodes that already existed beyond the newest few when
// their show was scanned.
const MessageOld = "新着の対象外（過去の回）"

// Episode is one item of a show, joined with the show's display fields.
type Episode struct {
	ID            int64
	PodcastID     int64
	PodcastTitle  string
	FeedURL       string
	Language      string // spoken language, override applied
	GUID          string
	Title         string
	Link          string
	AudioURL      string
	Notes         string
	PublishedAt   time.Time
	DurationSec   int
	Status        string
	Stage         string
	Message       string
	Forced        bool
	Attempts      int
	NextAttemptAt time.Time
	ChunkSec      int
	TranscribedAt time.Time
	Summary       string
	CompletedAt   time.Time
	Yen           float64 // estimated API cost so far
}

// EpisodeInput is one episode as found in a feed.
type EpisodeInput struct {
	GUID, Title, Link, AudioURL, Notes string
	PublishedAt                        time.Time
	DurationSec                        int
}

const episodeSelect = `SELECT e.id, e.podcast_id, p.title, p.feed_url,
	CASE WHEN p.language_override <> '' THEN p.language_override ELSE p.language END,
	e.guid, e.title, e.link, e.audio_url, e.notes, e.published_at, e.duration_sec, e.status, e.stage,
	e.message, e.forced, e.attempts, e.next_attempt_at, e.chunk_sec, e.transcribed_at, e.summary, e.completed_at,
	(SELECT COALESCE(SUM(c.yen), 0) FROM api_calls c WHERE c.episode_id = e.id)
	FROM episodes e JOIN podcasts p ON p.id = e.podcast_id `

func scanEpisode(r scanner) (Episode, error) {
	var e Episode
	var published, transcribed, completed sql.NullInt64
	var next int64
	err := r.Scan(&e.ID, &e.PodcastID, &e.PodcastTitle, &e.FeedURL, &e.Language, &e.GUID, &e.Title, &e.Link, &e.AudioURL,
		&e.Notes, &published, &e.DurationSec, &e.Status, &e.Stage, &e.Message, &e.Forced, &e.Attempts, &next,
		&e.ChunkSec, &transcribed, &e.Summary, &completed, &e.Yen)
	e.PublishedAt, e.TranscribedAt, e.CompletedAt = fromUnix(published), fromUnix(transcribed), fromUnix(completed)
	e.NextAttemptAt = time.Unix(next, 0)
	return e, err
}

// SaveScan stores one successful scan: the show's metadata and its episodes
// (newest first). Among the newest `latest` episodes, unseen ones are
// queued; other unseen ones are recorded as skipped so that they can be
// started by hand. It returns how many were queued.
func (s *Store) SaveScan(ctx context.Context, podcastID int64, meta PodcastMeta, etag, lastModified string,
	eps []EpisodeInput, latest int, now, next time.Time,
) (queued int, err error) {
	tx, err := s.Write.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: save scan: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		UPDATE podcasts SET title = ?, site_url = ?, image_url = ?, description = ?, language = ?,
			etag = ?, last_modified = ?, last_error = '', last_fetched_at = ?, next_fetch_at = ?
		WHERE id = ?`,
		meta.Title, meta.SiteURL, meta.ImageURL, meta.Description, meta.Language,
		etag, lastModified, now.Unix(), next.Unix(), podcastID); err != nil {
		return 0, fmt.Errorf("store: save scan: %w", err)
	}

	for i, ep := range eps {
		// A feed that regenerates its GUIDs (typically a hosting move) must
		// not get its episodes transcribed, and paid for, a second time.
		var known bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM episodes WHERE podcast_id = ?1 AND
				(guid = ?2 OR audio_url = ?3 OR (title = ?4 AND published_at = ?5)))`,
			podcastID, ep.GUID, ep.AudioURL, ep.Title, toUnix(ep.PublishedAt)).Scan(&known); err != nil {
			return 0, fmt.Errorf("store: save scan: %w", err)
		}
		if known {
			// Audio URLs may carry expiring tokens; keep them fresh.
			if _, err := tx.ExecContext(ctx, `
				UPDATE episodes SET title = ?, link = ?, audio_url = ?, notes = ?,
					duration_sec = CASE WHEN duration_sec = 0 THEN ? ELSE duration_sec END
				WHERE podcast_id = ? AND guid = ?`,
				ep.Title, ep.Link, ep.AudioURL, ep.Notes, ep.DurationSec, podcastID, ep.GUID); err != nil {
				return 0, fmt.Errorf("store: save scan: %w", err)
			}
			continue
		}
		status, message := StatusSkipped, MessageOld
		if i < latest {
			status, message = StatusQueued, ""
			queued++
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO episodes(podcast_id, guid, title, link, audio_url, notes, published_at, duration_sec,
				status, message, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			podcastID, ep.GUID, ep.Title, ep.Link, ep.AudioURL, ep.Notes, toUnix(ep.PublishedAt), ep.DurationSec,
			status, message, now.Unix()); err != nil {
			return 0, fmt.Errorf("store: save scan: insert episode: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: save scan: %w", err)
	}
	return queued, nil
}

// GetEpisode looks an episode up by id.
func (s *Store) GetEpisode(ctx context.Context, id int64) (Episode, error) {
	e, err := scanEpisode(s.Read.QueryRowContext(ctx, episodeSelect+`WHERE e.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Episode{}, ErrNotFound
	}
	if err != nil {
		return Episode{}, fmt.Errorf("store: get episode: %w", err)
	}
	return e, nil
}

// ListEpisodes returns a show's episodes, newest first.
func (s *Store) ListEpisodes(ctx context.Context, podcastID int64) ([]Episode, error) {
	return s.queryEpisodes(ctx, episodeSelect+`WHERE e.podcast_id = ? ORDER BY e.published_at DESC, e.id LIMIT 300`, podcastID)
}

// ListCompleted returns summarized episodes, most recently completed first.
// Unsubscribed shows stay in: their summaries were already delivered.
func (s *Store) ListCompleted(ctx context.Context, limit int) ([]Episode, error) {
	return s.queryEpisodes(ctx, episodeSelect+`WHERE e.completed_at IS NOT NULL ORDER BY e.completed_at DESC, e.id DESC LIMIT ?`, limit)
}

// ListCompletedByPodcast is ListCompleted for one show.
func (s *Store) ListCompletedByPodcast(ctx context.Context, podcastID int64, limit int) ([]Episode, error) {
	return s.queryEpisodes(ctx, episodeSelect+`WHERE e.podcast_id = ? AND e.completed_at IS NOT NULL ORDER BY e.completed_at DESC, e.id DESC LIMIT ?`, podcastID, limit)
}

// ListPending returns what is running, waiting or failed.
func (s *Store) ListPending(ctx context.Context, limit int) ([]Episode, error) {
	return s.queryEpisodes(ctx, episodeSelect+`WHERE p.active = 1 AND e.status IN ('running', 'queued', 'failed')
		ORDER BY CASE e.status WHEN 'running' THEN 0 WHEN 'queued' THEN 1 ELSE 2 END, e.published_at DESC, e.id LIMIT ?`, limit)
}

// ClaimNext marks the next runnable episode as running and returns it, or
// ErrNotFound. Episodes asked for by hand go first, then newest first.
func (s *Store) ClaimNext(ctx context.Context, now time.Time) (Episode, error) {
	var id int64
	err := s.Write.QueryRowContext(ctx, `
		UPDATE episodes SET status = 'running', stage = '', message = '' WHERE id = (
			SELECT e.id FROM episodes e JOIN podcasts p ON p.id = e.podcast_id
			WHERE e.status = 'queued' AND e.next_attempt_at <= ? AND (p.active = 1 OR e.forced = 1)
			ORDER BY e.forced DESC, e.published_at DESC, e.id LIMIT 1)
		RETURNING id`, now.Unix()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Episode{}, ErrNotFound
	}
	if err != nil {
		return Episode{}, fmt.Errorf("store: claim episode: %w", err)
	}
	return s.GetEpisode(ctx, id)
}

// RequeueRunning returns episodes left running by a previous process to the
// queue.
func (s *Store) RequeueRunning(ctx context.Context) error {
	_, err := s.Write.ExecContext(ctx, `UPDATE episodes SET status = 'queued', stage = '' WHERE status = 'running'`)
	return err
}

// SetStage records what a running episode is doing.
func (s *Store) SetStage(ctx context.Context, id int64, stage string) error {
	return s.mustAffect(ctx, `UPDATE episodes SET stage = ? WHERE id = ?`, stage, id)
}

// SetChunkSec fixes the chunk length used for an episode's transcript.
func (s *Store) SetChunkSec(ctx context.Context, id int64, sec int) error {
	return s.mustAffect(ctx, `UPDATE episodes SET chunk_sec = ? WHERE id = ?`, sec, id)
}

// Retry puts an episode back in the queue for a later attempt. attempts is
// the new consecutive-failure count.
func (s *Store) Retry(ctx context.Context, id int64, attempts int, message string, at time.Time) error {
	return s.mustAffect(ctx, `UPDATE episodes SET status = 'queued', stage = '', attempts = ?, message = ?, next_attempt_at = ?
		WHERE id = ?`, attempts, message, at.Unix(), id)
}

// Finish ends processing without a summary (StatusFailed or StatusSkipped).
func (s *Store) Finish(ctx context.Context, id int64, status, message string) error {
	return s.mustAffect(ctx, `UPDATE episodes SET status = ?, stage = '', message = ?, forced = 0 WHERE id = ?`, status, message, id)
}

// SetDuration records the length measured from the audio itself.
func (s *Store) SetDuration(ctx context.Context, id int64, sec int) error {
	return s.mustAffect(ctx, `UPDATE episodes SET duration_sec = ? WHERE id = ?`, sec, id)
}

// Enqueue starts (or restarts) an episode by hand. With an existing
// transcript only the summary is redone.
func (s *Store) Enqueue(ctx context.Context, id int64) error {
	return s.mustAffect(ctx, `UPDATE episodes SET status = 'queued', stage = '', message = '', forced = 1, attempts = 0,
		next_attempt_at = 0 WHERE id = ? AND status <> 'running'`, id)
}

// Segment is a timestamped piece of a transcript, relative to the episode.
type Segment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Text  string  `json:"text"`
}

// Part is the transcript of one audio chunk.
type Part struct {
	Index       int
	StartSec    float64
	DurationSec float64
	Text        string
	Segments    []Segment // nil unless the provider returned timestamps
}

// SavePart stores one chunk's transcript and clears the failure count, since
// the episode is making progress.
func (s *Store) SavePart(ctx context.Context, episodeID int64, p Part) error {
	var segments sql.NullString
	if len(p.Segments) > 0 {
		b, err := json.Marshal(p.Segments)
		if err != nil {
			return fmt.Errorf("store: save part: %w", err)
		}
		segments = sql.NullString{String: string(b), Valid: true}
	}
	tx, err := s.Write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: save part: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO transcript_parts(episode_id, idx, start_sec, duration_sec, text, segments) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(episode_id, idx) DO UPDATE SET start_sec = excluded.start_sec, duration_sec = excluded.duration_sec,
			text = excluded.text, segments = excluded.segments`,
		episodeID, p.Index, p.StartSec, p.DurationSec, p.Text, segments); err != nil {
		return fmt.Errorf("store: save part: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE episodes SET attempts = 0 WHERE id = ?`, episodeID); err != nil {
		return fmt.Errorf("store: save part: %w", err)
	}
	return tx.Commit()
}

// Parts returns an episode's transcript in order.
func (s *Store) Parts(ctx context.Context, episodeID int64) ([]Part, error) {
	rows, err := s.Read.QueryContext(ctx, `SELECT idx, start_sec, duration_sec, text, segments
		FROM transcript_parts WHERE episode_id = ? ORDER BY idx`, episodeID)
	if err != nil {
		return nil, fmt.Errorf("store: parts: %w", err)
	}
	defer rows.Close()
	var out []Part
	for rows.Next() {
		var p Part
		var segments sql.NullString
		if err := rows.Scan(&p.Index, &p.StartSec, &p.DurationSec, &p.Text, &segments); err != nil {
			return nil, fmt.Errorf("store: parts: %w", err)
		}
		if segments.Valid {
			if err := json.Unmarshal([]byte(segments.String), &p.Segments); err != nil {
				return nil, fmt.Errorf("store: parts: segments: %w", err)
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MarkTranscribed records that every chunk is in.
func (s *Store) MarkTranscribed(ctx context.Context, id int64, now time.Time) error {
	return s.mustAffect(ctx, `UPDATE episodes SET transcribed_at = ? WHERE id = ?`, now.Unix(), id)
}

// Complete stores the summary. completed_at keeps its first value, so
// redoing a summary doesn't push an old episode back to the top of the feed.
func (s *Store) Complete(ctx context.Context, id int64, summary string, now time.Time) error {
	return s.mustAffect(ctx, `UPDATE episodes SET status = 'done', stage = '', message = '', forced = 0, attempts = 0,
		summary = ?, completed_at = COALESCE(completed_at, ?) WHERE id = ?`, summary, now.Unix(), id)
}

func (s *Store) queryEpisodes(ctx context.Context, q string, args ...any) ([]Episode, error) {
	rows, err := s.Read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list episodes: %w", err)
	}
	defer rows.Close()
	var out []Episode
	for rows.Next() {
		e, err := scanEpisode(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan episode: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
