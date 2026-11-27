package search

import (
	"bufio"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCutHeadTail(t *testing.T) {
	s := strings.Repeat("h", 1500) + strings.Repeat("m", 1000) + strings.Repeat("t", 500)
	got, cut := cutHeadTail(s, 2000)
	want := strings.Repeat("h", 1500) + "…[1000 chars cut]…" + strings.Repeat("t", 500)
	if !cut || got != want {
		t.Fatalf("cut=%v got %d runes", cut, utf8.RuneCountInString(got))
	}

	short := strings.Repeat("é", 2000)
	if got, cut := cutHeadTail(short, 2000); cut || got != short {
		t.Fatalf("short string changed: cut=%v", cut)
	}

	multi := strings.Repeat("é", 1500) + strings.Repeat("ü", 1000) + strings.Repeat("日", 500)
	got, cut = cutHeadTail(multi, 2000)
	want = strings.Repeat("é", 1500) + "…[1000 chars cut]…" + strings.Repeat("日", 500)
	if !cut || got != want || !utf8.ValidString(got) {
		t.Fatalf("multi-byte: cut=%v valid=%v", cut, utf8.ValidString(got))
	}
}

// filler returns n runes of text that holds no default error marker.
func filler(n int) string {
	const unit = "abcdefghij klmnopq rstuvw xyz 0123456789 "
	return strings.Repeat(unit, n/len(unit)+1)[:n]
}

func TestErrorSnippetsPriority(t *testing.T) {
	msg := `'msg': 'Value error, Flow run parameters must be less than 16,777,216 bytes when serialized (got 18,672,957 bytes).'`
	prefect := "PrefectHTTPStatusError: Client error '422 Unprocessable Entity'"
	// At 300 (the real document) and at 400 characters, where the Error:
	// window alone would end inside the msg text and a merge would pass 900.
	for _, dist := range []int{300, 400} {
		s := filler(3000) + prefect + filler(dist-len(prefect)+strings.Index(prefect, "Error:")) + msg + filler(3000)
		if d := strings.Index(s, "'msg':") - strings.Index(s, "Error:"); d != dist {
			t.Fatalf("setup: distance %d", d)
		}
		got := errorSnippets(s, 1500, 500, defaultErrorMarkers)
		found := false
		for _, sn := range got {
			if strings.Contains(sn, msg) {
				found = true
			}
			if n := utf8.RuneCountInString(sn); n > 900 {
				t.Errorf("%d: snippet has %d runes", dist, n)
			}
		}
		if !found {
			t.Errorf("%d: no snippet holds the full msg text: %q", dist, got)
		}
	}
}

func TestErrorSnippetsMergeAndCap(t *testing.T) {
	t.Run("merge", func(t *testing.T) {
		s := filler(3000) + "Error: one" + filler(90) + "Exception two" + filler(3000)
		got := errorSnippets(s, 1500, 500, defaultErrorMarkers)
		if len(got) != 1 {
			t.Fatalf("got %d snippets: %q", len(got), got)
		}
		if !strings.Contains(got[0], "Error: one") || !strings.Contains(got[0], "Exception two") {
			t.Errorf("merged snippet lacks a marker: %q", got[0])
		}
		if n := utf8.RuneCountInString(got[0]); n > 900 {
			t.Errorf("merged snippet has %d runes", n)
		}
	})
	t.Run("cap", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(filler(3000))
		for i := 0; i < 5; i++ {
			b.WriteString("Error: e" + string(rune('0'+i)) + filler(2000))
		}
		b.WriteString(filler(1000))
		got := errorSnippets(b.String(), 1500, 500, defaultErrorMarkers)
		if len(got) != 3 {
			t.Fatalf("got %d snippets", len(got))
		}
		for i, sn := range got {
			if want := "Error: e" + string(rune('0'+i)); !strings.Contains(sn, want) {
				t.Errorf("snippet %d lacks %q", i, want)
			}
		}
	})
	t.Run("priority then document order", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(filler(3000))
		for i := 0; i < 4; i++ {
			b.WriteString("Error: e" + string(rune('0'+i)) + filler(2000))
		}
		b.WriteString(`'msg': late` + filler(3000))
		got := errorSnippets(b.String(), 1500, 500, defaultErrorMarkers)
		if len(got) != 3 {
			t.Fatalf("got %d snippets", len(got))
		}
		for i, want := range []string{"Error: e0", "Error: e1", "'msg': late"} {
			if !strings.Contains(got[i], want) {
				t.Errorf("snippet %d lacks %q: %q", i, want, got[i])
			}
		}
	})
	t.Run("only the cut middle", func(t *testing.T) {
		s := "Error: in head" + filler(3000) + "Error: in tail"
		if got := errorSnippets(s, 1500, 500, defaultErrorMarkers); got != nil {
			t.Fatalf("got %q", got)
		}
	})
}

