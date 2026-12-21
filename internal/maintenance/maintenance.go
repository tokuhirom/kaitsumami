// Package maintenance backs the database and the subscription list up,
// daily and shortly after the subscriptions change.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/tokuhirom/kaitsumami/internal/feed"
	"github.com/tokuhirom/kaitsumami/internal/jst"
	"github.com/tokuhirom/kaitsumami/internal/store"
)

const (
	backupTimeout = 5 * time.Minute
	checkInterval = time.Hour
	// changeDelay batches a burst of subscription changes into one backup.
	changeDelay = time.Minute
)

// RemoteUploader mirrors a local snapshot to off-host storage, e.g.
// *internal/remotebackup.Client.
type RemoteUploader interface {
	Store(ctx context.Context, key, localPath string) error
}

// Config controls backups. BackupDir == "" disables them.
type Config struct {
	BackupDir   string
	Generations int            // local snapshots to keep per extension; <= 0 keeps all
	Remote      RemoteUploader // nil disables mirroring
}

// Runner writes the backups.
type Runner struct {
	st      *store.Store
	cfg     Config
	changed chan struct{}
}

// NewRunner builds a Runner.
func NewRunner(st *store.Store, cfg Config) *Runner {
	return &Runner{st: st, cfg: cfg, changed: make(chan struct{}, 1)}
}

// SubscriptionsChanged asks for a backup soon.
func (r *Runner) SubscriptionsChanged() {
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

// Run blocks until ctx is canceled. It checks hourly whether today's backup
// exists, so restarts and downtime can't make a day go missing for long.
func (r *Runner) Run(ctx context.Context) error {
	if r.cfg.BackupDir == "" {
		<-ctx.Done()
		return ctx.Err()
	}
	r.backupIfMissingToday(ctx)
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	var delayed <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			if delayed != nil {
				r.runBackup(ctx) // don't lose a change made just before shutdown
			}
			return ctx.Err()
		case <-ticker.C:
			r.backupIfMissingToday(ctx)
		case <-r.changed:
			delayed = time.After(changeDelay)
		case <-delayed:
			delayed = nil
			r.runBackup(ctx)
		}
	}
}

func snapshotName(now time.Time, ext string) string {
	return "kaitsumami-" + now.In(jst.Zone).Format("20060102") + ext
}

func (r *Runner) backupIfMissingToday(ctx context.Context) {
	_, err := os.Stat(filepath.Join(r.cfg.BackupDir, snapshotName(time.Now(), ".db")))
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		r.runBackup(ctx)
	default:
		slog.Error("maintenance: check today's backup", "error", err)
	}
}

func (r *Runner) runBackup(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), backupTimeout)
	defer cancel()
	ran, err := r.Backup(ctx, time.Now())
	if err != nil {
		slog.Error("maintenance: backup", "error", err)
	} else if ran {
		slog.Info("maintenance: backup complete", "dir", r.cfg.BackupDir, "remote", r.cfg.Remote != nil)
	}
}

// Backup writes kaitsumami-YYYYMMDD.{db,opml}, overwriting earlier ones of
// the same day, and uploads both. ran is false when there was nothing worth
// saving: a DB that has never had a subscription is most likely a fresh
// start after a failed restore, and must not overwrite a good backup.
func (r *Runner) Backup(ctx context.Context, now time.Time) (ran bool, err error) {
	any, err := r.st.HasPodcasts(ctx)
	if err != nil {
		return false, err
	}
	if !any {
		return false, nil
	}
	if err := os.MkdirAll(r.cfg.BackupDir, 0o700); err != nil {
		return false, fmt.Errorf("mkdir %s: %w", r.cfg.BackupDir, err)
	}

	dbName, opmlName := snapshotName(now, ".db"), snapshotName(now, ".opml")
	dbPath, opmlPath := filepath.Join(r.cfg.BackupDir, dbName), filepath.Join(r.cfg.BackupDir, opmlName)
	if err := r.st.BackupTo(ctx, dbPath); err != nil {
		return false, err
	}
	opml, err := ExportOPML(ctx, r.st)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(opmlPath, opml, 0o600); err != nil {
		return false, fmt.Errorf("write opml: %w", err)
	}
	if err := prune(r.cfg.BackupDir, r.cfg.Generations, dbName+".tmp"); err != nil {
		slog.Error("maintenance: prune local backups", "error", err)
	}

	if r.cfg.Remote != nil {
		// The list is the part that hurts most to lose: try both uploads
		// even if one fails.
		if err := errors.Join(
			r.cfg.Remote.Store(ctx, opmlName, opmlPath),
			r.cfg.Remote.Store(ctx, dbName, dbPath),
		); err != nil {
			return false, fmt.Errorf("local backup written, but the upload failed: %w", err)
		}
	}
	return true, nil
}

// ExportOPML renders the active subscriptions.
func ExportOPML(ctx context.Context, st *store.Store) ([]byte, error) {
	ps, err := st.ListPodcasts(ctx)
	if err != nil {
		return nil, err
	}
	subs := make([]feed.Subscription, 0, len(ps))
	for _, p := range ps {
		subs = append(subs, feed.Subscription{Title: p.Title, FeedURL: p.FeedURL, SiteURL: p.SiteURL})
	}
	return feed.RenderOPML(subs)
}

var backupName = regexp.MustCompile(`^kaitsumami-\d{8}(\.db|\.opml|\.db\.tmp)$`)

// prune keeps the newest `keep` snapshots per extension and removes temp
// files of interrupted backups. Other files in dir are never touched.
func prune(dir string, keep int, currentTmp string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	byExt := map[string][]string{}
	for _, e := range ents {
		if m := backupName.FindStringSubmatch(e.Name()); m != nil && e.Type().IsRegular() {
			byExt[m[1]] = append(byExt[m[1]], e.Name())
		}
	}
	var targets []string
	for ext, names := range byExt {
		sort.Strings(names)
		switch {
		case ext == ".db.tmp":
			for _, n := range names {
				if n != currentTmp {
					targets = append(targets, n)
				}
			}
		case keep > 0 && len(names) > keep:
			targets = append(targets, names[:len(names)-keep]...)
		}
	}
	var errs []error
	for _, n := range targets {
		errs = append(errs, os.Remove(filepath.Join(dir, n)))
	}
	return errors.Join(errs...)
}
