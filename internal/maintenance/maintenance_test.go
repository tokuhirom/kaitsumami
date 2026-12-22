package maintenance_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tokuhirom/kaitsumami/internal/fakes"
	"github.com/tokuhirom/kaitsumami/internal/maintenance"
	"github.com/tokuhirom/kaitsumami/internal/remotebackup"
	"github.com/tokuhirom/kaitsumami/internal/restore"
	"github.com/tokuhirom/kaitsumami/internal/store"
)

func open(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func remote(t *testing.T, s3 *fakes.S3, generations int) *remotebackup.Client {
	t.Helper()
	srv := httptest.NewServer(s3)
	t.Cleanup(srv.Close)
	return remotebackup.New(remotebackup.Config{
		Endpoint: srv.URL, Region: "jp-north-1", Bucket: s3.Bucket, AccessKey: "a", SecretKey: "s",
		Prefix: "kaitsumami/", Generations: generations,
	})
}

// The whole point: lose the machine, keep the subscriptions, the
// transcripts and the key of the feeds' URLs.
func TestBackupThenRestoreFromS3(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := open(t, filepath.Join(dir, "live.db"))
	s3 := &fakes.S3{Bucket: "b"}
	client := remote(t, s3, 2)
	r := maintenance.NewRunner(st, maintenance.Config{BackupDir: filepath.Join(dir, "backup"), Generations: 2, Remote: client})
	day := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC) // already the 21st in JST

	if ran, err := r.Backup(ctx, day); err != nil || ran || len(s3.Keys()) != 0 {
		t.Fatalf("an empty DB was backed up: %v, %v, %v", ran, err, s3.Keys())
	}

	id, err := st.Subscribe(ctx, "https://example.com/feed.xml", store.PodcastMeta{Title: "A & B"}, day)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveScan(ctx, id, store.PodcastMeta{Title: "A & B"}, "", "", []store.EpisodeInput{{GUID: "g", Title: "t", AudioURL: "https://example.com/a.mp3"}}, 1, day, day); err != nil {
		t.Fatal(err)
	}
	ep, err := st.ClaimNext(ctx, day)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SavePart(ctx, ep.ID, store.Part{Text: "全文"}); err != nil {
		t.Fatal(err)
	}
	key, err := st.FeedKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if ran, err := r.Backup(ctx, day.AddDate(0, 0, i)); err != nil || !ran {
			t.Fatalf("backup %d: %v, %v", i, ran, err)
		}
	}
	want := []string{
		"kaitsumami/kaitsumami-20261222.db", "kaitsumami/kaitsumami-20261222.opml",
		"kaitsumami/kaitsumami-20261223.db", "kaitsumami/kaitsumami-20261223.opml",
	}
	if got := s3.Keys(); !slices.Equal(got, want) {
		t.Errorf("remote objects = %v, want %v", got, want)
	}
	if local, _ := os.ReadDir(filepath.Join(dir, "backup")); len(local) != 4 {
		t.Errorf("local files = %v", local)
	}
	if opml := string(s3.Object(want[3])); !strings.Contains(opml, `xmlUrl="https://example.com/feed.xml"`) || !strings.Contains(opml, "A &amp; B") {
		t.Errorf("opml = %s", opml)
	}

	fresh := filepath.Join(t.TempDir(), "new.db")
	if err := restore.IfMissing(ctx, fresh, restore.Config{Remote: client}); err != nil {
		t.Fatal(err)
	}
	st2 := open(t, fresh)
	if ps, err := st2.ListPodcasts(ctx); err != nil || len(ps) != 1 || ps[0].Title != "A & B" {
		t.Errorf("restored podcasts = %+v, %v", ps, err)
	}
	if parts, err := st2.Parts(ctx, ep.ID); err != nil || len(parts) != 1 || parts[0].Text != "全文" {
		t.Errorf("restored transcript = %+v, %v", parts, err)
	}
	if got, _ := st2.FeedKey(ctx); got != key {
		t.Error("the feeds' URLs changed")
	}
}

type brokenRemote struct{ keys []string }

func (b *brokenRemote) Store(_ context.Context, key, _ string) error {
	b.keys = append(b.keys, key)
	return errors.New("unreachable")
}

func TestBackup_ReportsAFailedUpload(t *testing.T) {
	st := open(t, filepath.Join(t.TempDir(), "live.db"))
	if _, err := st.Subscribe(context.Background(), "https://example.com/f", store.PodcastMeta{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	b, dir := &brokenRemote{}, t.TempDir()
	r := maintenance.NewRunner(st, maintenance.Config{BackupDir: dir, Remote: b})
	if _, err := r.Backup(context.Background(), time.Now()); err == nil {
		t.Error("the failed upload went unnoticed")
	}
	if local, _ := os.ReadDir(dir); len(local) != 2 || len(b.keys) != 2 {
		t.Errorf("local = %v, attempted = %v", local, b.keys)
	}
}
