package search

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeServerCA(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(p, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestClientSearch(t *testing.T) {
	const pw = "s3cret-password"
	var gotEscaped, gotPath, gotRawQuery, gotUser, gotPass, gotMethod string
	var gotBody map[string]any
	mode := "ok"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEscaped = r.URL.EscapedPath()
		gotPath, gotRawQuery, gotMethod = r.URL.Path, r.URL.RawQuery, r.Method
		gotUser, gotPass, _ = r.BasicAuth()
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "bad":
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"type":"parse_exception","reason":"` + strings.Repeat("x", 500) + `"}}`))
		case "plain":
			w.WriteHeader(502)
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
		default:
			_, _ = w.Write([]byte(`{"hits":{"total":{"value":1}}}`))
		}
	}))
	defer srv.Close()

	c, err := NewClient(OSConfig{URL: srv.URL, Username: "reader", CAFile: writeServerCA(t, srv)}, pw, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"size": float64(5), "query": map[string]any{"match_all": map[string]any{}}}
	raw, err := c.Search(context.Background(), "eks-staging-*", in)
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != "POST" || gotPath != "/eks-staging-*/_search" || gotRawQuery != "ignore_unavailable=true" {
		t.Fatalf("request: %s %s ?%s", gotMethod, gotPath, gotRawQuery)
	}
	if gotUser != "reader" || gotPass != pw {
		t.Fatalf("auth: %q %q", gotUser, gotPass)
	}
	if !reflect.DeepEqual(gotBody, in) {
		t.Fatalf("body: %v", gotBody)
	}
	if string(raw) != `{"hits":{"total":{"value":1}}}` {
		t.Fatalf("response: %s", raw)
	}

	// field caps
	if _, err := c.FieldCaps(context.Background(), "eks-staging-*"); err != nil {
		t.Fatal(err)
	}
	if gotMethod != "GET" || gotPath != "/eks-staging-*/_field_caps" ||
		gotRawQuery != "fields=%2A&ignore_unavailable=true" && gotRawQuery != "fields=*&ignore_unavailable=true" {
		t.Fatalf("field_caps: %s %s ?%s", gotMethod, gotPath, gotRawQuery)
	}

	// index with a slash is escaped, not a path traversal
	if _, err := c.Search(context.Background(), "a/b", in); err != nil {
		t.Fatal(err)
	}
	if gotEscaped != "/a%2Fb/_search" {
		t.Fatalf("index not escaped: %s", gotEscaped)
	}

	mode = "bad"
	_, err = c.Search(context.Background(), "eks-staging-*", in)
	if err == nil || !strings.HasPrefix(err.Error(), "opensearch: 400 parse_exception: ") {
		t.Fatalf("400: %v", err)
	}
	if strings.Contains(err.Error(), pw) || len(err.Error()) > 400 {
		t.Fatalf("error leaks or too long: %v", err)
	}

	mode = "plain"
	_, err = c.Search(context.Background(), "eks-staging-*", in)
	if err == nil || !strings.HasPrefix(err.Error(), "opensearch: 502") || strings.Contains(err.Error(), "html") {
		t.Fatalf("502: %v", err)
	}
}

func TestClientTransportErrorHidesCredentials(t *testing.T) {
	const pw = "s3cret-password"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	ca := writeServerCA(t, srv)
	url := srv.URL
	srv.Close() // connection refused
	c, err := NewClient(OSConfig{URL: "https://user:" + pw + "@" + strings.TrimPrefix(url, "https://"), Username: "u", CAFile: ca}, pw, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Search(context.Background(), "idx", map[string]any{})
	if err == nil || !strings.HasPrefix(err.Error(), "opensearch: request failed") {
		t.Fatalf("err: %v", err)
	}
	if strings.Contains(err.Error(), pw) || strings.Contains(err.Error(), "user:") {
		t.Fatalf("leak: %v", err)
	}
}

func TestClientTLSRequired(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c, err := NewClient(OSConfig{URL: srv.URL, Username: "u"}, "p", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Search(context.Background(), "idx", map[string]any{}); err == nil {
		t.Fatal("untrusted certificate must fail")
	}
}

func TestNewClientBadCAFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ca.pem")
	_ = os.WriteFile(p, []byte("not pem"), 0o600)
	if _, err := NewClient(OSConfig{URL: "https://x", CAFile: p}, "p", time.Second); err == nil {
		t.Fatal("want error")
	}
	if _, err := NewClient(OSConfig{URL: "https://x", CAFile: p + ".missing"}, "p", time.Second); err == nil {
		t.Fatal("want error")
	}
}

func TestStatusErrorText(t *testing.T) {
	const pw = "s3cret-password"
	c := &Client{password: pw}
	err := c.statusError(400, []byte(`{"error":{"type":"parse_exception","reason":"bad `+pw+` `+strings.Repeat("y", 400)+`"}}`))
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 400 || se.Type != "parse_exception" {
		t.Fatalf("err = %#v", err)
	}
	want := "opensearch: 400 parse_exception: bad [redacted] " + strings.Repeat("y", 300-len("bad [redacted] "))
	if err.Error() != want || se.Reason != strings.TrimPrefix(want, "opensearch: 400 parse_exception: ") {
		t.Fatalf("text = %q", err.Error())
	}
	if got := c.statusError(502, []byte("<html>")).Error(); got != "opensearch: 502 unknown: " {
		t.Fatalf("non-JSON body: %q", got)
	}
}

// shardFailure is a realistic 400 for a highlight that fails on the shards:
// the top level names no highlighting, the root cause does.
func shardFailure(cause string) []byte {
	return []byte(`{"error":{"root_cause":[{"type":"illegal_argument_exception","reason":"` + cause + `"}],` +
		`"type":"search_phase_execution_exception","reason":"all shards failed","phase":"query","grouped":true,` +
		`"failed_shards":[{"shard":0,"index":"example-eks-staging-2026.11.13","node":"n1",` +
		`"reason":{"type":"illegal_argument_exception","reason":"` + cause + `"}}]},"status":400}`)
}

func TestStatusErrorRootCause(t *testing.T) {
	const pw = "s3cret-password"
	c := &Client{password: pw}
	err := c.statusError(400, shardFailure("The length of [message] field of [abc] doc has exceeded [1000000] - maximum allowed to be analyzed for highlighting. "+pw))
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("err = %#v", err)
	}
	if err.Error() != "opensearch: 400 search_phase_execution_exception: all shards failed" {
		t.Fatalf("text changed: %q", err.Error())
	}
	if !strings.Contains(se.RootCause, "illegal_argument_exception: The length of [message]") ||
		!strings.Contains(se.RootCause, "for highlighting") || strings.Contains(se.RootCause, pw) {
		t.Fatalf("root cause = %q", se.RootCause)
	}
	if n := len([]rune(se.RootCause)); n > 4*maxErrorReason {
		t.Errorf("root cause has %d runes", n)
	}
}

func TestStatusErrorTypeScrubbedAndCut(t *testing.T) {
	const pw = "s3cret-password"
	c := &Client{password: pw}
	err := c.statusError(400, []byte(`{"error":{"type":"x_`+pw+`_`+strings.Repeat("t", 400)+`","reason":"r"}}`))
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("err = %#v", err)
	}
	if strings.Contains(err.Error(), pw) || !strings.Contains(se.Type, "x_[redacted]_") {
		t.Fatalf("type = %q", se.Type)
	}
	if n := len([]rune(se.Type)); n != maxErrorReason {
		t.Errorf("type has %d runes, want %d", n, maxErrorReason)
	}
}
