// Package directory looks podcasts up in a public registry.
package directory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Show is one registry entry.
type Show struct {
	Name      string
	Author    string
	FeedURL   string // "" when the registry lists the show without a public feed
	ImageURL  string
	PageURL   string
	Genre     string
	Episodes  int
	UpdatedAt time.Time
}

// Directory is a podcast registry. Lookup resolves a registry page URL the
// user pasted; ok is false when the URL isn't one of this registry's.
type Directory interface {
	Search(ctx context.Context, term string) ([]Show, error)
	Lookup(ctx context.Context, pageURL string) (show Show, ok bool, err error)
}

// ErrBusy means the registry's rate limit was hit.
var ErrBusy = errors.New("番組検索が混み合っています。1分ほど待ってからやり直してください")

const (
	cacheTTL     = time.Hour
	cacheMax     = 200
	maxBodyBytes = 4 << 20
	searchLimit  = 20
)

// ITunes searches Apple's podcast directory through the iTunes Search API,
// which needs no key and allows roughly 20 calls a minute.
// https://performance-partners.apple.com/search-api
type ITunes struct {
	baseURL string
	country string
	http    *http.Client

	mu    sync.Mutex
	cache map[string]cacheEntry
}

type cacheEntry struct {
	shows []Show
	at    time.Time
}

// NewITunes builds a client for the store of the given country code.
func NewITunes(baseURL, country string) *ITunes {
	return &ITunes{
		baseURL: baseURL, country: country,
		http:  &http.Client{Timeout: 15 * time.Second},
		cache: map[string]cacheEntry{},
	}
}

// Search finds shows by name.
func (c *ITunes) Search(ctx context.Context, term string) ([]Show, error) {
	return c.get(ctx, "/search", url.Values{
		"media": {"podcast"}, "entity": {"podcast"}, "term": {term},
		"country": {c.country}, "limit": {strconv.Itoa(searchLimit)},
	})
}

var applePodcastID = regexp.MustCompile(`/id(\d+)$`)

// Lookup resolves a podcasts.apple.com show page.
func (c *ITunes) Lookup(ctx context.Context, pageURL string) (Show, bool, error) {
	u, err := url.Parse(pageURL)
	if err != nil || (u.Hostname() != "podcasts.apple.com" && u.Hostname() != "itunes.apple.com") {
		return Show{}, false, nil
	}
	m := applePodcastID.FindStringSubmatch(strings.TrimRight(u.Path, "/"))
	if m == nil {
		return Show{}, false, nil
	}
	shows, err := c.get(ctx, "/lookup", url.Values{"id": {m[1]}, "entity": {"podcast"}, "country": {c.country}})
	if err != nil {
		return Show{}, true, err
	}
	if len(shows) == 0 {
		return Show{}, true, errors.New("この番組は Apple Podcasts に見つかりません")
	}
	return shows[0], true, nil
}

func (c *ITunes) get(ctx context.Context, path string, q url.Values) ([]Show, error) {
	key := path + "?" + q.Encode()
	c.mu.Lock()
	e, ok := c.cache[key]
	c.mu.Unlock()
	if ok && time.Since(e.at) < cacheTTL {
		return e.shows, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+key, nil)
	if err != nil {
		return nil, fmt.Errorf("directory: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("番組検索に接続できません: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	// Apple answers 403 as well as 429 when it throttles.
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		return nil, ErrBusy
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("番組検索が HTTP %d を返しました", resp.StatusCode)
	}

	var doc struct {
		Results []struct {
			CollectionName    string    `json:"collectionName"`
			ArtistName        string    `json:"artistName"`
			FeedURL           string    `json:"feedUrl"`
			ArtworkURL600     string    `json:"artworkUrl600"`
			ArtworkURL100     string    `json:"artworkUrl100"`
			CollectionViewURL string    `json:"collectionViewUrl"`
			PrimaryGenreName  string    `json:"primaryGenreName"`
			TrackCount        int       `json:"trackCount"`
			ReleaseDate       time.Time `json:"releaseDate"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("番組検索の応答を読めません: %w", err)
	}
	shows := make([]Show, 0, len(doc.Results))
	for _, r := range doc.Results {
		if r.CollectionName == "" {
			continue
		}
		img := r.ArtworkURL100
		if img == "" {
			img = r.ArtworkURL600
		}
		shows = append(shows, Show{
			Name: r.CollectionName, Author: r.ArtistName, FeedURL: httpURL(r.FeedURL), ImageURL: httpURL(img),
			PageURL: httpURL(r.CollectionViewURL), Genre: r.PrimaryGenreName, Episodes: r.TrackCount, UpdatedAt: r.ReleaseDate,
		})
	}

	c.mu.Lock()
	if len(c.cache) >= cacheMax {
		clear(c.cache)
	}
	c.cache[key] = cacheEntry{shows: shows, at: time.Now()}
	c.mu.Unlock()
	return shows, nil
}

func httpURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return s
}
