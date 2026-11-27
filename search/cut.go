package search

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	snippetBefore    = 150     // runes before a marker
	snippetAfter     = 450     // runes after a marker
	snippetMaxRunes  = 900     // a merged snippet is at most this long
	maxSnippets      = 3       // per string
	snippetScanBytes = 2 << 20 // only the first 2 MB of a string is scanned
	phraseContext    = 600     // runes returned around a local phrase match
	maxMatches       = 3       // _matches entries per hit
)

// headTail splits max into head (3/4) and tail (1/4) rune counts.
func headTail(max int) (head, tail int) { return max * 3 / 4, max / 4 }

// fwd moves byte offset i forward by n runes, not past hi.
func fwd(s string, i, n, hi int) int {
	for ; n > 0 && i < hi; n-- {
		_, size := utf8.DecodeRuneInString(s[i:hi])
		i += size
	}
	return i
}

// back moves byte offset i back by n runes, not before lo.
func back(s string, i, n, lo int) int {
	for ; n > 0 && i > lo; n-- {
		_, size := utf8.DecodeLastRuneInString(s[lo:i])
		i -= size
	}
	return i
}

// cutHeadTail keeps the first max*3/4 and the last max/4 runes of a string
// longer than max runes, with a marker that says how many runes were cut.
func cutHeadTail(s string, max int) (string, bool) {
	n := utf8.RuneCountInString(s)
	if n <= max {
		return s, false
	}
	head, tail := headTail(max)
	hb := fwd(s, 0, head, len(s))
	tb := back(s, len(s), tail, hb)
	return s[:hb] + fmt.Sprintf("…[%d chars cut]…", n-head-tail) + s[tb:], true
}

type span struct{ a, b int } // byte offsets, [a, b)

// errorSnippets returns up to 3 pieces of the part of s between the first head
// and the last tail runes (scanned up to 2 MB) around error markers. Markers
// are tried in priority order, occurrences left to right; a window that
// overlaps accepted ones is merged with them if the union is at most 900 runes,
// else dropped. The result is in document order.
func errorSnippets(s string, head, tail int, markers []string) []string {
	if utf8.RuneCountInString(s) <= head+tail {
		return nil
	}
	lo := fwd(s, 0, head, len(s))
	hi := back(s, len(s), tail, lo)
	hi = min(hi, runeFloor(s, snippetScanBytes))
	if hi <= lo {
		return nil
	}
	region := s[lo:hi]
	var acc []span
	for _, m := range markers {
		if m == "" {
			continue
		}
		for off := 0; ; {
			i := strings.Index(region[off:], m)
			if i < 0 {
				break
			}
			p := off + i
			w := span{back(region, p, snippetBefore, 0), fwd(region, p+len(m), snippetAfter, len(region))}
			acc = addWindow(region, acc, w)
			off = p + len(m)
		}
	}
	if len(acc) == 0 {
		return nil
	}
	sort.Slice(acc, func(i, j int) bool { return acc[i].a < acc[j].a })
	out := make([]string, len(acc))
	for i, w := range acc {
		out[i] = region[w.a:w.b]
	}
	return out
}

// addWindow merges w into the accepted windows (kept disjoint).
func addWindow(region string, acc []span, w span) []span {
	u, overlaps := w, false
	for _, a := range acc {
		if a.a < w.b && w.a < a.b {
			overlaps = true
			u.a, u.b = min(u.a, a.a), max(u.b, a.b)
		}
	}
	if !overlaps {
		if len(acc) < maxSnippets {
			acc = append(acc, w)
		}
		return acc
	}
	if utf8.RuneCountInString(region[u.a:u.b]) > snippetMaxRunes {
		return acc
	}
	kept := acc[:0]
	for _, a := range acc {
		if !(a.a < w.b && w.a < a.b) {
			kept = append(kept, a)
		}
	}
	return append(kept, u)
}

var quotedPhrase = regexp.MustCompile(`"([^"]*)"`)

// queryPhrases returns the non-blank quoted phrases of a query.
func queryPhrases(query string) []string {
	var out []string
	for _, m := range quotedPhrase.FindAllStringSubmatch(query, -1) {
		if strings.TrimSpace(m[1]) != "" {
			out = append(out, m[1])
		}
	}
	return out
}

// phraseMatches returns, for each quoted phrase of query found in s
// (case-insensitive), up to 600 runes of s around its first match.
func phraseMatches(s, query string) []string {
	return matchPhrases(s, queryPhrases(query))
}

// matchPhrases finds each phrase in the first 2 MB of s (like errorSnippets)
// and returns up to 600 runes of s around its first match; the context may run
// past the scanned part. Case folding is the simple per-rune lower case
// (unicode.ToLower), so ASCII is plain case-insensitive matching, letters with
// one-rune case pairs fold (É/é, the Kelvin sign K/k), and multi-rune folds do
// not apply ("ß" does not match "ss", final "ς" does not match "Σ").
func matchPhrases(s string, phrases []string) []string {
	if len(phrases) == 0 || s == "" {
		return nil
	}
	scanned := s[:runeFloor(s, snippetScanBytes)]
	low := strings.Map(unicode.ToLower, scanned)
	var out []string
	for _, p := range phrases {
		pl := strings.Map(unicode.ToLower, p)
		if pl == "" {
			continue
		}
		i := strings.Index(low, pl)
		if i < 0 {
			continue
		}
		// Per-rune lowering keeps the rune count but not the byte length, so
		// map the match back to s by rune position.
		start := i
		if low != scanned {
			start = fwd(s, 0, utf8.RuneCountInString(low[:i]), len(s))
		}
		n := utf8.RuneCountInString(pl)
		before := 0
		if n < phraseContext {
			before = (phraseContext - n) / 2
		}
		a := back(s, start, before, 0)
		b := fwd(s, a, phraseContext, len(s))
		if got := utf8.RuneCountInString(s[a:b]); got < phraseContext {
			a = back(s, a, phraseContext-got, 0)
		}
		out = append(out, s[a:b])
	}
	return out
}

// runeFloor returns min(len(s), n), moved back to the start of a rune.
func runeFloor(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}
