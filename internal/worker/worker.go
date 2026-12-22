// Package worker scans the subscribed feeds and turns new episodes into
// transcripts and summaries, one at a time.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokuhirom/kaitsumami/internal/ai"
	"github.com/tokuhirom/kaitsumami/internal/audio"
	"github.com/tokuhirom/kaitsumami/internal/feed"
	"github.com/tokuhirom/kaitsumami/internal/safehttp"
	"github.com/tokuhirom/kaitsumami/internal/store"
	"github.com/tokuhirom/kaitsumami/internal/summarize"
	"github.com/tokuhirom/kaitsumami/internal/transcript"
)

const (
	maxFeedBytes    = 20 << 20
	feedAccept      = "application/rss+xml, application/atom+xml, application/xml, text/xml, text/html;q=0.5, */*;q=0.1"
	downloadTimeout = 30 * time.Minute
	maxAttempts     = 10
	pollInterval    = 30 * time.Second
)

// Config sizes the work; see internal/config for the meaning of each value.
type Config struct {
	WorkDir           string
	ScanInterval      time.Duration
	LatestEpisodes    int
	MaxEpisodeMinutes int
	MonthlyBudgetYen  int
	MaxAudioBytes     int64
	ChunkSec          int
	Summary           summarize.Options
	Prices            Prices
}

// Prices are the unit prices used for the cost estimate.
type Prices struct {
	YenPerMinute, YenPer10kInput, YenPer10kOutput float64
}

// API is one configured AI endpoint, with the names used in the usage
// history.
type API struct {
	Provider, Model string
}

// Worker owns the two background loops.
type Worker struct {
	st          *store.Store
	http        *safehttp.Client
	transcriber ai.Transcriber
	chatter     ai.Chatter
	trAPI, chat API
	cfg         Config
	wake        chan struct{} // an episode was queued
	rescan      chan struct{} // a show was added
	now         func() time.Time
}

// New builds a Worker.
func New(st *store.Store, hc *safehttp.Client, tr ai.Transcriber, trAPI API, ch ai.Chatter, chAPI API, cfg Config) *Worker {
	return &Worker{
		st: st, http: hc, transcriber: tr, trAPI: trAPI, chatter: ch, chat: chAPI, cfg: cfg,
		wake: make(chan struct{}, 1), rescan: make(chan struct{}, 1), now: time.Now,
	}
}

// Wake makes the processing loop look at the queue now.
func (w *Worker) Wake() { poke(w.wake) }

// Rescan makes the scan loop look for due feeds now.
func (w *Worker) Rescan() { poke(w.rescan) }

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// ---- scanning ----

// FetchPodcast fetches and parses rawURL. Given an ordinary web page, it
// follows the feed the page advertises. It returns the feed's own URL.
func (w *Worker) FetchPodcast(ctx context.Context, rawURL string) (string, *feed.Podcast, error) {
	feedURL := rawURL
	for range 2 {
		resp, err := w.http.Get(ctx, feedURL, safehttp.Options{Accept: feedAccept, MaxBytes: maxFeedBytes})
		if err != nil {
			return "", nil, fetchError(err)
		}
		p, err := feed.ParsePodcast(resp.FinalURL, resp.Body)
		if err == nil || errors.Is(err, feed.ErrNoAudio) {
			return feedURL, p, err
		}
		found := feed.DiscoverFeed(resp.FinalURL, resp.Body)
		if found == "" || found == feedURL {
			return "", nil, err
		}
		feedURL = found
	}
	return "", nil, errors.New("フィードが見つかりません")
}

func fetchError(err error) error {
	var status *safehttp.StatusError
	switch {
	case errors.As(err, &status):
		return fmt.Errorf("取得できません: HTTP %d", status.StatusCode)
	case errors.Is(err, safehttp.ErrTooLarge):
		return errors.New("取得できません: サイズが大きすぎます")
	}
	return fmt.Errorf("取得できません: %w", err)
}

// Subscribe validates rawURL, adds the show and queues its newest episodes.
func (w *Worker) Subscribe(ctx context.Context, rawURL string) (int64, error) {
	feedURL, p, err := w.FetchPodcast(ctx, rawURL)
	if err != nil {
		return 0, err
	}
	now := w.now()
	id, err := w.st.Subscribe(ctx, feedURL, meta(p), now)
	if err != nil {
		return 0, err
	}
	return id, w.save(ctx, id, p, "", "", now)
}

