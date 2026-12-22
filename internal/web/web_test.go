package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"

	"github.com/tokuhirom/kaitsumami/internal/directory"
	"github.com/tokuhirom/kaitsumami/internal/feed"
	"github.com/tokuhirom/kaitsumami/internal/store"
)

// Made-up credentials for the test server.
const testUser, testPassword = "tester", "not-a-real-password"

const testVersion = "2026.9999.0"

type fakeSub struct {
	st    *store.Store
	wakes int
}

func (f *fakeSub) FetchPodcast(_ context.Context, raw string) (string, *feed.Podcast, error) {
	if !strings.HasPrefix(raw, "https://example.com/") {
		return "", nil, errors.New("取得できません")
	}
	return raw, &feed.Podcast{Title: "<b>Show</b>", Language: "en", Episodes: []feed.Episode{{GUID: "g", Title: "E1", DurationSec: 3600}}}, nil
}

func (f *fakeSub) Subscribe(ctx context.Context, raw string) (int64, error) {
	return f.st.Subscribe(ctx, raw, store.PodcastMeta{Title: "Show"}, time.Now())
}
func (f *fakeSub) Wake()   { f.wakes++ }
func (f *fakeSub) Rescan() { f.wakes++ }

type fakeDir struct{}

func (fakeDir) Search(_ context.Context, term string) ([]directory.Show, error) {
	return []directory.Show{{Name: term + " FM", FeedURL: "https://example.com/feed?a=1&b=2"}, {Name: "Closed"}}, nil
}

func (fakeDir) Lookup(_ context.Context, u string) (directory.Show, bool, error) {
	if strings.HasPrefix(u, "https://podcasts.apple.com/") {
		return directory.Show{FeedURL: "https://example.com/apple.xml"}, true, nil
	}
	return directory.Show{}, false, nil
}

type env struct {
	t       *testing.T
	st      *store.Store
	sub     *fakeSub
	srv     *Server
	feed    string // path of the first show's feed
	changed int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e := &env{t: t, st: st, sub: &fakeSub{st: st}}
	e.srv, err = New(st, e.sub, fakeDir{}, func() { e.changed++ }, Options{BaseURL: "https://kt.example.com", LatestEpisodes: 3, YenPerMinute: 0.5, PricesKnown: true, MonthlyBudgetYen: 1500, AdminUser: testUser, AdminPassword: testPassword, Version: testVersion})
	if err != nil {
		t.Fatal(err)
	}
	key, err := st.FeedKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.feed = FeedPath(key, 1)
	return e
}

func (e *env) do(method, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(method, path, body)
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	r.SetBasicAuth(testUser, testPassword)
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, r)
	return w
}

func (e *env) get(path string) *httptest.ResponseRecorder {
	return e.do(http.MethodGet, path, "", nil)
}

func (e *env) post(path string, v url.Values) *httptest.ResponseRecorder {
	return e.do(http.MethodPost, path, "application/x-www-form-urlencoded", strings.NewReader(v.Encode()))
}

// addEpisode stores a finished episode with hostile strings everywhere.
func (e *env) addEpisode(lang string) store.Episode {
	e.t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	id, err := e.st.Subscribe(ctx, "https://example.com/"+lang, store.PodcastMeta{Title: "<i>Show</i>"}, now)
	if err != nil {
		e.t.Fatal(err)
	}
	m := store.PodcastMeta{Title: "<i>Show</i>", Language: lang, Description: "<script>d</script>"}
	if _, err := e.st.SaveScan(ctx, id, m, "", "", []store.EpisodeInput{{
		GUID: "g", Title: "<script>t</script>", Link: "https://example.com/1", AudioURL: "https://example.com/1.mp3", Notes: "<script>n</script>", PublishedAt: now, DurationSec: 3600,
	}}, 1, now, now); err != nil {
		e.t.Fatal(err)
	}
	ep, err := e.st.ClaimNext(ctx, now)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := errors.Join(
		e.st.SavePart(ctx, ep.ID, store.Part{Text: "<script>transcript</script>"}),
		e.st.RecordCall(ctx, store.APICall{EpisodeID: ep.ID, Kind: "transcribe", OK: true, AudioSec: 3600, Yen: 30, CreatedAt: time.Now()}),
		e.st.Complete(ctx, ep.ID, "概要\n■ <script>s</script>\n・要点", now),
	); err != nil {
		e.t.Fatal(err)
	}
	ep, err = e.st.GetEpisode(ctx, ep.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return ep
}

// Only a feed is reachable by its URL alone, and only by the right one.
func TestFeedURL(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	w := e.raw(http.MethodGet, e.feed, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<rss") {
		t.Fatalf("feed = %d", w.Code)
	}
	if w.Header().Get("X-Robots-Tag") != "noindex, nofollow" || w.Header().Get("Referrer-Policy") != "same-origin" {
		t.Errorf("headers = %v", w.Header())
	}
	token := strings.Split(e.feed, "/")[3]
	for _, p := range []string{
		"/feed.xml", "//feed.xml", "/" + token + "/feed.xml", "/podcasts/1/feed.xml", "/podcasts/1//feed.xml", "/podcasts/1/" + token[:20] + "/feed.xml",
		"/podcasts/2/" + token + "/feed.xml", "/podcasts/01/" + token + "/feed.xml", "/podcasts/x/" + token + "/feed.xml",
		"/podcasts/1/" + token, "/podcasts/1/" + token + "/", e.feed + "/", "/x" + e.feed, "/robots.txt",
	} {
		w := e.raw(http.MethodGet, p, nil)
		if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "Show") || strings.Contains(w.Body.String(), token) {
			t.Errorf("GET %q = %d", p, w.Code)
		}
	}
	if w := e.raw(http.MethodPost, e.feed, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("POST to the feed = %d", w.Code)
	}
	if _, err := e.st.RotateFeedKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := e.raw(http.MethodGet, e.feed, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("old URL after a rotation = %d", w.Code)
	}
}

