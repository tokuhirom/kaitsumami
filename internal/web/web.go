// Package web serves the summary feed and the pages, all below one
// unguessable path segment. Reading needs only that URL, so that feed
// readers work; everything under admin/ also needs HTTP Basic auth.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tokuhirom/kaitsumami/internal/directory"
	"github.com/tokuhirom/kaitsumami/internal/feed"
	"github.com/tokuhirom/kaitsumami/internal/jst"
	"github.com/tokuhirom/kaitsumami/internal/maintenance"
	"github.com/tokuhirom/kaitsumami/internal/store"
	"github.com/tokuhirom/kaitsumami/internal/summarize"
)

const (
	feedItems    = 50
	homeItems    = 30
	maxFormBytes = 64 << 10
	maxOPMLBytes = 5 << 20
	maxOPMLFeeds = 500
	previewItems = 10
	usageMonths  = 12
	fetchTimeout = 45 * time.Second
	pendingItems = 50
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed style.css
var styleCSS []byte

// Subscriber is the part of *worker.Worker the pages need.
type Subscriber interface {
	FetchPodcast(ctx context.Context, rawURL string) (string, *feed.Podcast, error)
	Subscribe(ctx context.Context, rawURL string) (int64, error)
	Wake()
	Rescan()
}

// Options are the settings the pages use or show.
type Options struct {
	BaseURL          string // "" derives the origin from each request
	LatestEpisodes   int
	MonthlyBudgetYen int
	YenPerMinute     float64
	PricesKnown      bool
	Problem          string // a configuration problem that keeps episodes from being processed
	Version          string
	AdminUser        string
	AdminPassword    string // "" closes the admin pages
}

// Server is the HTTP handler.
type Server struct {
	st        *store.Store
	sub       Subscriber
	dir       directory.Directory
	onChanged func() // the subscription list changed
	opts      Options
	pages     map[string]*template.Template
	mux       *http.ServeMux
	csrf      *http.CrossOriginProtection
	now       func() time.Time
}

// New builds the handler.
func New(st *store.Store, sub Subscriber, dir directory.Directory, onChanged func(), opts Options) (*Server, error) {
	s := &Server{st: st, sub: sub, dir: dir, onChanged: onChanged, opts: opts, pages: map[string]*template.Template{}, now: time.Now}
	for _, name := range []string{"home", "admin", "episode", "transcript", "podcasts", "podcast", "add", "preview", "costs", "error"} {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("web: parse %s: %w", name, err)
		}
		s.pages[name] = t
	}

	// Browsers attach Basic credentials to cross-site form posts too, so the
	// admin forms need a check of their own.
	s.csrf = http.NewCrossOriginProtection()
	if opts.BaseURL != "" {
		// For a reverse proxy that rewrites Host.
		if err := s.csrf.AddTrustedOrigin(opts.BaseURL); err != nil {
			return nil, fmt.Errorf("web: KT_BASE_URL: %w", err)
		}
	}
	s.csrf.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.message(w, r, http.StatusForbidden, "受け付けられません", "ほかのサイトから送られた操作は受け付けません。このサイトの画面からやり直してください。")
	}))

	admin := http.NewServeMux()
	admin.HandleFunc("GET /admin/{$}", s.admin)
	admin.HandleFunc("GET /admin/podcasts", s.podcasts)
	admin.HandleFunc("POST /admin/podcasts", s.subscribe)
	admin.HandleFunc("GET /admin/podcasts/add", s.add)
	admin.HandleFunc("GET /admin/podcasts/preview", s.preview)
	admin.HandleFunc("GET /admin/podcasts.opml", s.exportOPML)
	admin.HandleFunc("POST /admin/podcasts.opml", s.importOPML)
	admin.HandleFunc("GET /admin/podcasts/{id}", s.podcast)
	admin.HandleFunc("POST /admin/podcasts/{id}/unsubscribe", s.unsubscribe)
	admin.HandleFunc("POST /admin/podcasts/{id}/language", s.language)
	admin.HandleFunc("POST /admin/episodes/{id}/process", s.process)
	admin.HandleFunc("GET /admin/costs", s.costs)

	// Nothing on this mux itself may change state: only admin/ is guarded.
	m := http.NewServeMux()
	m.HandleFunc("GET /{$}", s.home)
	m.HandleFunc("GET /feed.xml", s.feed)
	m.HandleFunc("GET /style.css", s.style)
	m.HandleFunc("GET /episodes/{id}", s.episode)
	m.HandleFunc("GET /episodes/{id}/transcript", s.transcript)
	m.Handle("/admin/", s.requireAdmin(s.csrf.Handler(admin)))
	s.mux = m
	return s, nil
}