// ScanDue scans every show whose turn has come.
func (w *Worker) ScanDue(ctx context.Context) error {
	due, err := w.st.DuePodcasts(ctx, w.now())
	if err != nil {
		return err
	}
	for _, p := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := w.scan(ctx, p); err != nil && ctx.Err() == nil {
			slog.Warn("worker: scan failed", "podcast", p.ID, "error", err)
			if err := w.st.RecordFetchError(ctx, p.ID, err.Error(), w.now().Add(w.cfg.ScanInterval)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *Worker) scan(ctx context.Context, p store.Podcast) error {
	resp, err := w.http.Get(ctx, p.FeedURL, safehttp.Options{
		Accept: feedAccept, ETag: p.ETag, LastModified: p.LastModified, MaxBytes: maxFeedBytes,
	})
	if err != nil {
		return fetchError(err)
	}
	now := w.now()
	if resp.NotModified {
		return w.st.RecordNotModified(ctx, p.ID, now, now.Add(w.cfg.ScanInterval))
	}
	parsed, err := feed.ParsePodcast(resp.FinalURL, resp.Body)
	if err != nil {
		return err
	}
	return w.save(ctx, p.ID, parsed, resp.ETag, resp.LastModified, now)
}

func (w *Worker) save(ctx context.Context, id int64, p *feed.Podcast, etag, lastModified string, now time.Time) error {
	eps := make([]store.EpisodeInput, 0, len(p.Episodes))
	for _, e := range p.Episodes {
		eps = append(eps, store.EpisodeInput{
			GUID: e.GUID, Title: e.Title, Link: e.Link, AudioURL: e.AudioURL, Notes: e.Notes,
			PublishedAt: e.PublishedAt, DurationSec: e.DurationSec,
		})
	}
	queued, err := w.st.SaveScan(ctx, id, meta(p), etag, lastModified, eps, w.cfg.LatestEpisodes, now, now.Add(w.cfg.ScanInterval))
	if err != nil {
		return err
	}
	if queued > 0 {
		slog.Info("worker: new episodes", "podcast", id, "queued", queued)
		w.Wake()
	}
	return nil
}

func meta(p *feed.Podcast) store.PodcastMeta {
	return store.PodcastMeta{
		Title: p.Title, SiteURL: p.SiteURL, ImageURL: p.ImageURL, Description: p.Description, Language: p.Language,
	}
}

// RunScanner scans due feeds until ctx is canceled.
func (w *Worker) RunScanner(ctx context.Context) error {
	return loop(ctx, w.rescan, func() {
		if err := w.ScanDue(ctx); err != nil && ctx.Err() == nil {
			slog.Error("worker: scan", "error", err)
		}
	})
}

func loop(ctx context.Context, wake <-chan struct{}, f func()) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		f()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-wake:
		}
	}
}

// ---- processing ----

// RunProcessor works through the queue until ctx is canceled.
func (w *Worker) RunProcessor(ctx context.Context) error {
	return loop(ctx, w.wake, func() {
		if err := w.ProcessQueue(ctx); err != nil && ctx.Err() == nil {
			slog.Error("worker: process queue", "error", err)
		}
	})
}

