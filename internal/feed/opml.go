package feed

import (
	"encoding/xml"
	"fmt"
	"io"

	"golang.org/x/net/html/charset"
)

type outline struct {
	Text     string    `xml:"text,attr"`
	Title    string    `xml:"title,attr,omitempty"`
	Type     string    `xml:"type,attr,omitempty"`
	XMLURL   string    `xml:"xmlUrl,attr,omitempty"`
	HTMLURL  string    `xml:"htmlUrl,attr,omitempty"`
	Outlines []outline `xml:"outline"`
}

type opmlDocument struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr,omitempty"`
	Head    struct {
		Title string `xml:"title,omitempty"`
	} `xml:"head"`
	Body struct {
		Outlines []outline `xml:"outline"`
	} `xml:"body"`
}

// Subscription is one feed in an OPML document.
type Subscription struct {
	Title, FeedURL, SiteURL string
}

// ParseOPML flattens an OPML document into its feeds; folders are ignored.
func ParseOPML(r io.Reader) ([]Subscription, error) {
	var doc opmlDocument
	dec := xml.NewDecoder(r)
	dec.CharsetReader = charset.NewReaderLabel
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("feed: parse opml: %w", err)
	}
	var subs []Subscription
	var walk func([]outline)
	walk = func(os []outline) {
		for _, o := range os {
			if o.XMLURL != "" {
				title := o.Title
				if title == "" {
					title = o.Text
				}
				subs = append(subs, Subscription{Title: title, FeedURL: o.XMLURL, SiteURL: o.HTMLURL})
			}
			walk(o.Outlines)
		}
	}
	walk(doc.Body.Outlines)
	return subs, nil
}

// RenderOPML renders subs as an OPML document other podcast apps can read.
func RenderOPML(subs []Subscription) ([]byte, error) {
	var doc opmlDocument
	doc.Version = "2.0"
	doc.Head.Title = "kaitsumami subscriptions"
	for _, s := range subs {
		doc.Body.Outlines = append(doc.Body.Outlines, outline{
			Text: s.Title, Title: s.Title, Type: "rss", XMLURL: s.FeedURL, HTMLURL: s.SiteURL,
		})
	}
	out, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("feed: render opml: %w", err)
	}
	return append([]byte(xml.Header), out...), nil
}
