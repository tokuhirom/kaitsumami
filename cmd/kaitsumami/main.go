// Command kaitsumami is the podcast summary server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tokuhirom/kaitsumami/internal/ai"
	"github.com/tokuhirom/kaitsumami/internal/audio"
	"github.com/tokuhirom/kaitsumami/internal/config"
	"github.com/tokuhirom/kaitsumami/internal/directory"
	"github.com/tokuhirom/kaitsumami/internal/feed"
	"github.com/tokuhirom/kaitsumami/internal/maintenance"
	"github.com/tokuhirom/kaitsumami/internal/remotebackup"
	"github.com/tokuhirom/kaitsumami/internal/restore"
	"github.com/tokuhirom/kaitsumami/internal/safehttp"
	"github.com/tokuhirom/kaitsumami/internal/store"
	"github.com/tokuhirom/kaitsumami/internal/summarize"
	"github.com/tokuhirom/kaitsumami/internal/web"
	"github.com/tokuhirom/kaitsumami/internal/worker"
)

// version is injected via -ldflags "-X main.version=...".
var version = "dev"

const usageText = `usage: kaitsumami <command> [args]

commands:
  serve                     run the web server and the background worker
  url                       print each show's secret feed URL (only the path without KT_BASE_URL)
  rotate-url                replace every feed's secret URL; the earlier ones stop working
  import-opml <file.opml>   subscribe to every feed in an OPML file
  backup [dest.db]          back up now: to dest.db, or like the daily backup
  version                   print the version`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usageText)
		os.Exit(1)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "url":
		err = cmdURL(false)
	case "rotate-url":
		err = cmdURL(true)
	case "import-opml":
		err = cmdImportOPML(os.Args[2:])
	case "backup":
		err = cmdBackup(os.Args[2:])
	case "version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Println(usageText)
	default:
		fmt.Fprintln(os.Stderr, usageText)
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "kaitsumami:", err)
		os.Exit(1)
	}
}

// openExisting opens the DB for a one-off command. It refuses to create
// one: an empty DB would stop serve from restoring the backup.
func openExisting() (config.Config, *store.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return cfg, nil, err
	}
	if _, err := os.Stat(cfg.DBPath); err != nil {
		return cfg, nil, fmt.Errorf("DB がまだありません。先に kaitsumami serve を起動してください: %w", err)
	}
	st, err := store.Open(cfg.DBPath)
	return cfg, st, err
}

func cmdURL(rotate bool) error {
	cfg, st, err := openExisting()
	if err != nil {
		return err
	}
	defer st.Close()
	get := st.FeedKey
	if rotate {
		get = st.RotateFeedKey
	}
	key, err := get(context.Background())
	if err != nil {
		return err
	}
	ps, err := st.ListPodcasts(context.Background())
	if err != nil {
		return err
	}
	if len(ps) == 0 {
		fmt.Fprintln(os.Stderr, "番組がまだ登録されていません。フィードは番組ごとにあります。")
	}
	for _, p := range ps {
		fmt.Printf("%s\t%s\n", cfg.BaseURL+web.FeedPath(key, p.ID), strings.Join(strings.Fields(p.Title), " "))
	}
	return nil
}

func cmdImportOPML(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: kaitsumami import-opml <file.opml>")
	}
	f, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer f.Close()
	subs, err := feed.ParseOPML(f)
	if err != nil {
		return err
	}
	_, st, err := openExisting()
	if err != nil {
		return err
	}
	defer st.Close()
	n, err := web.ImportSubscriptions(context.Background(), st, subs, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("imported %d feed(s)\n", n)
	return nil
}

func cmdBackup(args []string) error {
	cfg, st, err := openExisting()
	if err != nil {
		return err
	}
	defer st.Close()
	if len(args) == 1 {
		return st.BackupTo(context.Background(), args[0])
	}
	if cfg.BackupDir == "" {
		return errors.New("KT_BACKUP_DIR is not set; pass a destination: kaitsumami backup <dest.db>")
	}
	ran, err := newMaintenance(st, cfg, remoteClient(cfg)).Backup(context.Background(), time.Now())
	if err != nil {
		return err
	}
	if !ran {
		return errors.New("番組が一つも登録されていないので、バックアップしませんでした")
	}
	return nil
}

func remoteClient(cfg config.Config) *remotebackup.Client {
	b := cfg.BackupRemote
	if b.Endpoint == "" {
		return nil
	}
	return remotebackup.New(remotebackup.Config{
		Endpoint: b.Endpoint, Region: b.Region, Bucket: b.Bucket, AccessKey: b.AccessKey, SecretKey: b.SecretKey,
		Prefix: b.Prefix, Generations: b.Generations,
	})
}

func newMaintenance(st *store.Store, cfg config.Config, remote *remotebackup.Client) *maintenance.Runner {
	mc := maintenance.Config{BackupDir: cfg.BackupDir, Generations: cfg.BackupGenerations}
	if remote != nil { // keep a nil pointer from becoming a non-nil interface
		mc.Remote = remote
	}
	return maintenance.NewRunner(st, mc)
}

