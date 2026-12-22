// Package transcript tidies what a speech recognizer wrote.
package transcript

import (
	"regexp"
	"strings"
	"unicode"
)

const (
	// People do say "はいはいはい", but hardly five times in a row.
	minRepeats = 5
	// A single character is different: "あーーーー" and "wwwww" are ways to
	// write a sound, not a word said again and again.
	minCharRepeats = 10
	// shortUnit is the longest phrase that is shown twice before the "…".
	shortUnit = 4
	// maxUnit bounds the length of a repeated phrase, and with it the work
	// per character. Lengths don't count spaces and punctuation.
	maxUnit = 100

	ellipsis = "…"
)

var urls = regexp.MustCompile(`(?:https?://|www\.)[!-~]+`)

func repeatsFor(unit int) int {
	if unit == 1 {
		return minCharRepeats
	}
	return minRepeats
}

// Collapse shortens the loops Whisper falls into on music, laughter and
// silence, where it writes one phrase over and over: "うんうんうんうんうん" becomes
// "うんうん…". Spaces, punctuation and letter case don't interrupt a loop.
// Only whole copies of a phrase that stays visible are removed, so speech
// right after a loop survives.
func Collapse(text string) string {
	runes := []rune(text)
	sig, pos := significant(text, runes)

	var sb strings.Builder
	copied := 0 // runes written so far
	from := 0   // start of the unprocessed part of sig
	run := make([]int, maxUnit+1)
	for j := 0; j < len(sig); j++ {
		for unit := 1; unit <= maxUnit && j-unit >= from; unit++ {
			if sig[j] != sig[j-unit] {
				run[unit] = 0
				continue
			}
			run[unit]++
			if run[unit] != unit*(repeatsFor(unit)-1) || !collapsible(sig[j-unit+1:j+1]) {
				continue
			}
			start, end := j+1-unit*repeatsFor(unit), j+1
			for end < len(sig) && sig[end] == sig[end-unit] {
				end++
			}
			// The loop can also cover a part of a copy. Leave it at the side
			// that isn't cut off by a space or punctuation: it may belong to
			// the speech there.
			rest := (end - start) % unit
			if !gapBefore(pos, start) && gapBefore(pos, end) || end == len(sig) && !gapBefore(pos, start) {
				start += rest
			} else {
				end -= rest
			}

			keep := start + 2*unit
			if unit > shortUnit {
				keep = start + unit
			}
			keptTo, next := pos[keep-1]+1, pos[end-1]+1
			// "ありがとう。…" reads better than "ありがとう…。"
			if p := punctuation(runes[keptTo:]); p > 0 && string(runes[keptTo:keptTo+p]) == string(runes[next:next+punctuation(runes[next:])]) {
				keptTo, next = keptTo+p, next+p
			}
			sb.WriteString(string(runes[copied:keptTo]))
			sb.WriteString(ellipsis)
			copied = next

			from, j = end, end-1
			clear(run)
			break
		}
	}
	if copied == 0 {
		return text
	}
	sb.WriteString(string(runes[copied:]))
	return sb.String()
}

// significant returns the characters that are compared, and where each one
// is in runes. Those of a URL get values that match nothing.
func significant(text string, runes []rune) (sig []rune, pos []int) {
	inURL := make([]bool, len(runes)+1)
	for _, loc := range urls.FindAllStringIndex(text, -1) {
		start := len([]rune(text[:loc[0]]))
		for i := range loc[1] - loc[0] { // URLs are ASCII
			inURL[start+i] = true
		}
	}
	for i, r := range runes {
		if inURL[i] {
			sig, pos = append(sig, rune(-1-i)), append(pos, i)
		} else if !unicode.IsSpace(r) && !unicode.IsPunct(r) {
			sig, pos = append(sig, unicode.ToLower(r)), append(pos, i)
		}
	}
	return sig, pos
}

// collapsible rejects numbers: "1000000000000" isn't a loop.
func collapsible(unit []rune) bool {
	digits, others := false, false
	for _, r := range unit {
		if unicode.IsNumber(r) {
			digits = true
		} else {
			others = true
		}
	}
	return !digits || others && len(unit) > shortUnit
}

// gapBefore reports whether spaces or punctuation, or an end of the text,
// separate sig[i] from the character before it.
func gapBefore(pos []int, i int) bool {
	return i == 0 || i == len(pos) || pos[i] != pos[i-1]+1
}

// punctuation counts the punctuation characters runes starts with.
func punctuation(runes []rune) int {
	for i, r := range runes {
		if !unicode.IsPunct(r) {
			return i
		}
	}
	return len(runes)
}