// ProcessQueue processes runnable episodes until none is left.
func (w *Worker) ProcessQueue(ctx context.Context) error {
	for ctx.Err() == nil {
		ep, err := w.st.ClaimNext(ctx, w.now())
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		slog.Info("worker: processing", "episode", ep.ID)
		perr := w.process(ctx, ep)
		if perr == nil {
			slog.Info("worker: done", "episode", ep.ID)
			continue
		}
		// Settle the episode even while shutting down.
		if err := w.settle(context.WithoutCancel(ctx), ep.ID, perr, ctx.Err() != nil); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// skipError ends an episode as skipped: nothing is wrong, but the user has
// to start it by hand.
type skipError struct{ msg string }

func (e *skipError) Error() string { return e.msg }

// budgetError pauses an episode until the budget has room again.
type budgetError struct{ yen float64 }

func (e *budgetError) Error() string {
	return fmt.Sprintf("今月の推定額が約%.0f円になり、上限に達したので止めています", e.yen)
}

func (w *Worker) settle(ctx context.Context, id int64, perr error, stopping bool) error {
	// Re-read: attempts was reset if a chunk got through in this run.
	ep, err := w.st.GetEpisode(ctx, id)
	if err != nil {
		return err
	}
	now := w.now()
	if stopping {
		return w.st.Retry(ctx, id, ep.Attempts, "", now)
	}
	slog.Warn("worker: episode not finished", "episode", id, "error", perr)

	var skip *skipError
	if errors.As(perr, &skip) {
		return w.st.Finish(ctx, id, store.StatusSkipped, skip.msg)
	}
	var budget *budgetError
	if errors.As(perr, &budget) {
		// Hourly, so that raising the budget takes effect soon.
		return w.st.Retry(ctx, id, ep.Attempts, budget.Error(), now.Add(time.Hour))
	}

	permanent := errors.Is(perr, audio.ErrUnreadable) || errors.Is(perr, safehttp.ErrTooLarge) || errors.Is(perr, errSilent)
	var status *safehttp.StatusError
	if errors.As(perr, &status) {
		permanent = status.StatusCode == http.StatusNotFound || status.StatusCode == http.StatusGone
	}
	var apiErr *ai.Error
	delay := retryDelay(ep.Attempts)
	if errors.As(perr, &apiErr) {
		permanent = apiErr.Permanent()
		switch apiErr.StatusCode {
		case http.StatusTooManyRequests:
			// Sakura asks to wait a few minutes on 429.
			delay = max(delay, 5*time.Minute, apiErr.RetryAfter)
		case http.StatusUnauthorized, http.StatusForbidden:
			delay = max(delay, 30*time.Minute)
		}
	}
	attempts := ep.Attempts + 1
	if permanent || attempts >= maxAttempts {
		return w.st.Finish(ctx, id, store.StatusFailed, perr.Error())
	}
	return w.st.Retry(ctx, id, attempts, perr.Error(), now.Add(delay))
}

func retryDelay(attempts int) time.Duration {
	return min(time.Minute<<min(attempts, 6), time.Hour)
}

var errSilent = errors.New("文字起こしが空でした（音声に言葉が無い可能性があります）")

func (w *Worker) process(ctx context.Context, ep store.Episode) error {
	if ep.TranscribedAt.IsZero() {
		if err := w.transcribe(ctx, ep); err != nil {
			return err
		}
	}
	if err := w.st.SetStage(ctx, ep.ID, "要約中"); err != nil {
		return err
	}
	parts, err := w.st.Parts(ctx, ep.ID)
	if err != nil {
		return err
	}
	texts := make([]string, 0, len(parts))
	for _, p := range parts {
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	if len(texts) == 0 {
		return errSilent
	}
	if err := w.checkBudget(ctx, 0); err != nil {
		return err
	}
	summary, err := summarize.Summarize(ctx, w.chatter, summarize.Input{
		Podcast: ep.PodcastTitle, Title: ep.Title, Notes: ep.Notes, Transcript: transcript.Collapse(strings.Join(texts, "\n")),
	}, w.cfg.Summary, w.recorder(ctx, ep.ID, "chat", w.chat, 0))
	if err != nil {
		return err
	}
	return w.st.Complete(ctx, ep.ID, summary, w.now())
}

func (w *Worker) transcribe(ctx context.Context, ep store.Episode) error {
	if err := w.checkLength(ep, float64(ep.DurationSec)); err != nil {
		return err
	}
	if err := w.checkBudget(ctx, 0); err != nil {
		return err
	}
	if err := w.st.SetStage(ctx, ep.ID, "音声を取得中"); err != nil {
		return err
	}
	if err := os.MkdirAll(w.cfg.WorkDir, 0o700); err != nil {
		return fmt.Errorf("worker: %w", err)
	}
	dir, err := os.MkdirTemp(w.cfg.WorkDir, "episode-")
	if err != nil {
		return fmt.Errorf("worker: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// ffmpeg gets absolute paths, whatever directory it resolves names in.
	if dir, err = filepath.Abs(dir); err != nil {
		return fmt.Errorf("worker: %w", err)
	}

	src := filepath.Join(dir, "source")
	dlCtx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	if err := w.http.Download(dlCtx, ep.AudioURL, src, w.cfg.MaxAudioBytes); err != nil {
		return fmt.Errorf("音声を取得できません: %w", err)
	}
	dur, err := audio.Duration(ctx, src)
	if err != nil {
		return err
	}
	if err := w.st.SetDuration(ctx, ep.ID, int(math.Round(dur))); err != nil {
		return err
	}
	// Feeds may omit or misstate the length, so check the real one too.
	if err := w.checkLength(ep, dur); err != nil {
		return err
	}

	chunkSec := ep.ChunkSec
	if chunkSec == 0 {
		chunkSec = w.cfg.ChunkSec
		if err := w.st.SetChunkSec(ctx, ep.ID, chunkSec); err != nil {
			return err
		}
	}
	if err := w.st.SetStage(ctx, ep.ID, "音声を分割中"); err != nil {
		return err
	}
	chunks, err := audio.Split(ctx, src, dir, chunkSec)
	if err != nil {
		return err
	}
	_ = os.Remove(src)

	have, err := w.st.Parts(ctx, ep.ID)
	if err != nil {
		return err
	}
	done := map[int]bool{}
	for _, p := range have {
		done[p.Index] = true
	}
	hint := hintFor(ep)
	for i, c := range chunks {
		if done[i] {
			continue
		}
		if err := w.st.SetStage(ctx, ep.ID, fmt.Sprintf("文字起こし中 %d/%d", i+1, len(chunks))); err != nil {
			return err
		}
		if err := w.checkBudget(ctx, w.audioYen(c.DurationSec)); err != nil {
			return err
		}
		t, err := w.transcriber.Transcribe(ctx, c.Path, ep.Language, hint, w.recorder(ctx, ep.ID, "transcribe", w.trAPI, c.DurationSec))
		if err != nil {
			return err
		}
		part := store.Part{Index: i, StartSec: c.StartSec, DurationSec: c.DurationSec, Text: t.Text}
		for _, s := range t.Segments {
			part.Segments = append(part.Segments, store.Segment{Start: c.StartSec + s.Start, End: c.StartSec + s.End, Text: s.Text})
		}
		// The call is paid for: keep its result even if we're stopping.
		if err := w.st.SavePart(context.WithoutCancel(ctx), ep.ID, part); err != nil {
			return err
		}
	}
	return w.st.MarkTranscribed(ctx, ep.ID, w.now())
}

func (w *Worker) checkLength(ep store.Episode, sec float64) error {
	limit := w.cfg.MaxEpisodeMinutes
	if ep.Forced || limit <= 0 || sec <= float64(limit*60) {
		return nil
	}
	return &skipError{fmt.Sprintf("長い回（%d分）なので自動では処理していません", int(sec/60))}
}

func (w *Worker) checkBudget(ctx context.Context, next float64) error {
	if w.cfg.MonthlyBudgetYen <= 0 {
		return nil
	}
	yen, err := w.st.MonthYen(ctx, w.now())
	if err != nil {
		return err
	}
	if yen+next > float64(w.cfg.MonthlyBudgetYen) {
		return &budgetError{yen}
	}
	return nil
}

// audioYen estimates one transcription request. The smallest billed unit is
// 60 seconds, so the length is rounded up.
func (w *Worker) audioYen(sec float64) float64 {
	return math.Ceil(sec/60) * w.cfg.Prices.YenPerMinute
}

// recorder returns the callback that writes billable requests to the usage
// history.
func (w *Worker) recorder(ctx context.Context, episodeID int64, kind string, api API, audioSec float64) ai.AttemptFunc {
	return func(a ai.Attempt) {
		c := store.APICall{
			EpisodeID: episodeID, Kind: kind, Provider: api.Provider, Model: api.Model, OK: a.OK,
			AudioSec: audioSec, InputTokens: a.InputTokens, OutputTokens: a.OutputTokens, CreatedAt: w.now(),
		}
		p := w.cfg.Prices
		if kind == "transcribe" {
			c.YenPerMinute = p.YenPerMinute
			c.Yen = w.audioYen(audioSec)
		} else {
			c.YenPer10kIn, c.YenPer10kOut = p.YenPer10kInput, p.YenPer10kOutput
			c.Yen = (float64(a.InputTokens)*p.YenPer10kInput + float64(a.OutputTokens)*p.YenPer10kOutput) / 10000
		}
		if err := w.st.RecordCall(context.WithoutCancel(ctx), c); err != nil {
			slog.Error("worker: record usage", "error", err)
		}
	}
}

// maxHintBytes keeps the hint inside Whisper's 224-token prompt window.
const maxHintBytes = 400

// hintFor gives the transcription model proper nouns to expect.
func hintFor(ep store.Episode) string {
	s := strings.Join(strings.Fields(ep.PodcastTitle+" "+ep.Title+" "+ep.Notes), " ")
	if len(s) > maxHintBytes {
		s = strings.ToValidUTF8(s[:maxHintBytes], "")
	}
	return s
}

// Prepare readies the queue and the work directory after a restart.
func (w *Worker) Prepare(ctx context.Context) error {
	old, err := filepath.Glob(filepath.Join(w.cfg.WorkDir, "episode-*"))
	if err != nil {
		return err
	}
	for _, d := range old {
		if err := os.RemoveAll(d); err != nil {
			return fmt.Errorf("worker: clean work dir: %w", err)
		}
	}
	return w.st.RequeueRunning(ctx)
}