// requireAdmin asks for the admin credentials. It covers a whole subtree
// rather than single routes, so a new admin route can't be left open.
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	want := credentialHash(s.opts.AdminUser, s.opts.AdminPassword)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.opts.AdminPassword == "" {
			s.message(w, r, http.StatusForbidden, "管理画面は閉じています",
				"パスワードが設定されていません。サーバーに KT_ADMIN_PASSWORD を設定して再起動してください。")
			return
		}
		user, password, _ := r.BasicAuth()
		got := credentialHash(user, password)
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="kaitsumami", charset="UTF-8"`)
			s.message(w, r, http.StatusUnauthorized, "認証が必要です", "番組の登録や設定には、ユーザー名とパスワードが必要です。")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// credentialHash makes the comparison independent of the lengths. The user
// name can't contain a colon, so the joined form is unambiguous.
func credentialHash(user, password string) [sha256.Size]byte {
	return sha256.Sum256([]byte(user + ":" + password))
}

type rootKey struct{}

// ServeHTTP checks the secret and strips it before routing.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	// Other sites never see the URL. Not "no-referrer": that also blanks the
	// Origin header of our own forms, which the cross-site check needs when
	// the site is served over plain HTTP.
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-cache")
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'self'; img-src https: http:; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")

	if r.URL.Path == "/healthz" {
		_, _ = w.Write([]byte("ok\n"))
		return
	}
	secret, err := s.st.Secret(r.Context())
	if err != nil {
		slog.Error("web: read secret", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	got, rest, found := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
		http.NotFound(w, r)
		return
	}
	root := "/" + secret + "/"
	if !found {
		http.Redirect(w, r, root, http.StatusSeeOther)
		return
	}
	r2 := r.Clone(context.WithValue(r.Context(), rootKey{}, root))
	r2.URL.Path, r2.URL.RawPath = "/"+rest, ""
	if r2.Method == http.MethodPost && r2.URL.Path != "/admin/podcasts.opml" {
		r2.Body = http.MaxBytesReader(w, r2.Body, maxFormBytes)
	}
	s.mux.ServeHTTP(w, r2)
}

func root(r *http.Request) string {
	v, _ := r.Context().Value(rootKey{}).(string)
	return v
}

// absRoot is the public URL of the site's root, secret included.
func (s *Server) absRoot(r *http.Request) string {
	if s.opts.BaseURL != "" {
		return s.opts.BaseURL + root(r)
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host + root(r)
}

// page is what every template gets.
type page struct {
	Root    string
	Title   string
	Lang    string
	Nav     string
	Refresh int // seconds; 0 = no automatic reload
	Problem string
	Version string
	Data    any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, name string, p page) {
	p.Root, p.Problem, p.Version = root(r), s.opts.Problem, s.opts.Version
	if p.Lang == "" {
		p.Lang = "ja"
	}
	var buf bytes.Buffer
	if err := s.pages[name].Execute(&buf, p); err != nil {
		slog.Error("web: render", "page", name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		s.message(w, r, http.StatusNotFound, "見つかりません", "このページはありません。")
		return
	}
	slog.Error("web: request failed", "error", err) // the path holds the secret, so it isn't logged
	s.message(w, r, http.StatusInternalServerError, "エラー", "処理に失敗しました。サーバーのログを見てください。")
}

func (s *Server) message(w http.ResponseWriter, r *http.Request, status int, title, text string) {
	s.render(w, r, status, "error", page{Title: title, Data: text})
}

func (s *Server) redirect(w http.ResponseWriter, r *http.Request, path string) {
	http.Redirect(w, r, root(r)+path, http.StatusSeeOther)
}

func id(r *http.Request) (int64, error) {
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, store.ErrNotFound
	}
	return n, nil
}

func (s *Server) style(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	_, _ = w.Write(styleCSS)
}

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	done, err := s.st.ListCompleted(r.Context(), homeItems)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "home", page{Title: "要約", Nav: "home", Data: map[string]any{
		"Done": done, "FeedURL": s.absRoot(r) + "feed.xml",
	}})
}

func (s *Server) admin(w http.ResponseWriter, r *http.Request) {
	pending, err := s.st.ListPending(r.Context(), pendingItems)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	yen, err := s.st.MonthYen(r.Context(), s.now())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p := page{Title: "処理の状況", Nav: "admin", Data: map[string]any{
		"Pending": pending, "MonthYen": yen, "Budget": s.opts.MonthlyBudgetYen,
	}}
	if len(pending) > 0 && pending[0].Status == store.StatusRunning {
		p.Refresh = 30
	}
	s.render(w, r, http.StatusOK, "admin", p)
}

func (s *Server) feed(w http.ResponseWriter, r *http.Request) {
	eps, err := s.st.ListCompleted(r.Context(), feedItems)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	base := s.absRoot(r)
	items := make([]feed.SummaryItem, 0, len(eps))
	for _, e := range eps {
		link := base + "episodes/" + strconv.FormatInt(e.ID, 10)
		items = append(items, feed.SummaryItem{
			Title: e.PodcastTitle + ": " + e.Title,
			Link:  link,
			GUID:  itemGUID(e),
			Date:  e.CompletedAt,
			HTML:  feedHTML(e, link),
		})
	}
	b, err := feed.RenderRSS(base, items)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	sum := sha256.Sum256(b)
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:12])+`"`)
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

