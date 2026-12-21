package summarize

import (
	"context"
	"strings"
	"testing"

	"github.com/tokuhirom/kaitsumami/internal/ai"
)

type fakeChat struct {
	users   []string
	systems []string
}

func (f *fakeChat) Chat(_ context.Context, system, user string, _ ai.AttemptFunc) (string, error) {
	f.users, f.systems = append(f.users, user), append(f.systems, system)
	if strings.Contains(system, "区間に分けて") {
		return "・区間の要点", nil
	}
	return "概要の行。\n\n## 話題\n- **要点**\n", nil
}

func TestSummarize_ShortGoesStraightToTheFinalPass(t *testing.T) {
	f := &fakeChat{}
	got, err := Summarize(context.Background(), f, Input{Podcast: "P", Title: "T", Notes: "SQLite", Transcript: "短い話。"},
		Options{Lines: 30, SectionChars: 1000}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != "概要の行。\n■ 話題\n・要点" {
		t.Errorf("summary = %q", got)
	}
	if len(f.users) != 1 || !strings.Contains(f.users[0], "短い話。") || !strings.Contains(f.users[0], "SQLite") {
		t.Errorf("prompts = %q", f.users)
	}
	if !strings.Contains(f.systems[0], "30行以内") || !strings.Contains(f.systems[0], "必ず日本語") {
		t.Errorf("system = %q", f.systems[0])
	}
}

func TestSummarize_LongIsSummarizedPerSection(t *testing.T) {
	f := &fakeChat{}
	_, err := Summarize(context.Background(), f, Input{Transcript: strings.Repeat("あいうえお。", 500)}, Options{Lines: 30, SectionChars: 1000}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.users) != 4 { // 3000 characters: 3 sections + the final pass
		t.Fatalf("%d calls, want 4", len(f.users))
	}
	if !strings.Contains(f.users[3], "・区間の要点") || strings.Contains(f.users[3], "あいうえお") {
		t.Errorf("final prompt = %q", f.users[3])
	}
}

func TestSections_LoseNothing(t *testing.T) {
	for _, text := range []string{
		strings.Repeat("あいうえお。", 777), strings.Repeat("あ", 5000), strings.Repeat("word ", 2000), strings.Repeat("A sentence. ", 900),
	} {
		var joined strings.Builder
		for _, s := range Sections(text, 1000) {
			if n := len([]rune(s)); n > 1200 || n == 0 {
				t.Errorf("section of %d characters", n)
			}
			joined.WriteString(s)
		}
		strip := strings.NewReplacer(" ", "").Replace
		if strip(joined.String()) != strip(text) {
			t.Errorf("text changed for %.20q", text)
		}
	}
	if got := Sections("  ", 1000); got != nil {
		t.Errorf("Sections(blank) = %q", got)
	}
}

func TestClean_EnforcesLength(t *testing.T) {
	got := Clean(strings.Repeat("・x\n", 100), 30)
	if n := strings.Count(got, "\n") + 1; n != 40 {
		t.Errorf("%d lines, want 40", n)
	}
}

func TestHTML_Escapes(t *testing.T) {
	got := HTML("概要<script>alert(1)</script>\n■ <b>\n・a & b\n・c\n終わり")
	want := "<p>概要&lt;script&gt;alert(1)&lt;/script&gt;</p>\n<h3>&lt;b&gt;</h3>\n<ul>\n<li>a &amp; b</li>\n<li>c</li>\n</ul>\n<p>終わり</p>\n"
	if got != want {
		t.Errorf("HTML = %q", got)
	}
}
