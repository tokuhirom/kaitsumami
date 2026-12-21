package web

import (
	"context"
	"errors"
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
	root    string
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
	e.srv, err = New(st, e.sub, fakeDir{}, func() { e.changed++ }, Options{BaseURL: "https://kt.example.com", LatestEpisodes: 3, YenPerMinute: 0.5, PricesKnown: true, MonthlyBudgetYen: 1500})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := st.Secret(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.root = "/" + secret + "/"
	return e
}

func (e *env) do(method, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(method, path, body)
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, r)
	return w
}

func (e *env) get(path string) *httptest.ResponseRecorder {
	return e.do(http.MethodGet, e.root+path, "", nil)
}

func (e *env) post(path string, v url.Values) *httptest.ResponseRecorder {
	return e.do(http.MethodPost, e.root+path, "application/x-www-form-urlencoded", strings.NewReader(v.Encode()))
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

func TestSecret(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	for _, p := range []string{"/", "/feed.xml", "/wrong/feed.xml", "/robots.txt", strings.TrimSuffix(e.root, "/")[:20] + "/", "//"} {
		w := e.do(http.MethodGet, p, "", nil)
		if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "Show") {
			t.Errorf("GET %q = %d", p, w.Code)
		}
		if w.Header().Get("X-Robots-Tag") != "noindex, nofollow" || w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("GET %q: headers = %v", p, w.Header())
		}
	}
	if w := e.do(http.MethodPost, "/podcasts", "application/x-www-form-urlencoded", strings.NewReader("url=x")); w.Code != http.StatusNotFound {
		t.Errorf("POST without the secret = %d", w.Code)
	}
	if w := e.get(""); w.Code != http.StatusOK || w.Header().Get("X-Robots-Tag") == "" {
		t.Errorf("home = %d", w.Code)
	}
	if _, err := e.st.RotateSecret(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := e.get("feed.xml"); w.Code != http.StatusNotFound {
		t.Errorf("old URL after a rotation = %d", w.Code)
	}
}

func TestPages_EscapeEverything(t *testing.T) {
	e := newEnv(t)
	ep := e.addEpisode("ja")
	for _, p := range []string{"", "episodes/1", "episodes/1/transcript", "podcasts", "podcasts/1", "costs", "podcasts/add?q=%3Cscript%3Ex", "podcasts/preview?url=https://example.com/f"} {
		w := e.get(p)
		if w.Code != http.StatusOK {
			t.Errorf("GET %q = %d: %s", p, w.Code, w.Body)
		}
		if b := w.Body.String(); strings.Contains(b, "<script") || strings.Contains(b, "<i>Show") || strings.Contains(b, "<b>Show") {
			t.Errorf("GET %q: unescaped markup", p)
		}
	}
	if b := e.get("episodes/1").Body.String(); !strings.Contains(b, "transcript&lt;/script&gt;") || !strings.Contains(b, "約30円") || !strings.Contains(b, ep.Link) {
		t.Error("the episode page lacks the transcript, the cost or the link")
	}
	for _, p := range []string{"episodes/99", "episodes/x", "podcasts/99", "nope"} {
		if w := e.get(p); w.Code != http.StatusNotFound {
			t.Errorf("GET %q = %d", p, w.Code)
		}
	}
}

func TestForeignTranscriptHasItsOwnPage(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("en")
	b := e.get("episodes/1").Body.String()
	if strings.Contains(b, "transcript&lt;") || !strings.Contains(b, `episodes/1/transcript"`) || !strings.Contains(b, `<html lang="ja">`) {
		t.Error("the episode page should link to the English transcript instead of holding it")
	}
	b = e.get("episodes/1/transcript").Body.String()
	if !strings.Contains(b, `<html lang="en">`) || !strings.Contains(b, "transcript&lt;") {
		t.Error("the transcript page isn't marked as English")
	}
}

func TestFeed(t *testing.T) {
	e := newEnv(t)
	e.addEpisode("ja")
	w := e.get("feed.xml")
	f, err := gofeed.NewParser().ParseString(w.Body.String())
	if err != nil || len(f.Items) != 1 {
		t.Fatalf("feed: %v", err)
	}
	it := f.Items[0]
	if it.Link != "https://kt.example.com"+e.root+"episodes/1" || it.Title != "<i>Show</i>: <script>t</script>" {
		t.Errorf("item = %+v", it)
	}
	if strings.Contains(it.Description, "<script") || !strings.Contains(it.Description, "<li>要点</li>") {
		t.Errorf("description = %q", it.Description)
	}
	if strings.Contains(it.GUID, strings.Trim(e.root, "/")) {
		t.Error("the GUID holds the secret")
	}
	r := httptest.NewRequest(http.MethodGet, e.root+"feed.xml", nil)
	r.Header.Set("If-None-Match", w.Header().Get("ETag"))
	w2 := httptest.NewRecorder()
	e.srv.ServeHTTP(w2, r)
	if w2.Code != http.StatusNotModified {
		t.Errorf("conditional GET = %d", w2.Code)
	}
}

func TestAddingShows(t *testing.T) {
	e := newEnv(t)
	b := e.get("podcasts/add?q=tech").Body.String()
	if !strings.Contains(b, "tech FM") || !strings.Contains(b, "preview?url=https%3a%2f%2fexample.com%2ffeed%3fa%3d1%26b%3d2") {
		t.Errorf("search results: %s", b)
	}
	for q, want := range map[string]string{
		"https://example.com/site":                         e.root + "podcasts/preview?url=https%3A%2F%2Fexample.com%2Fsite",
		"https://podcasts.apple.com/jp/podcast/x/id123456": e.root + "podcasts/preview?url=https%3A%2F%2Fexample.com%2Fapple.xml",
	} {
		if got := e.get("podcasts/add?q=" + url.QueryEscape(q)).Header().Get("Location"); got != want {
			t.Errorf("q=%s redirects to %q", q, got)
		}
	}
	if b := e.get("podcasts/add?q=" + url.QueryEscape("https://open.spotify.com/show/x")).Body.String(); !strings.Contains(b, "番組名で検索") {
		t.Error("no hint for a Spotify link")
	}
	if b := e.get("podcasts/preview?url=https://example.com/f").Body.String(); !strings.Contains(b, "約30円") {
		t.Error("the preview doesn't estimate the cost")
	}

	w := e.post("podcasts", url.Values{"url": {"https://example.com/f"}})
	if w.Header().Get("Location") != e.root+"podcasts/1" || e.changed != 1 {
		t.Errorf("subscribe: %d %v, changed %d", w.Code, w.Header(), e.changed)
	}
	if w := e.post("podcasts/1/language", url.Values{"language": {"EN"}}); w.Code != http.StatusSeeOther {
		t.Errorf("language = %d", w.Code)
	}
	if p, _ := e.st.GetPodcast(context.Background(), 1); p.SpokenLanguage() != "en" {
		t.Errorf("language = %q", p.SpokenLanguage())
	}
	if w := e.post("podcasts/1/language", url.Values{"language": {"x;"}}); w.Code != http.StatusBadRequest {
		t.Errorf("bad language = %d", w.Code)
	}
	e.post("podcasts/1/unsubscribe", nil)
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
	if w := e.do(http.MethodPost, e.root+"podcasts.opml", mw.FormDataContentType(), strings.NewReader(body.String())); w.Code != http.StatusSeeOther {
		t.Fatalf("import = %d: %s", w.Code, w.Body)
	}
	if e.changed != 1 || e.sub.wakes != 1 {
		t.Errorf("changed %d, wakes %d", e.changed, e.sub.wakes)
	}
	b := e.get("podcasts.opml").Body.String()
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