// itemGUID identifies an episode by where it came from. Row ids would start
// over in a rebuilt DB and make a reader mistake new items for old ones.
func itemGUID(e store.Episode) string {
	sum := sha256.Sum256([]byte(e.FeedURL + "\n" + e.GUID))
	return "kaitsumami:" + hex.EncodeToString(sum[:16])
}

func feedHTML(e store.Episode, link string) string {
	var sb strings.Builder
	sb.WriteString(summarize.HTML(e.Summary))
	esc := template.HTMLEscapeString
	fmt.Fprintf(&sb, `<p>%s</p><p><a href="%s">全文の文字起こし</a>`, esc(facts(e)), esc(link))
	if e.Link != "" {
		fmt.Fprintf(&sb, ` / <a href="%s">元の番組ページ</a>`, esc(e.Link))
	}
	sb.WriteString("</p>")
	return sb.String()
}

func facts(e store.Episode) string {
	var fs []string
	if !e.PublishedAt.IsZero() {
		fs = append(fs, e.PublishedAt.In(jst.Zone).Format("2006-01-02")+" 配信")
	}
	if e.DurationSec > 0 {
		fs = append(fs, length(e.DurationSec))
	}
	return strings.Join(fs, "・")
}

// transcriptPart is one audio chunk, broken into readable paragraphs.
type transcriptPart struct {
	Start      string
	Paragraphs []string
}

func (s *Server) loadTranscript(ctx context.Context, episodeID int64) ([]transcriptPart, error) {
	parts, err := s.st.Parts(ctx, episodeID)
	if err != nil {
		return nil, err
	}
	out := make([]transcriptPart, 0, len(parts))
	for _, p := range parts {
		out = append(out, transcriptPart{Start: clock(int(p.StartSec)), Paragraphs: Paragraphs(p.Text)})
	}
	return out, nil
}

func (s *Server) episode(w http.ResponseWriter, r *http.Request) {
	e, parts, ok := s.episodeAndTranscript(w, r)
	if !ok {
		return
	}
	p := page{Title: e.Title, Data: map[string]any{
		"Episode": e, "Facts": facts(e), "Summary": template.HTML(summarize.HTML(e.Summary)), //nolint:gosec // escaped by summarize.HTML
		"Notes": strings.Split(e.Notes, "\n"), "Parts": parts,
		// A foreign transcript gets its own page: browsers pick the language
		// to translate from per page, and this one is mostly Japanese.
		"Inline": e.Language == "ja" || e.Language == "",
	}}
	if e.Status == store.StatusRunning || e.Status == store.StatusQueued {
		p.Refresh = 30
	}
	s.render(w, r, http.StatusOK, "episode", p)
}