func TestHealthz(t *testing.T) {
	if w := newEnv(t).raw(http.MethodGet, "/healthz", nil); w.Code != http.StatusOK {
		t.Errorf("healthz = %d", w.Code)
	}
}

func (e *env) raw(method, path string, tweak func(*http.Request)) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader("url=https%3A%2F%2Fexample.com%2Fevil"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if tweak != nil {
		tweak(r)
	}
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, r)
	return w
}

// guarded is every route that needs the password.
var guarded = [][2]string{
	{"GET", "/"}, {"GET", "/style.css"}, {"GET", "/episodes/1"}, {"GET", "/episodes/1/transcript"}, {"POST", "/episodes/1/process"},
	{"GET", "/podcasts"}, {"POST", "/podcasts"}, {"GET", "/podcasts/add?q=x"}, {"GET", "/podcasts/preview?url=https://example.com/f"},
	{"GET", "/podcasts.opml"}, {"POST", "/podcasts.opml"}, {"GET", "/podcasts/1"}, {"POST", "/podcasts/1/unsubscribe"},
	{"POST", "/podcasts/1/language"}, {"GET", "/status"}, {"GET", "/costs"}, {"GET", "/anything-added-later"},
}

func (e *env) assertUntouched() {
	e.t.Helper()
	ps, err := e.st.ListPodcasts(context.Background())
	if err != nil || len(ps) != 1 || ps[0].LanguageOverride != "" || e.changed != 0 || e.sub.wakes != 0 {
		e.t.Errorf("something changed: %+v, %v, changed %d, wakes %d", ps, err, e.changed, e.sub.wakes)
	}
	if ep, err := e.st.GetEpisode(context.Background(), 1); err != nil || ep.Status != store.StatusDone {
		e.t.Errorf("episode = %+v, %v", ep, err)
	}
}

func TestPages_NeedCredentials(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	creds := map[string]func(*http.Request){
		"none":           nil,
		"wrong password": func(r *http.Request) { r.SetBasicAuth(testUser, "x") },
		"wrong user":     func(r *http.Request) { r.SetBasicAuth("x", testPassword) },
		"empty":          func(r *http.Request) { r.SetBasicAuth("", "") },
		"garbage":        func(r *http.Request) { r.Header.Set("Authorization", "Basic !!!") },
	}
	for name, tweak := range creds {
		for _, rt := range guarded {
			w := e.raw(rt[0], rt[1], tweak)
			if w.Code != http.StatusUnauthorized || !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Basic ") {
				t.Errorf("%s: %s %s = %d", name, rt[0], rt[1], w.Code)
			}
		}
	}
	e.assertUntouched()
}

