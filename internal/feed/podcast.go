// Package feed parses podcast feeds and OPML, and renders the summary feed.
package feed

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mmcdole/gofeed"
	"golang.org/x/net/html"
)

// maxEpisodes bounds how much of a long back catalogue is kept.
const maxEpisodes = 100

const maxNotesRunes = 20000

// ErrNoAudio means the document is a feed, but not a podcast.
var ErrNoAudio = errors.New("音声付きのエピソードがありません")

// Podcast is a parsed show.
type Podcast struct {
	Title       string
	SiteURL     string
	ImageURL    string
	Description string
	Language    string // two-letter code of the spoken language, as well as the feed lets us tell
	Episodes    []Episode
}

// Episode is one item with an audio enclosure.
type Episode struct {
	GUID        string
	Title       string
	Link        string
	AudioURL    string
	Notes       string
	PublishedAt time.Time
	DurationSec int
}

// ParsePodcast parses body, as fetched from feedURL, keeping the newest
// audio episodes.
func ParsePodcast(feedURL string, body []byte) (*Podcast, error) {
	f, err := gofeed.NewParser().Parse(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("フィードとして読めません: %w", err)
	}
	base, err := url.Parse(feedURL)
	if err != nil {
		return nil, fmt.Errorf("feed: parse url: %w", err)
	}

	p := &Podcast{
		Title:       oneLine(f.Title),
		SiteURL:     resolve(base, f.Link),
		Description: HTMLToText(f.Description),
	}
	if p.Title == "" {
		p.Title = base.Host
	}
	if f.ITunesExt != nil && f.ITunesExt.Image != "" {
		p.ImageURL = resolve(base, f.ITunesExt.Image)
	} else if f.Image != nil {
		p.ImageURL = resolve(base, f.Image.URL)
	}

	allDated := true
	for _, it := range f.Items {
		audio := audioURL(base, it)
		if audio == "" {
			continue
		}
		ep := Episode{
			GUID:     strings.TrimSpace(it.GUID),
			Title:    oneLine(it.Title),
			Link:     resolve(base, it.Link),
			AudioURL: audio,
		}
		if ep.GUID == "" {
			ep.GUID = audio
		}
		if ep.Title == "" {
			ep.Title = "(無題)"
		}
		notes := it.Content
		if notes == "" {
			notes = it.Description
		}
		ep.Notes = truncate(HTMLToText(notes), maxNotesRunes)
		switch {
		case it.PublishedParsed != nil:
			ep.PublishedAt = *it.PublishedParsed
		case it.UpdatedParsed != nil:
			ep.PublishedAt = *it.UpdatedParsed
		default:
			allDated = false
		}
		if it.ITunesExt != nil {
			ep.DurationSec = ParseDuration(it.ITunesExt.Duration)
		}
		p.Episodes = append(p.Episodes, ep)
	}
	if len(p.Episodes) == 0 {
		return nil, ErrNoAudio
	}
	// Without a date on every item, the feed's own order is the best guess.
	if allDated {
		sort.SliceStable(p.Episodes, func(i, j int) bool {
			return p.Episodes[i].PublishedAt.After(p.Episodes[j].PublishedAt)
		})
	}
	if len(p.Episodes) > maxEpisodes {
		p.Episodes = p.Episodes[:maxEpisodes]
	}
	p.Language = detectLanguage(f.Language, p)
	return p, nil
}

var audioExt = map[string]bool{
	".mp3": true, ".m4a": true, ".aac": true, ".ogg": true, ".oga": true, ".opus": true, ".wav": true, ".flac": true,
}

func audioURL(base *url.URL, it *gofeed.Item) string {
	for _, e := range it.Enclosures {
		u := resolve(base, e.URL)
		if u == "" {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(e.Type))
		if strings.HasPrefix(typ, "audio/") {
			return u
		}
		if typ == "" || typ == "application/octet-stream" {
			if pu, err := url.Parse(u); err == nil && audioExt[strings.ToLower(path.Ext(pu.Path))] {
				return u
			}
		}
	}
	return ""
}

