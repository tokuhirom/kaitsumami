package feed

import (
	"encoding/xml"
	"fmt"
	"time"
)

type rssDocument struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title         string    `xml:"title"`
	Link          string    `xml:"link"`
	Description   string    `xml:"description"`
	Language      string    `xml:"language"`
	LastBuildDate string    `xml:"lastBuildDate,omitempty"`
	Items         []rssItem `xml:"item"`
}

type rssItem struct {
	Title       string  `xml:"title"`
	Link        string  `xml:"link"`
	GUID        rssGUID `xml:"guid"`
	PubDate     string  `xml:"pubDate"`
	Description string  `xml:"description"`
}

type rssGUID struct {
	IsPermaLink bool   `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

// SummaryItem is one summarized episode in the output feed.
type SummaryItem struct {
	Title string
	Link  string
	GUID  string // must not contain the feed's token, so items stay the same after a rotation
	Date  time.Time
	HTML  string
}

// Channel describes an output feed as a whole.
type Channel struct {
	Title, Link, Description string
}

// RenderRSS renders an output feed. The summaries are always Japanese.
func RenderRSS(ch Channel, items []SummaryItem) ([]byte, error) {
	doc := rssDocument{Version: "2.0", Channel: rssChannel{
		Title: ch.Title, Link: ch.Link, Description: ch.Description, Language: "ja",
	}}
	for i, it := range items {
		if i == 0 {
			doc.Channel.LastBuildDate = it.Date.UTC().Format(time.RFC1123Z)
		}
		doc.Channel.Items = append(doc.Channel.Items, rssItem{
			Title: it.Title, Link: it.Link, GUID: rssGUID{Value: it.GUID},
			PubDate: it.Date.UTC().Format(time.RFC1123Z), Description: it.HTML,
		})
	}
	out, err := xml.MarshalIndent(doc, "", " ")
	if err != nil {
		return nil, fmt.Errorf("feed: render rss: %w", err)
	}
	return append([]byte(xml.Header), out...), nil
}