func (s *Server) transcript(w http.ResponseWriter, r *http.Request) {
	e, parts, ok := s.episodeAndTranscript(w, r)
	if !ok {
		return
	}
	if len(parts) == 0 {
		s.fail(w, r, store.ErrNotFound)
		return
	}
	s.render(w, r, http.StatusOK, "transcript", page{Title: e.Title, Lang: e.Language, Data: map[string]any{"Episode": e, "Parts": parts}})
}

func (s *Server) episodeAndTranscript(w http.ResponseWriter, r *http.Request) (store.Episode, []transcriptPart, bool) {
	n, err := id(r)
	if err != nil {
		s.fail(w, r, err)
		return store.Episode{}, nil, false
	}
	e, err := s.st.GetEpisode(r.Context(), n)
	if err != nil {
		s.fail(w, r, err)
		return store.Episode{}, nil, false
	}
	parts, err := s.loadTranscript(r.Context(), n)
	if err != nil {
		s.fail(w, r, err)
		return store.Episode{}, nil, false
	}
	return e, parts, true
}

func (s *Server) process(w http.ResponseWriter, r *http.Request) {
	n, err := id(r)
	if err == nil {
		err = s.st.Enqueue(r.Context(), n)
	}
	// ErrNotFound also covers an episode that is already running; the
	// episode page shows either case properly.
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, r, err)
		return
	}
	s.sub.Wake()
	s.redirect(w, r, "episodes/"+url.PathEscape(r.PathValue("id")))
}

func (s *Server) podcasts(w http.ResponseWriter, r *http.Request) {
	ps, err := s.st.ListPodcasts(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "podcasts", page{Title: "番組", Nav: "podcasts", Data: map[string]any{"Podcasts": ps}})
}

// add lists search results. A pasted URL goes to the preview instead.
func (s *Server) add(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	data := map[string]any{"Query": q}
	p := page{Title: "番組を追加", Nav: "add", Data: data}
	if q == "" {
		s.render(w, r, http.StatusOK, "add", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), fetchTimeout)
	defer cancel()

	if u, err := url.Parse(q); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		if h := u.Hostname(); h == "spotify.com" || strings.HasSuffix(h, ".spotify.com") {
			data["Error"] = "Spotify のリンクにはフィードの情報がありません。番組名で検索してください。"
			s.render(w, r, http.StatusOK, "add", p)
			return
		}
		show, ok, err := s.dir.Lookup(ctx, q)
		if err == nil && ok && show.FeedURL == "" {
			err = errors.New("この番組は公開フィードがないので登録できません")
		}
		if err != nil {
			data["Error"] = err.Error()
			s.render(w, r, http.StatusOK, "add", p)
			return
		}
		if ok {
			q = show.FeedURL
		}
		s.redirect(w, r, "admin/podcasts/preview?"+url.Values{"url": {q}}.Encode())
		return
	}

	shows, err := s.dir.Search(ctx, q)
	if err != nil {
		data["Error"] = err.Error()
	}
	data["Shows"], data["Searched"] = shows, err == nil
	s.render(w, r, http.StatusOK, "add", p)
}

func (s *Server) preview(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), fetchTimeout)
	defer cancel()
	raw := r.URL.Query().Get("url")
	feedURL, p, err := s.sub.FetchPodcast(ctx, raw)
	if err != nil {
		s.render(w, r, http.StatusOK, "add", page{Title: "番組を追加", Nav: "add", Data: map[string]any{"Query": raw, "Error": err.Error()}})
		return
	}
	subscribed, err := s.st.SubscribedID(r.Context(), feedURL)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	latest := p.Episodes[:min(len(p.Episodes), s.opts.LatestEpisodes)]
	yen, unknown := 0.0, false
	for _, e := range latest {
		yen += float64((e.DurationSec+59)/60) * s.opts.YenPerMinute
		unknown = unknown || e.DurationSec == 0
	}
	s.render(w, r, http.StatusOK, "preview", page{Title: p.Title, Nav: "add", Data: map[string]any{
		"FeedURL": feedURL, "Podcast": p, "Description": strings.Split(p.Description, "\n"),
		"Episodes": p.Episodes[:min(len(p.Episodes), previewItems)], "Subscribed": subscribed,
		"Latest": len(latest), "Yen": yen, "YenKnown": !unknown && s.opts.PricesKnown,
	}})
}