func cmdServe(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	fs.StringVar(&cfg.Listen, "listen", cfg.Listen, "address to listen on (overrides KT_LISTEN)")
	_ = fs.Parse(args) // flag.ExitOnError already exits on parse failure

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	remote := remoteClient(cfg)
	restoreCfg := restore.Config{BackupDir: cfg.BackupDir}
	if remote != nil {
		restoreCfg.Remote = remote
	}
	if err := restore.IfMissing(ctx, cfg.DBPath, restoreCfg); err != nil {
		return fmt.Errorf("restore db: %w", err)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if _, err := st.FeedKey(ctx); err != nil {
		return err
	}

	tr := &ai.Client{BaseURL: cfg.Transcribe.BaseURL, APIKey: cfg.Transcribe.APIKey, Model: cfg.Transcribe.Model, ResponseFormat: cfg.Transcribe.ResponseFormat}
	ch := &ai.Client{BaseURL: cfg.Chat.BaseURL, APIKey: cfg.Chat.APIKey, Model: cfg.Chat.Model, ReasoningEffort: cfg.Chat.ReasoningEffort}
	w := worker.New(st, safehttp.New(cfg.UserAgent, cfg.AllowPrivateNetworks),
		tr, worker.API{Provider: tr.Host(), Model: tr.Model}, ch, worker.API{Provider: ch.Host(), Model: ch.Model},
		worker.Config{
			WorkDir: cfg.WorkDir, ScanInterval: cfg.ScanInterval, LatestEpisodes: cfg.LatestEpisodes,
			MaxEpisodeMinutes: cfg.MaxEpisodeMinutes, MonthlyBudgetYen: cfg.MonthlyBudgetYen,
			MaxAudioBytes: int64(cfg.MaxAudioMB) << 20, ChunkSec: cfg.ChunkMinutes * 60,
			Summary: summarize.Options{Lines: cfg.SummaryLines, SectionChars: cfg.SectionChars},
			Prices: worker.Prices{
				YenPerMinute: cfg.Prices.YenPerMinute, YenPer10kInput: cfg.Prices.YenPer10kInput, YenPer10kOutput: cfg.Prices.YenPer10kOutput,
			},
		})
	if err := w.Prepare(ctx); err != nil {
		return err
	}
	maint := newMaintenance(st, cfg, remote)
	if cfg.AdminPassword == "" {
		slog.Warn("kaitsumami: KT_ADMIN_PASSWORD is not set, so every page but the feeds is closed")
	}

	problem := setupProblem(cfg)
	if problem != "" {
		slog.Warn("kaitsumami: episodes will not be processed", "problem", problem)
	}
	handler, err := web.New(st, w, directory.NewITunes(cfg.Directory.BaseURL, cfg.Directory.Country), maint.SubscriptionsChanged, web.Options{
		BaseURL: cfg.BaseURL, LatestEpisodes: cfg.LatestEpisodes, MonthlyBudgetYen: cfg.MonthlyBudgetYen,
		YenPerMinute: cfg.Prices.YenPerMinute, PricesKnown: cfg.Prices.AudioKnown && cfg.Prices.ChatKnown,
		Problem: problem, Version: version, AdminUser: cfg.AdminUser, AdminPassword: cfg.AdminPassword,
	})
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: cfg.Listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}

	jobs := map[string]func(context.Context) error{
		"scanner":     w.RunScanner,
		"maintenance": maint.Run,
		"http": func(context.Context) error {
			if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}
	if problem == "" {
		jobs["processor"] = w.RunProcessor
	}
	slog.Info("kaitsumami: starting", "addr", cfg.Listen, "db", cfg.DBPath, "version", version,
		"backup", cfg.BackupDir != "", "remote_backup", remote != nil)
	slog.Info("kaitsumami: run `kaitsumami url` to see the addresses of the feeds")

	// The first job to fail stops the others.
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	var wg sync.WaitGroup
	errCh := make(chan error, len(jobs))
	for name, run := range jobs {
		wg.Go(func() {
			if err := run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
				errCh <- fmt.Errorf("%s: %w", name, err)
				stop()
			}
		})
	}
	<-runCtx.Done()
	slog.Info("kaitsumami: shutting down")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("kaitsumami: http shutdown", "error", err)
	}
	wg.Wait()
	close(errCh)
	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// setupProblem names what keeps episodes from being processed. The server
// still starts, so shows can be added and the message is seen in the UI.
func setupProblem(cfg config.Config) string {
	var ps []string
	if err := audio.CheckTools(); err != nil {
		ps = append(ps, err.Error())
	}
	if cfg.Chat.BaseURL == config.SakuraAIBaseURL && cfg.Chat.APIKey == "" {
		ps = append(ps, "KT_AI_API_KEY が設定されていません")
	} else if cfg.Transcribe.BaseURL == config.SakuraAIBaseURL && cfg.Transcribe.APIKey == "" {
		ps = append(ps, "KT_TRANSCRIBE_API_KEY が設定されていません")
	}
	if len(ps) == 0 {
		return ""
	}
	return "文字起こしと要約を止めています。" + strings.Join(ps, "。") + "。"
}
