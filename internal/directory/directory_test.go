package directory

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

const sample = `{"resultCount":3,"results":[
 {"wrapperType":"track","kind":"podcast","collectionId":1,"collectionName":"例のテック番組","artistName":"Example",
  "feedUrl":"https://example.com/feed.xml","artworkUrl100":"https://example.com/100.jpg","trackCount":42,
  "primaryGenreName":"テクノロジー","releaseDate":"2026-12-01T00:00:00Z","collectionViewUrl":"https://podcasts.apple.com/jp/podcast/id1"},
 {"collectionName":"No feed","artistName":"X"},
 {"collectionName":"Bad feed","feedUrl":"javascript:alert(1)"}]}`

func TestSearch(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		q := r.URL.Query()
		if r.URL.Path != "/search" || q.Get("term") != "例 & tech" || q.Get("media") != "podcast" || q.Get("country") != "JP" {
			t.Errorf("unexpected request %s", r.URL)
		}
		_, _ = w.Write([]byte(sample))
	}))
	defer srv.Close()
	c := NewITunes(srv.URL, "JP")
	for range 2 {
		shows, err := c.Search(context.Background(), "例 & tech")
		if err != nil {
			t.Fatal(err)
		}
		if len(shows) != 3 || shows[0].FeedURL != "https://example.com/feed.xml" || shows[0].Episodes != 42 {
			t.Fatalf("shows = %+v", shows)
		}
		if shows[1].FeedURL != "" || shows[2].FeedURL != "" {
			t.Errorf("unusable feed URLs were kept: %+v", shows[1:])
		}
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (cached)", calls)
	}
}

func TestLookup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/lookup" || r.URL.Query().Get("id") != "123" {
			t.Errorf("unexpected request %s", r.URL)
		}
		_, _ = w.Write([]byte(sample))
	}))
	defer srv.Close()
	c := NewITunes(srv.URL, "JP")
	show, ok, err := c.Lookup(context.Background(), "https://podcasts.apple.com/jp/podcast/rei/id123?i=99")
	if err != nil || !ok || show.Name != "例のテック番組" {
		t.Fatalf("Lookup = %+v, %v, %v", show, ok, err)
	}
	for _, u := range []string{"https://example.com/id123", "https://podcasts.apple.com/jp/charts"} {
		if _, ok, _ := c.Lookup(context.Background(), u); ok {
			t.Errorf("Lookup(%q) claimed the URL", u)
		}
	}
}

func TestSearch_Throttled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer srv.Close()
	if _, err := NewITunes(srv.URL, "JP").Search(context.Background(), "x"); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
}