func TestErrorSnippetsShortString(t *testing.T) {
	if got := errorSnippets("Error: boom "+filler(100), 1500, 500, defaultErrorMarkers); got != nil {
		t.Fatalf("got %q", got)
	}
}

func TestErrorSnippetsScanLimit(t *testing.T) {
	const limit = 2 << 20
	late := filler(limit+100) + "Error: late" + filler(3000)
	if got := errorSnippets(late, 1500, 500, defaultErrorMarkers); got != nil {
		t.Fatalf("marker past 2 MB scanned: %d snippets", len(got))
	}
	early := filler(limit-1000) + "Error: early" + filler(3000)
	got := errorSnippets(early, 1500, 500, defaultErrorMarkers)
	if len(got) != 1 || !strings.Contains(got[0], "Error: early") {
		t.Fatalf("marker before 2 MB not found: %d snippets", len(got))
	}
	// The cut at 2 MB lands on a rune boundary.
	multi := "a" + strings.Repeat("é", limit/2-300) + "Error: x" + strings.Repeat("é", 2000)
	got = errorSnippets(multi, 10, 10, defaultErrorMarkers)
	if len(got) != 1 || !strings.Contains(got[0], "Error: x") || !utf8.ValidString(got[0]) {
		t.Fatalf("multi-byte at the limit: %d snippets", len(got))
	}
}

func TestPhraseMatches(t *testing.T) {
	long := filler(25000) + "the Unhandled ERROR: POST /v1/runnables" + filler(25000)
	got := phraseMatches(long, `"unhandled error" AND level:ERROR`)
	if len(got) != 1 || !strings.Contains(got[0], "Unhandled ERROR") {
		t.Fatalf("got %q", got)
	}
	if n := utf8.RuneCountInString(got[0]); n != 600 {
		t.Errorf("match has %d runes, want 600", n)
	}

	if got := phraseMatches(long, "unhandled error"); got != nil {
		t.Errorf("unquoted query matched: %q", got)
	}
	if got := phraseMatches(long, `"not there"`); got != nil {
		t.Errorf("missing phrase matched: %q", got)
	}
	short := "Ünicode Unhandled error here"
	if got := phraseMatches(short, `"ünicode" OR "HERE"`); !reflect.DeepEqual(got, []string{short, short}) {
		t.Errorf("short: %q", got)
	}
}

func TestPhraseMatchesScanLimit(t *testing.T) {
	const limit = 2 << 20
	late := filler(limit+100) + "Unhandled error late" + filler(3000)
	if got := phraseMatches(late, `"unhandled error"`); got != nil {
		t.Fatalf("phrase past 2 MB matched: %d matches", len(got))
	}
	early := filler(limit-1000) + "Unhandled error early" + filler(3000)
	got := phraseMatches(early, `"unhandled error"`)
	if len(got) != 1 || !strings.Contains(got[0], "Unhandled error early") {
		t.Fatalf("phrase before 2 MB not found: %d matches", len(got))
	}
	// The context may run past the scan limit: only the match must be inside.
	if n := utf8.RuneCountInString(got[0]); n != 600 {
		t.Errorf("match has %d runes, want 600", n)
	}
	// The cut at 2 MB lands on a rune boundary.
	multi := "a" + strings.Repeat("é", limit/2-300) + "Boom here" + strings.Repeat("é", 2000)
	got = phraseMatches(multi, `"boom HERE"`)
	if len(got) != 1 || !strings.Contains(got[0], "Boom here") || !utf8.ValidString(got[0]) {
		t.Fatalf("multi-byte at the limit: %q", got)
	}
}

