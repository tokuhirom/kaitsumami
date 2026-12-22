package worker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokuhirom/kaitsumami/internal/ai"
	"github.com/tokuhirom/kaitsumami/internal/audio"
	"github.com/tokuhirom/kaitsumami/internal/fakes"
	"github.com/tokuhirom/kaitsumami/internal/safehttp"
	"github.com/tokuhirom/kaitsumami/internal/store"
	"github.com/tokuhirom/kaitsumami/internal/summarize"
)

type env struct {
	t        *testing.T
	st       *store.Store
	ai       *fakes.AI
	w        *Worker
	show     atomic.Pointer[string] // the served feed
	host     string
	audioHit atomic.Int32
	now      time.Time
}

func newEnv(t *testing.T, tweak func(*Config)) *env {
	t.Helper()
	if err := audio.CheckTools(); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	mp3 := filepath.Join(dir, "a.mp3")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=130", mp3).CombinedOutput(); err != nil {
		t.Fatalf("generate audio: %v: %s", err, out)
	}
	e := &env{t: t, ai: &fakes.AI{Key: "key"}, now: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)}
	mux := http.NewServeMux()
	mux.HandleFunc("/feed.xml", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(*e.show.Load())) })
	mux.HandleFunc("/site", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html><head><link rel="alternate" type="application/rss+xml" href="/feed.xml"></head></html>`))
	})
	mux.HandleFunc("/a.mp3", func(w http.ResponseWriter, r *http.Request) { e.audioHit.Add(1); http.ServeFile(w, r, mp3) })
	mux.HandleFunc("/text.mp3", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not audio")) })
	mux.Handle("/v1/", e.ai)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e.host = srv.URL

	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.st = st

	cfg := Config{
		WorkDir: filepath.Join(dir, "work"), ScanInterval: time.Hour, LatestEpisodes: 1, MaxEpisodeMinutes: 60,
		MaxAudioBytes: 10 << 20, ChunkSec: 60, Summary: summarize.Options{Lines: 30, SectionChars: 1000},
		Prices: Prices{YenPerMinute: 0.5, YenPer10kInput: 0.15, YenPer10kOutput: 0.75},
	}
	if tweak != nil {
		tweak(&cfg)
	}
	client := &ai.Client{BaseURL: srv.URL + "/v1", APIKey: "key", Model: "m", Backoff: time.Millisecond}
	e.w = New(st, safehttp.New("test", true), client, API{"p", "whisper"}, client, API{"p", "gpt"}, cfg)
	e.w.now = func() time.Time { return e.now }
	return e
}

func (e *env) serve(title, lang string, eps ...fakes.Episode) {
	x := fakes.FeedXML(e.host, title, lang, "", eps)
	e.show.Store(&x)
}

func ep(n int) fakes.Episode {
	return fakes.Episode{
		GUID: fmt.Sprintf("g%d", n), Title: fmt.Sprintf("Episode %d", n), AudioPath: fmt.Sprintf("/a.mp3?%d", n),
		Date: time.Date(2026, 12, n, 0, 0, 0, 0, time.UTC).Format(time.RFC1123Z), Notes: "SQLite, WAL",
	}
}

func (e *env) subscribe() int64 {
	e.t.Helper()
	id, err := e.w.Subscribe(context.Background(), e.host+"/feed.xml")
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) process() {
	e.t.Helper()
	if err := e.w.ProcessQueue(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) episodes(podcast int64) map[string]store.Episode {
	e.t.Helper()
	eps, err := e.st.ListEpisodes(context.Background(), podcast)
	if err != nil {
		e.t.Fatal(err)
	}
	m := map[string]store.Episode{}
	for _, x := range eps {
		m[x.GUID] = x
	}
	return m
}

func TestPipeline(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.serve("Solo Notes", "en-us", ep(1), ep(3), ep(2))
	id := e.subscribe()
	e.process()

	eps := e.episodes(id)
	got := eps["g3"]
	if got.Status != store.StatusDone || got.Summary != fakes.Summary || got.DurationSec != 130 {
		t.Fatalf("newest episode = %+v", got)
	}
	if eps["g1"].Status != store.StatusSkipped || eps["g2"].Status != store.StatusSkipped {
		t.Error("older episodes were not left alone")
	}
	// 130 s in 60 s chunks. An English show must not be transcribed with the
	// API's default language, Japanese.
	langs, hints := e.ai.Transcriptions()
	if strings.Join(langs, ",") != "en,en,en" || !strings.Contains(hints[0], "SQLite") {
		t.Errorf("languages = %v, hints = %q", langs, hints)
	}
	parts, err := e.st.Parts(context.Background(), got.ID)
	if err != nil || len(parts) != 3 || parts[1].StartSec < 58 || parts[1].StartSec > 60 {
		t.Fatalf("parts = %+v, %v", parts, err)
	}
	// 3 requests, each rounded up to a minute, plus one chat call.
	want := (1+1+1)*0.5 + (2000*0.15+400*0.75)/10000
	if diff := got.Yen - want; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("yen = %v, want %v", got.Yen, want)
	}
	if left, _ := os.ReadDir(e.w.cfg.WorkDir); len(left) != 0 {
		t.Errorf("work dir not cleaned: %v", left)
	}

	// Redoing it by hand reuses the transcript and keeps its feed position.
	first := got.CompletedAt
	e.now = e.now.Add(time.Hour)
	if err := e.st.Enqueue(context.Background(), got.ID); err != nil {
		t.Fatal(err)
	}
	e.process()
	if langs, _ := e.ai.Transcriptions(); len(langs) != 3 {
		t.Errorf("transcribed again: %d requests", len(langs))
	}
	if again := e.episodes(id)["g3"]; !again.CompletedAt.Equal(first) || len(e.ai.Prompts()) != 2 {
		t.Errorf("completed_at moved from %v to %v", first, again.CompletedAt)
	}
}

func TestScan_QueuesOnlyNewEpisodes(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.serve("Show", "ja", ep(1))
	id := e.subscribe()
	e.process()

	scan := func() {
		t.Helper()
		e.now = e.now.Add(2 * time.Hour)
		if err := e.w.ScanDue(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	scan()
	if n := len(e.episodes(id)); n != 1 {
		t.Fatalf("%d episodes after an unchanged scan", n)
	}
	e.serve("Show", "ja", ep(2), ep(1))
	scan()
	if got := e.episodes(id)["g2"].Status; got != store.StatusQueued {
		t.Errorf("new episode is %q", got)
	}

	// The host changes every GUID: nothing may be paid for twice.
	a, b := ep(2), ep(1)
	a.GUID, b.GUID = "new-2", "new-1"
	a.AudioPath, b.AudioPath = "/a.mp3?x2", "/a.mp3?x1"
	e.serve("Show", "ja", a, b)
	scan()
	if n := len(e.episodes(id)); n != 2 {
		t.Errorf("%d episodes after a GUID change, want 2", n)
	}
}

func TestResume_DoesNotPayTwice(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.ai.FailTranscribe = func(n int) int {
		if n == 1 { // the second chunk, once
			return http.StatusUnauthorized
		}
		return 0
	}
	e.serve("Show", "ja", ep(1))
	id := e.subscribe()
	e.process()
	got := e.episodes(id)["g1"]
	if got.Status != store.StatusQueued || got.Attempts != 1 || !strings.Contains(got.Message, "401") {
		t.Fatalf("after a failure: %+v", got)
	}
	e.process()
	if langs, _ := e.ai.Transcriptions(); len(langs) != 2 {
		t.Fatal("retried before its time")
	}
	e.now = e.now.Add(time.Hour)
	e.process()
	got = e.episodes(id)["g1"]
	langs, _ := e.ai.Transcriptions()
	if got.Status != store.StatusDone || len(langs) != 4 { // 1 ok + 1 failed + the 2 missing ones
		t.Errorf("status %q after %d requests", got.Status, len(langs))
	}
	u, err := e.st.Usage(context.Background(), 1)
	if err != nil || len(u) != 1 || u[0].TranscribeCalls != 3 {
		t.Errorf("usage = %+v, %v", u, err)
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()
	t.Run("length from the feed", func(t *testing.T) {
		e := newEnv(t, nil)
		long := ep(1)
		long.Duration = "1:00:01"
		e.serve("Show", "ja", long)
		id := e.subscribe()
		e.process()
		got := e.episodes(id)["g1"]
		if got.Status != store.StatusSkipped || e.audioHit.Load() != 0 {
			t.Fatalf("long episode: %+v, %d downloads", got, e.audioHit.Load())
		}
		if err := e.st.Enqueue(context.Background(), got.ID); err != nil {
			t.Fatal(err)
		}
		e.process()
		if got := e.episodes(id)["g1"]; got.Status != store.StatusDone {
			t.Errorf("asked for by hand: %+v", got)
		}
	})
	t.Run("length from the audio", func(t *testing.T) {
		e := newEnv(t, func(c *Config) { c.MaxEpisodeMinutes = 1 })
		e.serve("Show", "ja", ep(1)) // the feed doesn't say how long it is
		id := e.subscribe()
		e.process()
		langs, _ := e.ai.Transcriptions()
		if got := e.episodes(id)["g1"]; got.Status != store.StatusSkipped || len(langs) != 0 {
			t.Errorf("got %+v after %d requests", got, len(langs))
		}
	})
	t.Run("budget", func(t *testing.T) {
		e := newEnv(t, func(c *Config) { c.MonthlyBudgetYen = 1 }) // two 0.5 yen chunks
		e.serve("Show", "ja", ep(1))
		id := e.subscribe()
		e.process()
		langs, _ := e.ai.Transcriptions()
		got := e.episodes(id)["g1"]
		if got.Status != store.StatusQueued || !strings.Contains(got.Message, "上限") || len(langs) != 2 {
			t.Fatalf("got %+v after %d requests", got, len(langs))
		}
		e.now = time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC) // January in JST
		e.process()
		if got := e.episodes(id)["g1"]; got.Status != store.StatusDone {
			t.Errorf("next month: %+v", got)
		}
	})
	t.Run("not audio", func(t *testing.T) {
		e := newEnv(t, nil)
		bad := ep(1)
		bad.AudioPath = "/text.mp3"
		e.serve("Show", "ja", bad)
		id := e.subscribe()
		e.process()
		if got := e.episodes(id)["g1"]; got.Status != store.StatusFailed {
			t.Errorf("got %+v", got)
		}
	})
}

func TestShutdown_RequeuesTheEpisode(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	e.ai.Say = func(n int, _ string) string {
		if n == 1 {
			cancel()
			time.Sleep(50 * time.Millisecond)
		}
		return "text"
	}
	e.serve("Show", "ja", ep(1))
	id := e.subscribe()
	_ = e.w.ProcessQueue(ctx)
	got := e.episodes(id)["g1"]
	if got.Status != store.StatusQueued || got.Attempts != 0 || got.Message != "" {
		t.Errorf("after shutdown: %+v", got)
	}
}

func TestSubscribe_FindsTheFeedOfASite(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	e.serve("ひとりラジオ", "en", ep(1)) // wrong tag, Japanese title
	id, err := e.w.Subscribe(context.Background(), e.host+"/site")
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.st.GetPodcast(context.Background(), id)
	if err != nil || p.FeedURL != e.host+"/feed.xml" || p.Title != "ひとりラジオ" {
		t.Errorf("podcast = %+v, %v", p, err)
	}
	if _, err := e.w.Subscribe(context.Background(), e.host+"/a.mp3"); err == nil {
		t.Error("subscribed to an audio file")
	}
}

func TestLoopsAreCutFromThePromptOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	// One loop runs across the cut between two chunks.
	said := []string{"前半の話です。" + strings.Repeat("ふん", 3), strings.Repeat("ふん", 4) + "後半の話です。", "おわり。"}
	e.ai.Say = func(n int, _ string) string { return said[n] }
	e.serve("Solo Notes", "ja", ep(1))
	id := e.subscribe()
	e.process()

	prompts := strings.Join(e.ai.Prompts(), "\n")
	if !strings.Contains(prompts, "前半の話です。ふんふん…後半の話です。") || strings.Contains(prompts, "ふんふんふん") {
		t.Errorf("prompts = %s", prompts)
	}
	parts, err := e.st.Parts(context.Background(), e.episodes(id)["g1"].ID)
	if err != nil || len(parts) != 3 || parts[0].Text != said[0] || parts[1].Text != said[1] {
		t.Errorf("the stored transcript changed: %+v, %v", parts, err)
	}
}
