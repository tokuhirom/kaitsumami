package web

import (
	"fmt"
	"html/template"
	"math"
	"strings"
	"time"

	"github.com/tokuhirom/kaitsumami/internal/jst"
	"github.com/tokuhirom/kaitsumami/internal/store"
)

var funcs = template.FuncMap{
	"date":   date,
	"length": length,
	"minutes": func(sec float64) string {
		return length(int(math.Round(sec)))
	},
	"yen":    yen,
	"status": status,
	"lead":   lead,
}

func date(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(jst.Zone).Format("2006-01-02")
}

func length(sec int) string {
	if sec <= 0 {
		return ""
	}
	m := (sec + 30) / 60
	if m == 0 {
		return "1分未満"
	}
	if m < 60 {
		return fmt.Sprintf("%d分", m)
	}
	return fmt.Sprintf("%d時間%02d分", m/60, m%60)
}

// uptime rounds down, so that a server started a moment ago doesn't claim more.
func uptime(d time.Duration) string {
	m := int(d / time.Minute)
	switch {
	case m < 1:
		return "1分未満"
	case m < 60:
		return fmt.Sprintf("%d分", m)
	case m < 24*60:
		return fmt.Sprintf("%d時間%d分", m/60, m%60)
	}
	return fmt.Sprintf("%d日%d時間", m/(24*60), m/60%24)
}

func clock(sec int) string {
	return fmt.Sprintf("%d:%02d:%02d", sec/3600, sec/60%60, sec%60)
}

// yen always reads as an estimate.
func yen(v float64) string {
	switch {
	case v <= 0:
		return "0円"
	case v < 0.1:
		return "約0.1円未満"
	case v < 10:
		return fmt.Sprintf("約%.1f円", v)
	}
	return fmt.Sprintf("約%.0f円", v)
}

func status(e store.Episode) string {
	switch e.Status {
	case store.StatusQueued:
		if e.Message != "" {
			return "待機中"
		}
		return "順番待ち"
	case store.StatusRunning:
		if e.Stage != "" {
			return e.Stage
		}
		return "処理中"
	case store.StatusDone:
		return "要約済み"
	case store.StatusFailed:
		return "失敗"
	}
	return "未処理"
}

// lead is the first line of a summary, for lists.
func lead(summary string) string {
	l, _, _ := strings.Cut(summary, "\n")
	return l
}

const (
	paragraphRunes    = 180
	maxParagraphRunes = 400
)

// Paragraphs breaks a transcript, which arrives as one long line, into
// paragraphs at sentence ends. Whisper often leaves out Japanese
// punctuation, so spaces, and finally any character, serve as a fallback.
func Paragraphs(text string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if p := strings.TrimSpace(string(cur)); p != "" {
			out = append(out, p)
		}
		cur = cur[:0]
	}
	runes := []rune(text)
	for i, r := range runes {
		if r == '\n' {
			flush()
			continue
		}
		cur = append(cur, r)
		if len(cur) < paragraphRunes {
			continue
		}
		atEnd := i+1 == len(runes) || runes[i+1] == ' '
		switch {
		case strings.ContainsRune("。！？", r), strings.ContainsRune(".!?", r) && atEnd,
			len(cur) >= maxParagraphRunes*3/4 && (r == ' ' || r == '　' || r == '、'),
			len(cur) >= maxParagraphRunes:
			flush()
		}
	}
	flush()
	return out
}