func TestPhraseMatchesNonASCIIFolding(t *testing.T) {
	// Per-rune lower case: the Kelvin sign (3 bytes) lowers to "k" (1 byte),
	// so offsets in the lowered text differ from the original's.
	s := strings.Repeat("\u212a", 400) + "Ünicode boom" + strings.Repeat("x", 400)
	got := phraseMatches(s, `"üNICODE BOOM"`)
	if len(got) != 1 || !strings.Contains(got[0], "Ünicode boom") {
		t.Fatalf("got %q", got)
	}
	if n := utf8.RuneCountInString(got[0]); n != 600 {
		t.Errorf("match has %d runes, want 600", n)
	}
	if got := phraseMatches(s, `"kkk"`); len(got) != 1 || !strings.HasPrefix(got[0], "\u212a") {
		t.Errorf("kelvin sign does not fold to k: %q", got)
	}
	// Multi-rune folds are not applied: "ß" does not match "ss".
	if got := phraseMatches("Straße", `"strasse"`); got != nil {
		t.Errorf("ß matched ss: %q", got)
	}
}

// fixtureLogs is a made-up incident replay (one _source per line). All IDs,
// names and paths in it are invented.
const fixtureLogs = "testdata/logs.ndjson"

// fixtureDoc returns the first fixture document whose message contains sub.
func fixtureDoc(t *testing.T, sub string) map[string]any {
	t.Helper()
	f, err := os.Open(fixtureLogs)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var doc map[string]any
		if err := json.Unmarshal(sc.Bytes(), &doc); err != nil {
			t.Fatalf("%s: %v", fixtureLogs, err)
		}
		if m, _ := doc["message"].(string); strings.Contains(m, sub) {
			return doc
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	t.Fatalf("no document with %q in %s", sub, fixtureLogs)
	return nil
}

// TestSnippetsFixtureDocument runs the worker's "Unhandled error" document
// (shaped like a real one) through the search tool: the reason sits in the
// middle of a 100 KB message, so only an error snippet shows it.
func TestSnippetsFixtureDocument(t *testing.T) {
	doc := fixtureDoc(t, "Unhandled error")
	if doc["@timestamp"] != "2026-11-13T02:29:30.605Z" {
		t.Fatalf("@timestamp = %v", doc["@timestamp"])
	}
	res, err := json.Marshal(map[string]any{"hits": map[string]any{
		"total": map[string]any{"value": 1}, "hits": []any{map[string]any{"_source": doc}}}})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSearcher{searchRes: string(res)}
	cs := connectInMem(t, newTestServer(upstreamConfig(), f))
	out := searchOut(t, callTool(t, cs, "search", map[string]any{
		"env": "beta", "scope": "upstream", "query": `kubernetes.deployment.name:example-worker AND "Unhandled error"`}))
	if len(out.Hits) != 1 {
		t.Fatalf("hits = %d", len(out.Hits))
	}
	hit := out.Hits[0]
	sn, _ := hit["_snippets"].(map[string]any)
	msgs, _ := sn["message"].([]any)
	found := false
	for _, m := range msgs {
		if s, _ := m.(string); strings.Contains(s, "must be less than 16,777,216 bytes") {
			found = true
		}
	}
	if !found {
		t.Fatalf("_snippets[message] lacks the reason: %v", hit["_snippets"])
	}
	if msg, _ := hit["message"].(string); strings.Contains(msg, "16,777,216") {
		t.Errorf("the reason is in the head or tail, so the fixture does not test snippets")
	}
}