// resolve makes ref absolute and drops anything that isn't http(s), so no
// javascript: or data: URL from a feed ever reaches the store.
func resolve(base *url.URL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	u, err := base.Parse(ref)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

// ParseDuration reads itunes:duration ("1:02:03", "47:56" or seconds) and
// returns 0 when it can't.
func ParseDuration(s string) int {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) > 3 {
		return 0
	}
	total := 0.0
	for _, p := range parts {
		n, err := strconv.ParseFloat(p, 64)
		if err != nil || !(n >= 0 && n < 1e6) {
			return 0
		}
		total = total*60 + n
	}
	return int(min(total, 1e6))
}

// detectLanguage guesses the spoken language. The transcription API assumes
// Japanese unless told otherwise, so an overseas show needs an explicit
// code. Hosting services often leave the feed's language tag at their
// default, so Japanese text in the feed outweighs the tag.
func detectLanguage(tag string, p *Podcast) string {
	var sb strings.Builder
	sb.WriteString(p.Title + p.Description)
	for i, e := range p.Episodes {
		if i == 10 {
			break
		}
		sb.WriteString(e.Title)
		sb.WriteString(truncate(e.Notes, 500))
	}
	kana, letters := 0, 0
	for _, r := range sb.String() {
		if unicode.In(r, unicode.Hiragana, unicode.Katakana) {
			kana++
		}
		if unicode.IsLetter(r) {
			letters++
		}
	}
	if letters > 0 && kana*10 >= letters {
		return "ja"
	}
	lang, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(tag)), "-")
	lang, _, _ = strings.Cut(lang, "_")
	if ValidLanguage(lang) {
		return lang
	}
	return "en"
}

// ValidLanguage reports whether s looks like a two-letter language code.
func ValidLanguage(s string) bool {
	return len(s) == 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] >= 'a' && s[1] <= 'z'
}

// HTMLToText flattens an HTML fragment to plain text with line breaks. The
// result is always rendered escaped, so no markup of a feed survives.
func HTMLToText(s string) string {
	z := html.NewTokenizer(strings.NewReader(s))
	var sb strings.Builder
	skip := 0
	for {
		switch z.Next() {
		case html.ErrorToken:
			return tidy(sb.String())
		case html.TextToken:
			if skip == 0 {
				sb.WriteString(string(z.Text()))
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "script", "style":
				skip++
			case "li":
				sb.WriteString("\n・")
			case "br", "p", "div", "ul", "ol", "tr", "h1", "h2", "h3", "h4", "h5", "h6":
				sb.WriteString("\n")
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "script", "style":
				skip = max(0, skip-1)
			case "p", "div", "ul", "ol", "h1", "h2", "h3", "h4", "h5", "h6":
				sb.WriteString("\n")
			}
		}
	}
}

// tidy unescapes what the tokenizer left, trims each line and collapses
// runs of blank lines.
func tidy(s string) string {
	s = html.UnescapeString(strings.ToValidUTF8(s, ""))
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" && (len(out) == 0 || out[len(out)-1] == "") {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(HTMLToText(s)), " ")
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// DiscoverFeed returns the first feed an HTML page advertises, or "".
func DiscoverFeed(pageURL string, body []byte) string {
	base, err := url.Parse(pageURL)
	if err != nil {
		return ""
	}
	z := html.NewTokenizer(bytes.NewReader(body))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			if tok.Data != "link" {
				continue
			}
			attrs := map[string]string{}
			for _, a := range tok.Attr {
				attrs[a.Key] = a.Val
			}
			typ := strings.ToLower(attrs["type"])
			if strings.Contains(strings.ToLower(attrs["rel"]), "alternate") &&
				(strings.Contains(typ, "rss") || strings.Contains(typ, "atom")) {
				if u := resolve(base, attrs["href"]); u != "" {
					return u
				}
			}
		}
	}
}