func (s *Server) subscribe(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), fetchTimeout)
	defer cancel()
	raw := strings.TrimSpace(r.FormValue("url"))
	n, err := s.sub.Subscribe(ctx, raw)
	if err != nil {
		s.render(w, r, http.StatusBadRequest, "add", page{Title: "番組を追加", Nav: "add", Data: map[string]any{"Query": raw, "Error": err.Error()}})
		return
	}
	s.onChanged()
	s.redirect(w, r, "admin/podcasts/"+strconv.FormatInt(n, 10))
}

func (s *Server) podcast(w http.ResponseWriter, r *http.Request) {
	n, err := id(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p, err := s.st.GetPodcast(r.Context(), n)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	eps, err := s.st.ListEpisodes(r.Context(), n)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	yen := 0.0
	for _, e := range eps {
		yen += e.Yen
	}
	s.render(w, r, http.StatusOK, "podcast", page{Title: p.Title, Nav: "podcasts", Data: map[string]any{
		"Podcast": p, "Episodes": eps, "Yen": yen, "Description": strings.Split(p.Description, "\n"),
	}})
}

func (s *Server) unsubscribe(w http.ResponseWriter, r *http.Request) {
	n, err := id(r)
	if err == nil {
		err = s.st.Unsubscribe(r.Context(), n)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.onChanged()
	s.redirect(w, r, "admin/podcasts")
}

func (s *Server) language(w http.ResponseWriter, r *http.Request) {
	lang := strings.ToLower(strings.TrimSpace(r.FormValue("language")))
	if lang != "" && !feed.ValidLanguage(lang) {
		s.message(w, r, http.StatusBadRequest, "言語コードが正しくありません", "ja や en のような2文字のコードを入れてください。")
		return
	}
	n, err := id(r)
	if err == nil {
		err = s.st.SetLanguageOverride(r.Context(), n, lang)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.redirect(w, r, "admin/podcasts/"+strconv.FormatInt(n, 10))
}

func (s *Server) exportOPML(w http.ResponseWriter, r *http.Request) {
	b, err := maintenance.ExportOPML(r.Context(), s.st)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="kaitsumami.opml"`)
	_, _ = w.Write(b)
}

func (s *Server) importOPML(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxOPMLBytes)
	f, _, err := r.FormFile("file")
	if err != nil {
		s.message(w, r, http.StatusBadRequest, "OPML を読めません", "ファイルを選んでください（5MBまで）。")
		return
	}
	defer func() { _ = f.Close() }()
	subs, err := feed.ParseOPML(f)
	if err != nil {
		s.message(w, r, http.StatusBadRequest, "OPML を読めません", err.Error())
		return
	}
	if len(subs) > maxOPMLFeeds {
		s.message(w, r, http.StatusBadRequest, "番組が多すぎます", fmt.Sprintf("一度に取り込めるのは%d番組までです。", maxOPMLFeeds))
		return
	}
	if _, err := ImportSubscriptions(r.Context(), s.st, subs, s.now()); err != nil {
		s.fail(w, r, err)
		return
	}
	s.onChanged()
	s.sub.Rescan()
	s.redirect(w, r, "admin/podcasts")
}

// ImportSubscriptions adds the http(s) feeds in subs without fetching them;
// the next scan validates each and records an error on the ones that aren't
// podcasts.
func ImportSubscriptions(ctx context.Context, st *store.Store, subs []feed.Subscription, now time.Time) (int, error) {
	n := 0
	for _, sub := range subs {
		u, err := url.Parse(sub.FeedURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			continue
		}
		title := sub.Title
		if title == "" {
			title = u.Host
		}
		if _, err := st.Subscribe(ctx, sub.FeedURL, store.PodcastMeta{Title: title}, now); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func (s *Server) costs(w http.ResponseWriter, r *http.Request) {
	months, err := s.st.Usage(r.Context(), usageMonths)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	shows, err := s.st.UsageByPodcast(r.Context(), s.now())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "costs", page{Title: "費用の推定", Nav: "costs", Data: map[string]any{
		"Months": months, "Shows": shows, "Budget": s.opts.MonthlyBudgetYen, "PricesKnown": s.opts.PricesKnown,
	}})
}