func TestPages_ClosedWithoutAPassword(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	closed, err := New(e.st, e.sub, fakeDir{}, func() { e.changed++ }, Options{AdminUser: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	e.srv = closed
	for name, tweak := range map[string]func(*http.Request){
		"none": nil, "empty password": func(r *http.Request) { r.SetBasicAuth("admin", "") },
	} {
		for _, rt := range guarded {
			if w := e.raw(rt[0], rt[1], tweak); w.Code != http.StatusForbidden {
				t.Errorf("%s: %s %s = %d, want 403", name, rt[0], rt[1], w.Code)
			}
		}
	}
	if w := e.raw(http.MethodGet, e.feed, nil); w.Code != http.StatusOK {
		t.Errorf("feed = %d", w.Code)
	}
	e.assertUntouched()
}

func TestPages_RejectCrossSiteForms(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	for name, headers := range map[string][2]string{
		"cross-site":             {"Sec-Fetch-Site", "cross-site"},
		"same-site":              {"Sec-Fetch-Site", "same-site"},
		"old browser":            {"Origin", "https://evil.example.com"},
		"old browser, no origin": {"Origin", "null"},
	} {
		for _, rt := range guarded {
			if rt[0] != http.MethodPost {
				continue
			}
			w := e.raw(rt[0], rt[1], func(r *http.Request) {
				r.SetBasicAuth(testUser, testPassword)
				r.Header.Set(headers[0], headers[1])
			})
			if w.Code != http.StatusForbidden {
				t.Errorf("%s: POST %s = %d", name, rt[1], w.Code)
			}
		}
	}
	e.assertUntouched()
	// Our own forms: a modern browser, and one behind a proxy that rewrites
	// Host (httptest's is example.com, KT_BASE_URL is kt.example.com).
	for _, h := range [][2]string{{"Sec-Fetch-Site", "same-origin"}, {"Origin", "https://kt.example.com"}} {
		w := e.raw(http.MethodPost, "/podcasts", func(r *http.Request) {
			r.SetBasicAuth(testUser, testPassword)
			r.Header.Set(h[0], h[1])
		})
		if w.Code != http.StatusSeeOther {
			t.Errorf("own form with %s: %s = %d", h[0], h[1], w.Code)
		}
	}
}

func TestPages_EscapeEverything(t *testing.T) {
	e := newEnv(t)
	ep := e.addEpisode("ja")
	for _, p := range []string{"/", "/episodes/1", "/episodes/1/transcript", "/status", "/podcasts", "/podcasts/1", "/costs", "/podcasts/add?q=%3Cscript%3Ex", "/podcasts/preview?url=https://example.com/f"} {
		w := e.get(p)
		if w.Code != http.StatusOK {
			t.Errorf("GET %q = %d: %s", p, w.Code, w.Body)
		}
		if b := w.Body.String(); strings.Contains(b, "<script") || strings.Contains(b, "<i>Show") || strings.Contains(b, "<b>Show") {
			t.Errorf("GET %q: unescaped markup", p)
		}
	}
	if b := e.get("/episodes/1").Body.String(); !strings.Contains(b, "transcript&lt;/script&gt;") || !strings.Contains(b, "約30円") || !strings.Contains(b, ep.Link) {
		t.Error("the episode page lacks the transcript, the cost or the link")
	}
	for _, p := range []string{"/episodes/99", "/episodes/x", "/podcasts/99", "/podcasts/1/nope", "/nope"} {
		if w := e.get(p); w.Code != http.StatusNotFound {
			t.Errorf("GET %q = %d", p, w.Code)
		}
	}
}

func TestTranscriptLoopsAreCut(t *testing.T) {
	e := newEnv(t)
	ep := e.addEpisode("ja")
	if err := e.st.SavePart(context.Background(), ep.ID, store.Part{Index: 1, StartSec: 60, Text: "はい。" + strings.Repeat("うん", 10) + "それで"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/episodes/1", "/episodes/1/transcript"} {
		if b := e.get(p).Body.String(); !strings.Contains(b, "はい。うんうん…それで") {
			t.Errorf("GET %q shows the loop", p)
		}
	}
}

func TestForeignTranscriptHasItsOwnPage(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("en")
	b := e.get("/episodes/1").Body.String()
	if strings.Contains(b, "transcript&lt;") || !strings.Contains(b, `episodes/1/transcript"`) || !strings.Contains(b, `<html lang="ja">`) {
		t.Error("the episode page should link to the English transcript instead of holding it")
	}
	b = e.get("/episodes/1/transcript").Body.String()
	if !strings.Contains(b, `<html lang="en">`) || !strings.Contains(b, "transcript&lt;") {
		t.Error("the transcript page isn't marked as English")
	}
}

func TestFeed(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	w := e.get(e.feed)
	f, err := gofeed.NewParser().ParseString(w.Body.String())
	if err != nil || len(f.Items) != 1 {
		t.Fatalf("feed: %v", err)
	}
	it := f.Items[0]
	if it.Link != "https://kt.example.com/episodes/1" || it.Title != "<script>t</script>" || f.Title != "<i>Show</i>" {
		t.Errorf("item = %+v", it)
	}
	if strings.Contains(it.Description, "<script") || !strings.Contains(it.Description, "<li>要点</li>") {
		t.Errorf("description = %q", it.Description)
	}
	if strings.Contains(w.Body.String(), strings.Split(e.feed, "/")[3]) {
		t.Error("the feed holds its own token")
	}
	r := httptest.NewRequest(http.MethodGet, e.feed, nil)
	r.Header.Set("If-None-Match", w.Header().Get("ETag"))
	w2 := httptest.NewRecorder()
	e.srv.ServeHTTP(w2, r)
	if w2.Code != http.StatusNotModified {
		t.Errorf("conditional GET = %d", w2.Code)
	}
}

func TestFeedPerShow(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	e.addEpisode("en")
	ctx := context.Background()
	if _, err := e.st.Write.ExecContext(ctx, `UPDATE podcasts SET title = 'Show ' || id, site_url = CASE id WHEN 1 THEN 'https://example.com/show' ELSE '' END`); err != nil {
		t.Fatal(err)
	}
	key, err := e.st.FeedKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[int64]string{1: FeedPath(key, 1), 2: FeedPath(key, 2)}
	for id, link := range map[int64]string{1: "https://example.com/show", 2: "https://kt.example.com/podcasts/2"} {
		w := e.raw(http.MethodGet, paths[id], nil)
		f, err := gofeed.NewParser().ParseString(w.Body.String())
		if w.Code != http.StatusOK || err != nil || len(f.Items) != 1 {
			t.Fatalf("show %d: %d, %v", id, w.Code, err)
		}
		if f.Title != fmt.Sprintf("Show %d", id) || f.Link != link || f.Items[0].Link != fmt.Sprintf("https://kt.example.com/episodes/%d", id) {
			t.Errorf("show %d: %q %q %+v", id, f.Title, f.Link, f.Items[0])
		}
		// Knowing one feed must not give away the others.
		for _, other := range []string{key, strings.Split(paths[3-id], "/")[3]} {
			if strings.Contains(w.Body.String()+paths[id], other) {
				t.Errorf("show %d gives away another feed", id)
			}
		}
		if b := e.get(fmt.Sprintf("/podcasts/%d", id)).Body.String(); !strings.Contains(b, `value="https://kt.example.com`+paths[id]+`"`) {
			t.Errorf("show %d: its page lacks the feed's URL", id)
		}
		if b := e.get("/podcasts").Body.String(); !strings.Contains(b, `href="`+paths[id]+`"`) {
			t.Errorf("show %d: the list lacks the feed's URL", id)
		}
	}
	if err := e.st.Unsubscribe(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if w := e.raw(http.MethodGet, paths[1], nil); w.Code != http.StatusOK {
		t.Errorf("after unsubscribing = %d", w.Code)
	}
}

// The combined feed of v2026.1221 is gone, and the secret in its URL (which
// may be in access logs) must not lead to the new ones.
func TestFeedURL_IgnoresTheOldSecret(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	const old = "made-up-old-secret"
	if _, err := e.st.Write.ExecContext(context.Background(), `INSERT INTO settings(key, value) VALUES ('url_secret', ?)`, old); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/" + old + "/feed.xml", FeedPath(old, 1)} {
		if w := e.raw(http.MethodGet, p, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("GET %q = %d", p, w.Code)
		}
	}
	if w := e.raw(http.MethodGet, e.feed, nil); w.Code != http.StatusOK {
		t.Errorf("feed = %d", w.Code)
	}
}

func TestVersionAndUptime(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	e.srv.started = time.Date(2026, 12, 21, 23, 30, 0, 0, time.UTC)
	e.srv.now = func() time.Time { return e.srv.started.Add(26*time.Hour + 59*time.Minute) }
	if b := e.get("/status").Body.String(); !strings.Contains(b, "バージョン: "+testVersion) || !strings.Contains(b, "稼働時間: 1日2時間（2026-12-22 08:30 JST に起動）") {
		t.Errorf("status = %s", b)
	}
	for _, p := range []string{"/", "/episodes/1", "/podcasts", "/costs", "/nope"} {
		if b := e.get(p).Body.String(); !strings.Contains(b, "kaitsumami "+testVersion+"</footer>") {
			t.Errorf("GET %q: no version in the footer", p)
		}
	}
	// Not without the password.
	for _, p := range []string{"/", "/status", "/healthz", e.feed} {
		w := e.raw(http.MethodGet, p, nil)
		if strings.Contains(w.Body.String()+fmt.Sprint(w.Header()), testVersion) {
			t.Errorf("GET %q without a password shows the version", p)
		}
	}
}

func TestUptime(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "1分未満", 59 * time.Second: "1分未満", time.Minute: "1分", 59*time.Minute + 59*time.Second: "59分",
		time.Hour: "1時間0分", 24*time.Hour - time.Second: "23時間59分", 24 * time.Hour: "1日0時間", 100*24*time.Hour + 5*time.Hour: "100日5時間",
	} {
		if got := uptime(d); got != want {
			t.Errorf("uptime(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestAddingShows(t *testing.T) {
	e := newEnv(t)
	b := e.get("/podcasts/add?q=tech").Body.String()
	if !strings.Contains(b, "tech FM") || !strings.Contains(b, "preview?url=https%3a%2f%2fexample.com%2ffeed%3fa%3d1%26b%3d2") {
		t.Errorf("search results: %s", b)
	}
	for q, want := range map[string]string{
		"https://example.com/site":                         "/podcasts/preview?url=https%3A%2F%2Fexample.com%2Fsite",
		"https://podcasts.apple.com/jp/podcast/x/id123456": "/podcasts/preview?url=https%3A%2F%2Fexample.com%2Fapple.xml",
	} {
		if got := e.get("/podcasts/add?q=" + url.QueryEscape(q)).Header().Get("Location"); got != want {
			t.Errorf("q=%s redirects to %q", q, got)
		}
	}
	if b := e.get("/podcasts/add?q=" + url.QueryEscape("https://open.spotify.com/show/x")).Body.String(); !strings.Contains(b, "番組名で検索") {
		t.Error("no hint for a Spotify link")
	}
	if b := e.get("/podcasts/preview?url=https://example.com/f").Body.String(); !strings.Contains(b, "約30円") {
		t.Error("the preview doesn't estimate the cost")
	}

	w := e.post("/podcasts", url.Values{"url": {"https://example.com/f"}})
	if w.Header().Get("Location") != "/podcasts/1" || e.changed != 1 {
		t.Errorf("subscribe: %d %v, changed %d", w.Code, w.Header(), e.changed)
	}
	if w := e.post("/podcasts/1/language", url.Values{"language": {"EN"}}); w.Code != http.StatusSeeOther {
		t.Errorf("language = %d", w.Code)
	}
	if p, _ := e.st.GetPodcast(context.Background(), 1); p.SpokenLanguage() != "en" {
		t.Errorf("language = %q", p.SpokenLanguage())
	}
	if w := e.post("/podcasts/1/language", url.Values{"language": {"x;"}}); w.Code != http.StatusBadRequest {
		t.Errorf("bad language = %d", w.Code)
	}
	e.post("/podcasts/1/unsubscribe", nil)
	if ps, _ := e.st.ListPodcasts(context.Background()); len(ps) != 0 || e.changed != 2 {
		t.Errorf("after unsubscribing: %v, changed %d", ps, e.changed)
	}
}

func TestOPML(t *testing.T) {
	e := newEnv(t)
	var body strings.Builder
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "a.opml")
	_, _ = fw.Write([]byte(`<opml version="2.0"><body><outline text="A" xmlUrl="https://example.com/a"/><outline text="B" xmlUrl="file:///etc/passwd"/></body></opml>`))
	_ = mw.Close()
	if w := e.do(http.MethodPost, "/podcasts.opml", mw.FormDataContentType(), strings.NewReader(body.String())); w.Code != http.StatusSeeOther {
		t.Fatalf("import = %d: %s", w.Code, w.Body)
	}
	if e.changed != 1 || e.sub.wakes != 1 {
		t.Errorf("changed %d, wakes %d", e.changed, e.sub.wakes)
	}
	b := e.get("/podcasts.opml").Body.String()
	if !strings.Contains(b, "https://example.com/a") || strings.Contains(b, "passwd") {
		t.Errorf("export = %s", b)
	}
}

func TestParagraphs(t *testing.T) {
	for _, text := range []string{strings.Repeat("これは文です。", 200), strings.Repeat("句読点のない話 ", 200), strings.Repeat("あ", 2000), strings.Repeat("Version 1.5 works. ", 200)} {
		ps := Paragraphs(text)
		if len(ps) < 4 {
			t.Errorf("%d paragraphs for %.20q", len(ps), text)
		}
		for _, p := range ps {
			if n := len([]rune(p)); n > maxParagraphRunes {
				t.Errorf("paragraph of %d characters", n)
			}
			if strings.HasSuffix(p, "1.") {
				t.Errorf("split inside a number: %q", p)
			}
		}
		strip := strings.NewReplacer(" ", "").Replace
		if strip(strings.Join(ps, "")) != strip(text) {
			t.Error("text changed")
		}
	}
}
