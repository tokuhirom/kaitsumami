package feed

import (
	"encoding/xml"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
)

const sample = `<?xml version="1.0"?><rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel>
<title>Show &amp; Tell</title><link>/</link><language>en-US</language><description>&lt;p&gt;About&lt;/p&gt;</description><itunes:image href="javascript:alert(1)"/>
<item><title>Old</title><guid>1</guid><pubDate>Tue, 01 Dec 2026 00:00:00 +0000</pubDate><enclosure url="old.mp3" type="audio/mpeg"/></item>
<item><title>New
 one</title><guid>2</guid><link>javascript:alert(1)</link><pubDate>Wed, 02 Dec 2026 00:00:00 +0000</pubDate><itunes:duration>1:02:03</itunes:duration>
 <description>&lt;p&gt;Hi &lt;b&gt;there&lt;/b&gt;&lt;/p&gt;&lt;script&gt;alert(1)&lt;/script&gt;&lt;ul&gt;&lt;li&gt;a&lt;/li&gt;&lt;li&gt;b&lt;/li&gt;&lt;/ul&gt;</description>
 <enclosure url="https://cdn.example.com/new.m4a?t=1" type="audio/x-m4a"/></item>
<item><title>PDF</title><enclosure url="a.pdf" type="application/pdf"/></item>
<item><title>No type</title><guid>3</guid><pubDate>Mon, 30 Nov 2026 00:00:00 +0000</pubDate><enclosure url="x.mp3"/></item>
<item><title>Local</title><enclosure url="file:///etc/passwd" type="audio/mpeg"/></item>
</channel></rss>`

func TestParsePodcast(t *testing.T) {
	p, err := ParsePodcast("https://example.com/feeds/a.xml", []byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if p.Title != "Show & Tell" || p.SiteURL != "https://example.com/" || p.ImageURL != "" || p.Description != "About" || p.Language != "en" {
		t.Errorf("podcast = %+v", p)
	}
	if len(p.Episodes) != 3 {
		t.Fatalf("episodes = %+v", p.Episodes)
	}
	e := p.Episodes[0]
	if e.Title != "New one" || e.Link != "" || e.DurationSec != 3723 || e.AudioURL != "https://cdn.example.com/new.m4a?t=1" {
		t.Errorf("newest = %+v", e)
	}
	if e.Notes != "Hi there\n\n・a\n・b" {
		t.Errorf("notes = %q", e.Notes)
	}
	if p.Episodes[1].AudioURL != "https://example.com/feeds/old.mp3" {
		t.Errorf("relative audio URL = %q", p.Episodes[1].AudioURL)
	}
}

func TestParsePodcast_NotAPodcast(t *testing.T) {
	_, err := ParsePodcast("https://example.com/", []byte(`<rss version="2.0"><channel><title>Blog</title><item><title>x</title></item></channel></rss>`))
	if !errors.Is(err, ErrNoAudio) {
		t.Errorf("err = %v, want ErrNoAudio", err)
	}
	if _, err := ParsePodcast("https://example.com/", []byte("<html></html>")); err == nil {
		t.Error("HTML was accepted")
	}
}

func TestDetectLanguage(t *testing.T) {
	for _, tt := range []struct{ tag, title, want string }{
		{"ja", "Rebuild", "ja"},
		{"en", "ひとり開発ラジオ", "ja"}, // hosting default left in place
		{"de-DE", "Technik", "de"},
		{"", "Notes", "en"},
		{"english", "Notes", "en"},
	} {
		if got := detectLanguage(tt.tag, &Podcast{Title: tt.title}); got != tt.want {
			t.Errorf("detectLanguage(%q, %q) = %q, want %q", tt.tag, tt.title, got, tt.want)
		}
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]int{"1:02:03": 3723, "47:56": 2876, "3600": 3600, "05:32.5": 332, "": 0, "abc": 0, "1:2:3:4": 0, "-5": 0, "NaN": 0} {
		if got := ParseDuration(in); got != want {
			t.Errorf("ParseDuration(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestDiscoverFeed(t *testing.T) {
	page := `<head><link rel="stylesheet" href="a.css"><link rel="alternate" type="application/rss+xml" href="/podcast.rss"></head>`
	if got := DiscoverFeed("https://example.com/x/", []byte(page)); got != "https://example.com/podcast.rss" {
		t.Errorf("DiscoverFeed = %q", got)
	}
}

func TestOPML_RoundTrip(t *testing.T) {
	in := []Subscription{{Title: `A "&" <B>`, FeedURL: "https://example.com/?a=1&b=2", SiteURL: "https://example.com/"}, {Title: "日本語", FeedURL: "https://example.jp/f"}}
	b, err := RenderOPML(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ParseOPML(strings.NewReader(string(b)))
	if err != nil || len(out) != 2 || out[0] != in[0] || out[1] != in[1] {
		t.Errorf("round trip = %+v, %v", out, err)
	}
	nested := `<opml version="1.0"><body><outline text="folder"><outline text="x" xmlUrl="https://example.com/x"/></outline></body></opml>`
	if out, err := ParseOPML(strings.NewReader(nested)); err != nil || len(out) != 1 || out[0].Title != "x" {
		t.Errorf("nested = %+v, %v", out, err)
	}
}

func TestRenderRSS_IsReadableByAFeedParser(t *testing.T) {
	date := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	b, err := RenderRSS(Channel{Title: "A & B", Link: "https://example.com/s/", Description: "d"}, []SummaryItem{{Title: "a & b \x01", Link: "https://example.com/s/episodes/1", GUID: "g1", Date: date, HTML: "<p>x &lt;y&gt; ]]&gt;</p>"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := xml.Unmarshal(b, new(struct{})); err != nil {
		t.Fatal(err)
	}
	f, err := gofeed.NewParser().ParseString(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if f.Title != "A & B" || f.Link != "https://example.com/s/" {
		t.Errorf("channel = %q %q", f.Title, f.Link)
	}
	it := f.Items[0]
	if it.GUID != "g1" || it.Description != "<p>x &lt;y&gt; ]]&gt;</p>" || !it.PublishedParsed.Equal(date) || it.Link != "https://example.com/s/episodes/1" {
		t.Errorf("item = %+v", it)
	}
}
