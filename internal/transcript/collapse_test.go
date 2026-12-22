package transcript

import (
	"strings"
	"testing"
	"time"
)

func TestCollapse(t *testing.T) {
	rep := strings.Repeat
	for _, c := range []struct{ name, in, want string }{
		{"right before and after speech", "更新がありまして" + rep("ふん", 90) + "\n\n" + rep("ふん", 200) + "まずはホームの話です", "更新がありましてふんふん…まずはホームの話です"},
		{"ten short words", "そうなんです。" + rep("うん", 10) + "それで", "そうなんです。うんうん…それで"},
		{"exactly five", rep("うん", 5), "うんうん…"},
		{"separated by punctuation", "はい。" + rep("うん、", 12) + "それで", "はい。うん、うん、…それで"},
		{"last copy ends differently", rep("うん、", 11) + "うん。それで", "うん、うん…。それで"},
		{"English, mixed case", "So. " + rep("Yeah, yeah. ", 6) + "Right, so", "So. Yeah, yeah.… Right, so"},
		{"sentences", "終わりです。" + rep("ご視聴ありがとうございました。", 6) + "\n次回は", "終わりです。ご視聴ありがとうございました。…\n次回は"},
		{"English sentences", rep("Thank you for watching. ", 7) + "Bye.", "Thank you for watching.… Bye."},
		{"speech starting like the phrase", "はい。" + rep("ふん", 20) + "ふるさとの話", "はい。ふんふん…ふるさとの話"},
		{"speech ending like the phrase", "これは新しい" + rep("はい", 20) + "。次に", "これは新しいはいはい…。次に"},
		{"two loops", rep("うん", 10) + "そこで" + rep("はい", 10), "うんうん…そこではいはい…"},
		{"a long sound", "あ" + rep("ー", 30) + "なるほど", "あーー…なるほど"},
		{"after a URL", "https://example.com/" + rep("うん", 9), "https://example.com/うんうん…"},
	} {
		if got := Collapse(c.in); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

func TestCollapse_LeavesTheRestAlone(t *testing.T) {
	rep := strings.Repeat
	for _, in := range []string{
		"", "。、\n", "うんうん", "はいはいはいはい、そうですね", "はい、はい、はい、はい。",
		"あーーーーー、そうか", "すごいwwwww", "ずっとずっとずっと前から",
		"1000000000000 円", "00000", "10,000,000,000,000", "1010101010101010", "3.3333333333333333", "090-0000-0000",
		"0x0000000000000000", "https://example.com/" + rep("a", 40) + "?x=" + rep("ab", 20), "www.example.com/" + rep("aa/", 9),
		"ありがとうございました。ありがとうございました。では、ありがとうございました。",
		"新しいiPhoneの話と、新しいiPadの話と、新しいMacの話をします。",
	} {
		if got := Collapse(in); got != in {
			t.Errorf("Collapse(%q) = %q", in, got)
		}
	}
}

// Whatever the input, only text that repeats may go.
func FuzzCollapse(f *testing.F) {
	f.Add("これは" + strings.Repeat("うん、", 12) + "うまい")
	f.Add(strings.Repeat("ab", 7) + "a https://example.com/" + strings.Repeat("a", 12))
	f.Fuzz(func(t *testing.T, in string) {
		in = strings.ReplaceAll(strings.ToValidUTF8(in, ""), ellipsis, "")
		rest := in
		for i, piece := range strings.Split(Collapse(in), ellipsis) {
			at := strings.Index(rest, piece)
			if at < 0 || i == 0 && at != 0 {
				t.Fatalf("Collapse(%q) = %q: made up %q", in, Collapse(in), piece)
			}
			rest = rest[at+len(piece):]
		}
	})
}

func TestCollapse_IsFastOnLongTranscripts(t *testing.T) {
	// About what four hours of English comes to, and one endless loop.
	var speech strings.Builder
	for i := range 40000 {
		speech.WriteString([]string{"so ", "the ", "server ", "has ", "a ", "cache, ", "which "}[i*i%7])
	}
	start := time.Now()
	Collapse(speech.String())
	if got := Collapse(strings.Repeat("ふん", 150000)); got != "ふんふん…" {
		t.Errorf("endless loop = %.40q", got)
	}
	if d := time.Since(start); d > 5*time.Second { // it takes well under a second
		t.Errorf("took %v", d)
	}
}
