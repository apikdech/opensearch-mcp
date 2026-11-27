package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apikdech/opensearch-mcp/mcpserve"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

var fixedNow = time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

type call struct {
	index string
	body  map[string]any
}

type fakeSearcher struct {
	calls     []call
	fieldCall []string
	searchRes string
	fieldsRes string
	err       error
	errs      []error // per Search call, before err; nil entries succeed
}

func (f *fakeSearcher) Search(_ context.Context, index string, body map[string]any) (json.RawMessage, error) {
	f.calls = append(f.calls, call{index, body})
	if n := len(f.calls) - 1; n < len(f.errs) && f.errs[n] != nil {
		return nil, f.errs[n]
	}
	if f.err != nil {
		return nil, f.err
	}
	return json.RawMessage(f.searchRes), nil
}

func (f *fakeSearcher) FieldCaps(_ context.Context, index string) (json.RawMessage, error) {
	f.fieldCall = append(f.fieldCall, index)
	if f.err != nil {
		return nil, f.err
	}
	return json.RawMessage(f.fieldsRes), nil
}

func testEnv(index, ns string, upstream ...string) EnvTarget {
	return EnvTarget{Index: index, NamespaceField: "kubernetes.namespace", TimeField: "@timestamp", Namespace: ns, Upstream: upstream}
}

func toolsConfig() *Config {
	return &Config{
		Envs: map[string]EnvTarget{
			"staging":    testEnv("example-eks-staging-*", "example-staging"),
			"beta":       testEnv("example-eks-staging-*", "example-beta"),
			"dev":        testEnv("example-eks-staging-*", "example-dev"),
			"production": testEnv("example-eks-production-*", "example-prod"),
		},
		Limits: Limits{MaxWindow: 168 * time.Hour, MaxSize: 100, MaxMessageChars: 2000,
			MaxResultBytes: 102400, SearchTimeout: 20 * time.Second, MaxBuckets: 200},
		ErrorMarkers:      append([]string(nil), defaultErrorMarkers...),
		QueryDefaultField: "message",
	}
}

// twoEnvConfig has only beta and production.
func twoEnvConfig() *Config {
	cfg := toolsConfig()
	delete(cfg.Envs, "staging")
	delete(cfg.Envs, "dev")
	return cfg
}

func connectInMem(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	return res
}

// callDefault calls the tool on env production unless args name an env.
func callDefault(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	a := map[string]any{"env": "production"}
	for k, v := range args {
		a[k] = v
	}
	return callTool(t, cs, name, a)
}

func resultText(res *mcp.CallToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

func newTestServer(cfg *Config, f Searcher) *mcp.Server {
	return NewServer(cfg, map[string]Searcher{"": f}, func() time.Time { return fixedNow }, quietLog)
}

func nsTerms(t *testing.T, body map[string]any) []string {
	t.Helper()
	return nsTermsField(t, body, "kubernetes.namespace")
}

func nsTermsField(t *testing.T, body map[string]any, field string) []string {
	t.Helper()
	filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
	terms, ok := filter[0].(map[string]any)["terms"].(map[string]any)[field].([]string)
	if !ok {
		t.Fatalf("no terms on %s: %v", field, filter[0])
	}
	return terms
}

// upstreamConfig is toolsConfig with upstream namespaces on beta and staging.
func upstreamConfig() *Config {
	cfg := toolsConfig()
	cfg.Envs["beta"] = testEnv("example-eks-staging-*", "example-beta", "beta-worker")
	cfg.Envs["staging"] = testEnv("example-eks-staging-*", "example-staging", "example-worker-staging")
	return cfg
}

const emptySearch = `{"hits":{"total":{"value":0},"hits":[]},"aggregations":{"buckets":{"buckets":[]}}}`

func TestToolsForceIndexAndNamespace(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch}
	cs := connectInMem(t, newTestServer(toolsConfig(), f))

	if res := callTool(t, cs, "search", map[string]any{"env": "production", "query": "error"}); res.IsError {
		t.Fatalf("search: %s", resultText(res))
	}
	// calls[1] is the empty-result re-count; it must be forced the same way.
	if got := nsTerms(t, f.calls[1].body); !reflect.DeepEqual(got, []string{"example-prod"}) {
		t.Errorf("re-count terms = %v", got)
	}
	if f.calls[0].index != "example-eks-production-*" {
		t.Errorf("index = %q", f.calls[0].index)
	}
	if got := nsTerms(t, f.calls[0].body); !reflect.DeepEqual(got, []string{"example-prod"}) {
		t.Errorf("terms = %v", got)
	}

	if res := callTool(t, cs, "count", map[string]any{"env": "beta"}); res.IsError {
		t.Fatalf("count: %s", resultText(res))
	}
	if f.calls[2].index != "example-eks-staging-*" {
		t.Errorf("index = %q", f.calls[2].index)
	}
	if got := nsTerms(t, f.calls[2].body); !reflect.DeepEqual(got, []string{"example-beta"}) {
		t.Errorf("terms = %v", got)
	}

	if res := callTool(t, cs, "histogram", map[string]any{"env": "dev", "interval": "1m"}); res.IsError {
		t.Fatalf("histogram: %s", resultText(res))
	}
	if got := nsTerms(t, f.calls[3].body); !reflect.DeepEqual(got, []string{"example-dev"}) {
		t.Errorf("terms = %v", got)
	}
	if f.calls[3].index != "example-eks-staging-*" {
		t.Errorf("index = %q", f.calls[3].index)
	}
}

func TestSearchRequiresEnv(t *testing.T) {
	for _, tool := range []string{"search", "count", "histogram", "fields"} {
		f := &fakeSearcher{searchRes: emptySearch, fieldsRes: `{"fields":{}}`}
		cs := connectInMem(t, newTestServer(twoEnvConfig(), f))
		args := map[string]any{}
		if tool == "histogram" {
			args["interval"] = "1m"
		}
		res := callTool(t, cs, tool, args)
		if !res.IsError || !strings.Contains(resultText(res), "env is required; envs: beta, production") {
			t.Errorf("%s: IsError=%v text=%q", tool, res.IsError, resultText(res))
		}
		if len(f.calls) != 0 || len(f.fieldCall) != 0 {
			t.Errorf("%s: OpenSearch was called", tool)
		}
	}
}

func TestSearchUnknownEnv(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch}
	cs := connectInMem(t, newTestServer(twoEnvConfig(), f))
	res := callTool(t, cs, "search", map[string]any{"env": "nope"})
	if !res.IsError || !strings.Contains(resultText(res), `unknown env "nope"; allowed envs: beta, production`) {
		t.Fatalf("IsError=%v text=%q", res.IsError, resultText(res))
	}
	if len(f.calls) != 0 {
		t.Fatal("OpenSearch was called")
	}
}

func TestSearchUsesEnvIndex(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch}
	cs := connectInMem(t, newTestServer(twoEnvConfig(), f))
	for _, env := range []string{"beta", "production"} {
		if res := callTool(t, cs, "search", map[string]any{"env": env}); res.IsError {
			t.Fatalf("%s: %s", env, resultText(res))
		}
	}
	if len(f.calls) != 2 {
		t.Fatalf("calls = %d", len(f.calls))
	}
	if f.calls[0].index != "example-eks-staging-*" || f.calls[1].index != "example-eks-production-*" {
		t.Errorf("indexes = %q, %q", f.calls[0].index, f.calls[1].index)
	}
	if got := nsTerms(t, f.calls[0].body); !reflect.DeepEqual(got, []string{"example-beta"}) {
		t.Errorf("beta terms = %v", got)
	}
	if got := nsTerms(t, f.calls[1].body); !reflect.DeepEqual(got, []string{"example-prod"}) {
		t.Errorf("production terms = %v", got)
	}
}

func TestFieldCheckPerIndex(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: capsGood}
	cs := connectInMem(t, newTestServer(twoEnvConfig(), f))
	callTool(t, cs, "count", map[string]any{"env": "beta"})
	callTool(t, cs, "count", map[string]any{"env": "production"})
	callTool(t, cs, "count", map[string]any{"env": "beta"}) // cached
	want := []string{"example-eks-staging-*", "example-eks-production-*"}
	if !reflect.DeepEqual(f.fieldCall, want) {
		t.Errorf("field caps calls = %v, want %v", f.fieldCall, want)
	}
}

func TestFieldsRequiresEnv(t *testing.T) {
	f := &fakeSearcher{fieldsRes: `{"fields":{}}`}
	cs := connectInMem(t, newTestServer(twoEnvConfig(), f))
	if res := callTool(t, cs, "fields", nil); !res.IsError || !strings.Contains(resultText(res), "env is required") {
		t.Fatalf("no env: IsError=%v text=%q", res.IsError, resultText(res))
	}
	if len(f.fieldCall) != 0 {
		t.Fatalf("field caps called without env: %v", f.fieldCall)
	}
	if res := callTool(t, cs, "fields", map[string]any{"env": "production"}); res.IsError {
		t.Fatalf("fields: %s", resultText(res))
	}
	for _, idx := range f.fieldCall {
		if idx != "example-eks-production-*" {
			t.Errorf("field caps on %q", idx)
		}
	}
	if len(f.fieldCall) == 0 {
		t.Error("no field caps call")
	}
}

func TestToolsRejectBadInput(t *testing.T) {
	cases := []struct {
		name string
		tool string
		args map[string]any
		want string
	}{
		{"window too long", "search", map[string]any{"from": "now-200h"}, "longer than"},
		{"size too big", "search", map[string]any{"size": 101}, "size 101"},
		{"too many buckets", "histogram", map[string]any{"interval": "1s", "from": "now-24h"}, "buckets"},
		{"bad interval", "histogram", map[string]any{"interval": "1m; drop"}, "interval"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeSearcher{searchRes: emptySearch}
			cs := connectInMem(t, newTestServer(toolsConfig(), f))
			res := callDefault(t, cs, c.tool, c.args)
			if !res.IsError || !strings.Contains(resultText(res), c.want) {
				t.Fatalf("IsError=%v text=%q, want error containing %q", res.IsError, resultText(res), c.want)
			}
			if len(f.calls) != 0 || len(f.fieldCall) != 0 {
				t.Fatalf("OpenSearch was called: %v %v", f.calls, f.fieldCall)
			}
		})
	}
}

func hitsJSON(total int, msgs []string) string {
	var hs []string
	for _, m := range msgs {
		hs = append(hs, fmt.Sprintf(`{"_source":{"@timestamp":"2026-11-13T11:00:00Z","kubernetes":{"namespace":"example-prod"},"message":%q}}`, m))
	}
	return fmt.Sprintf(`{"hits":{"total":{"value":%d},"hits":[%s]}}`, total, strings.Join(hs, ","))
}

func TestSearchTruncation(t *testing.T) {
	t.Run("long message", func(t *testing.T) {
		f := &fakeSearcher{searchRes: hitsJSON(1, []string{strings.Repeat("h", 1500) + strings.Repeat("x", 3000) + strings.Repeat("t", 500)})}
		cs := connectInMem(t, newTestServer(toolsConfig(), f))
		res := callDefault(t, cs, "search", nil)
		var out searchOutput
		if err := json.Unmarshal([]byte(resultText(res)), &out); err != nil {
			t.Fatal(err)
		}
		want := strings.Repeat("h", 1500) + "…[3000 chars cut]…" + strings.Repeat("t", 500)
		if out.Total != 1 || len(out.Hits) != 1 || out.Hits[0]["message"] != want {
			t.Fatalf("got %+v", out)
		}
		if out.Hits[0]["kubernetes.namespace"] != "example-prod" {
			t.Errorf("nested field not flattened: %v", out.Hits[0])
		}
	})
	t.Run("result cap", func(t *testing.T) {
		msgs := make([]string, 100)
		for i := range msgs {
			msgs[i] = strings.Repeat("y", 2048)
		}
		cfg := toolsConfig()
		cfg.Limits.MaxResultBytes = 10240
		f := &fakeSearcher{searchRes: hitsJSON(100, msgs)}
		cs := connectInMem(t, newTestServer(cfg, f))
		res := callDefault(t, cs, "search", map[string]any{"size": 100})
		var out searchOutput
		if err := json.Unmarshal([]byte(resultText(res)), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Hits) == 0 || len(out.Hits) >= 100 {
			t.Fatalf("hits = %d", len(out.Hits))
		}
		if want := fmt.Sprintf("%d more hits not shown", 100-len(out.Hits)); out.Note != want || !out.Truncated {
			t.Errorf("note = %q truncated = %v", out.Note, out.Truncated)
		}
		if n := len(resultText(res)); n > 10240 {
			t.Errorf("result is %d bytes, cap 10240", n)
		}
	})
}

func TestFieldsTool(t *testing.T) {
	cfg := toolsConfig()
	var fs []string
	for i := 0; i < 600; i++ {
		fs = append(fs, fmt.Sprintf(`"f%03d":{"keyword":{"type":"keyword"}}`, i))
	}
	f := &fakeSearcher{fieldsRes: `{"fields":{"message":{"text":{"type":"text"}},"_id":{"_id":{"type":"_id"}},"@timestamp":{"date":{"type":"date"}},` + strings.Join(fs, ",") + `}}`}
	cs := connectInMem(t, newTestServer(cfg, f))
	res := callDefault(t, cs, "fields", nil)
	var out fieldsOutput
	if err := json.Unmarshal([]byte(resultText(res)), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Fields) != 500 || !out.Truncated {
		t.Fatalf("len = %d truncated = %v", len(out.Fields), out.Truncated)
	}
	if out.Fields[0] != "@timestamp: date" || out.Fields[1] != "f000: keyword" {
		t.Errorf("order: %v", out.Fields[:3])
	}
	for _, x := range out.Fields {
		if strings.HasPrefix(x, "_") {
			t.Errorf("underscore field kept: %s", x)
		}
	}
	// one call for the field check, one for the tool itself
	if len(f.fieldCall) != 2 || f.fieldCall[0] != "example-eks-production-*" {
		t.Errorf("field caps calls: %v", f.fieldCall)
	}
}

func TestSearcherErrorIsToolError(t *testing.T) {
	f := &fakeSearcher{err: errors.New("opensearch 429: too many requests")}
	cs := connectInMem(t, newTestServer(toolsConfig(), f))
	for _, tool := range []string{"search", "count", "fields"} {
		res := callDefault(t, cs, tool, nil)
		if !res.IsError || !strings.Contains(resultText(res), "too many requests") {
			t.Errorf("%s: IsError=%v text=%q", tool, res.IsError, resultText(res))
		}
	}
}

func TestServeEndToEnd(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	f := &fakeSearcher{searchRes: hitsJSON(1, []string{"boom"})}
	ts := httptest.NewServer(mcpserve.NewHTTPHandler(newTestServer(toolsConfig(), f), token, quietLog))
	defer ts.Close()

	hc := &http.Client{Transport: headerRT{"Authorization": "Bearer " + token}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil).
		Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: hc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "search", Arguments: map[string]any{"env": "beta", "query": "boom"}})
	if err != nil || res.IsError {
		t.Fatalf("search: %v %v", err, res)
	}
	if f.calls[0].index != "example-eks-staging-*" {
		t.Errorf("index = %q", f.calls[0].index)
	}

	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name != "search" {
			continue
		}
		for _, env := range []string{"production", "beta", "dev", "staging"} {
			if !strings.Contains(tl.Description, env) {
				t.Errorf("description lacks env %s: %q", env, tl.Description)
			}
		}
	}
}

type headerRT map[string]string

func (h headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestSearchScopeFilter(t *testing.T) {
	ok := []struct {
		tool  string
		args  map[string]any
		terms []string
	}{
		{"search", map[string]any{"env": "beta", "scope": "upstream", "query": "req-1"}, []string{"beta-worker"}},
		{"search", map[string]any{"env": "beta"}, []string{"beta-worker", "example-beta"}},
		{"search", map[string]any{"env": "beta", "scope": "app"}, []string{"example-beta"}},
		{"count", map[string]any{"env": "beta", "scope": "upstream"}, []string{"beta-worker"}},
		{"histogram", map[string]any{"env": "staging", "scope": "upstream", "interval": "1m"}, []string{"example-worker-staging"}},
		{"count", map[string]any{"env": "dev", "scope": "app"}, []string{"example-dev"}},
	}
	for _, c := range ok {
		f := &fakeSearcher{searchRes: emptySearch}
		cs := connectInMem(t, newTestServer(upstreamConfig(), f))
		if res := callDefault(t, cs, c.tool, c.args); res.IsError {
			t.Fatalf("%s %v: %s", c.tool, c.args, resultText(res))
		}
		want := 1
		if c.args["query"] != nil {
			want = 2 // plus the empty-result re-count
		}
		if len(f.calls) != want || f.calls[0].index != "example-eks-staging-*" {
			t.Fatalf("%s %v: calls %v", c.tool, c.args, f.calls)
		}
		for i := range f.calls {
			if got := nsTerms(t, f.calls[i].body); !reflect.DeepEqual(got, c.terms) {
				t.Errorf("%s %v: call %d terms = %v, want %v", c.tool, c.args, i, got, c.terms)
			}
		}
	}

	rejected := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"search", map[string]any{"env": "dev", "scope": "upstream"}, "has no upstream namespaces"},
		{"count", map[string]any{"env": "dev", "scope": "upstream"}, "has no upstream namespaces"},
		{"histogram", map[string]any{"env": "dev", "scope": "upstream", "interval": "1m"}, "has no upstream namespaces"},
		{"search", map[string]any{"scope": "beta-worker"}, "all, app, upstream"},
		{"fields", map[string]any{"scope": "everything"}, "all, app, upstream"},
		{"fields", map[string]any{"env": "dev", "scope": "upstream"}, "has no upstream namespaces"},
	}
	for _, c := range rejected {
		f := &fakeSearcher{searchRes: emptySearch, fieldsRes: `{"fields":{}}`}
		cs := connectInMem(t, newTestServer(upstreamConfig(), f))
		res := callDefault(t, cs, c.tool, c.args)
		if !res.IsError || !strings.Contains(resultText(res), c.want) {
			t.Errorf("%s %v: IsError=%v text=%q, want %q", c.tool, c.args, res.IsError, resultText(res), c.want)
		}
		if len(f.calls) != 0 || len(f.fieldCall) != 0 {
			t.Errorf("%s %v: OpenSearch was called: %v %v", c.tool, c.args, f.calls, f.fieldCall)
		}
	}

	// fields accepts a valid scope and still reads the env index.
	f := &fakeSearcher{fieldsRes: `{"fields":{}}`}
	cs := connectInMem(t, newTestServer(upstreamConfig(), f))
	if res := callDefault(t, cs, "fields", map[string]any{"env": "beta", "scope": "upstream"}); res.IsError {
		t.Fatalf("fields: %s", resultText(res))
	}
	if !reflect.DeepEqual(f.fieldCall, []string{"example-eks-staging-*", "example-eks-staging-*"}) {
		t.Errorf("field caps calls: %v", f.fieldCall)
	}
}

func TestToolsUseEnvFields(t *testing.T) {
	cfg := upstreamConfig()
	beta := cfg.Envs["beta"]
	beta.NamespaceField, beta.TimeField = "kubernetes.namespace.keyword", "ts"
	cfg.Envs["beta"] = beta
	f := &fakeSearcher{searchRes: emptySearch}
	cs := connectInMem(t, newTestServer(cfg, f))
	if res := callDefault(t, cs, "search", map[string]any{"env": "beta", "scope": "app"}); res.IsError {
		t.Fatalf("search: %s", resultText(res))
	}
	body := f.calls[0].body
	if got := nsTermsField(t, body, "kubernetes.namespace.keyword"); !reflect.DeepEqual(got, []string{"example-beta"}) {
		t.Errorf("terms = %v", got)
	}
	filter := body["query"].(map[string]any)["bool"].(map[string]any)["filter"].([]any)
	if _, ok := filter[1].(map[string]any)["range"].(map[string]any)["ts"]; !ok {
		t.Errorf("range not on env time field: %v", filter[1])
	}
	if !reflect.DeepEqual(body["sort"], []any{map[string]any{"ts": map[string]any{"order": "desc"}}}) {
		t.Errorf("sort = %v", body["sort"])
	}
	// The default _source names the stored field, not its keyword sub-field.
	if !reflect.DeepEqual(body["_source"], []string{"ts", "kubernetes.namespace", "message"}) {
		t.Errorf("_source = %v", body["_source"])
	}
}

func TestInstructionsListUpstream(t *testing.T) {
	cfg := upstreamConfig()
	cs := connectInMem(t, newTestServer(cfg, &fakeSearcher{}))
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, tl := range tools.Tools {
		if tl.Name != "search" && tl.Name != "count" && tl.Name != "histogram" {
			continue
		}
		seen++
		for _, want := range []string{
			"beta (example-beta; upstream beta-worker; index example-eks-staging-*)",
			"dev (example-dev; index example-eks-staging-*)",
			"staging (example-staging; upstream example-worker-staging; index example-eks-staging-*)",
			"scope",
		} {
			if !strings.Contains(tl.Description, want) {
				t.Errorf("%s description lacks %q: %q", tl.Name, want, tl.Description)
			}
		}
		raw, _ := json.Marshal(tl.InputSchema)
		if !strings.Contains(string(raw), `"scope"`) {
			t.Errorf("%s input schema has no scope: %s", tl.Name, raw)
		}
		if !strings.Contains(string(raw), "environment (required); one of the envs listed in the description") {
			t.Errorf("%s input schema env text: %s", tl.Name, raw)
		}
	}
	if seen != 3 {
		t.Fatalf("saw %d tools", seen)
	}
}

func searchOut(t *testing.T, res *mcp.CallToolResult) searchOutput {
	t.Helper()
	if res.IsError {
		t.Fatalf("search: %s", resultText(res))
	}
	var out searchOutput
	if err := json.Unmarshal([]byte(resultText(res)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// unhandledErrorDoc rebuilds the shape of a real worker "Unhandled error"
// document: a 600-character head, a 40 KB traceback, the Prefect 422 with its
// reason about 300 characters later, and 60 KB of base64-like tail.
func unhandledErrorDoc() string {
	head := `{"timestamp": "2026-11-13T02:27:05+0000", "name": "example_worker.core.error_handling", "level": "ERROR", "message": "Unhandled error: POST /v1/runnables/run "`
	head += filler(600 - len(head))
	var tb strings.Builder
	tb.WriteString("Traceback (most recent call last):\n")
	for tb.Len() < 40000 {
		tb.WriteString(`  File "/srv/worker/example_worker/services/flow.py", line 88, in create_flow_run` + "\n    response.raise_for_status()\n")
	}
	prefect := `PrefectHTTPStatusError: Client error '422 Unprocessable Entity' for url 'http://prefect-server/api/deployments/name/create_flow_run'` +
		`\nResponse: {'exception_message': 'Invalid request received.', 'exception_detail': [{'type': 'value_error', 'loc': ['body', 'parameters'], `
	reason := `'msg': 'Value error, Flow run parameters must be less than 16,777,216 bytes when serialized (got 18,672,957 bytes).'`
	pad := filler(300 - len(prefect) + strings.Index(prefect, "Error:"))
	tail := strings.Repeat("QUJDRGVGZ0hpSktsTW5PcFFyU3RVdld4WXo5ODc2NTQzMjEw", 60000/48+1)
	return head + tb.String() + prefect + pad + reason + "}]}" + tail
}

func TestSnippetsRealDocument(t *testing.T) {
	f := &fakeSearcher{searchRes: hitsJSON(1, []string{unhandledErrorDoc()})}
	cs := connectInMem(t, newTestServer(toolsConfig(), f))
	out := searchOut(t, callDefault(t, cs, "search", map[string]any{"query": `"Unhandled error"`}))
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
	msg, _ := hit["message"].(string)
	if !strings.Contains(msg, " chars cut]…") || !strings.HasPrefix(msg, `{"timestamp": "2026-11-13T02:27:05+0000"`) {
		t.Errorf("message not cut to head and tail: %.200q", msg)
	}
	matches, _ := hit["_matches"].([]any)
	if len(matches) != 1 || !strings.Contains(matches[0].(string), "Unhandled error") {
		t.Errorf("_matches = %v", hit["_matches"])
	}
}

func TestSearchHighlightRequested(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch}
	cs := connectInMem(t, newTestServer(toolsConfig(), f))
	searchOut(t, callDefault(t, cs, "search", map[string]any{"query": "boom"}))
	raw, _ := json.Marshal(f.calls[0].body["highlight"])
	var hl map[string]any
	_ = json.Unmarshal(raw, &hl)
	want := map[string]any{
		"pre_tags":  []any{"«"},
		"post_tags": []any{"»"},
		"fields": map[string]any{"message": map[string]any{
			"fragment_size": float64(300), "number_of_fragments": float64(3)}},
	}
	if !reflect.DeepEqual(hl, want) {
		t.Fatalf("highlight = %s", raw)
	}
	if strings.Contains(string(raw), "max_analyzer_offset") {
		t.Errorf("max_analyzer_offset set: %s", raw)
	}

	searchOut(t, callDefault(t, cs, "search", nil))
	if _, ok := f.calls[len(f.calls)-1].body["highlight"]; ok {
		t.Errorf("highlight requested without query text")
	}
}

func TestSearchHighlightToMatches(t *testing.T) {
	t.Run("fragments", func(t *testing.T) {
		res := `{"hits":{"total":{"value":1},"hits":[{"_source":{"message":"a «boom» here"},"highlight":{"message":["a «boom» here","second «boom»"]}}]}}`
		f := &fakeSearcher{searchRes: res}
		cs := connectInMem(t, newTestServer(toolsConfig(), f))
		out := searchOut(t, callDefault(t, cs, "search", map[string]any{"query": `"here"`}))
		want := []any{"a «boom» here", "second «boom»"}
		if !reflect.DeepEqual(out.Hits[0]["_matches"], want) {
			t.Fatalf("_matches = %v", out.Hits[0]["_matches"])
		}
		if _, ok := out.Hits[0]["_snippets"]; ok {
			t.Errorf("_snippets on a short hit: %v", out.Hits[0])
		}
	})
	t.Run("fallback in a 50 KB field", func(t *testing.T) {
		long := filler(25000) + "the request req-42 failed" + filler(25000)
		res := fmt.Sprintf(`{"hits":{"total":{"value":1},"hits":[{"_source":{"message":"short","detail":%q}}]}}`, long)
		f := &fakeSearcher{searchRes: res}
		cs := connectInMem(t, newTestServer(toolsConfig(), f))
		out := searchOut(t, callDefault(t, cs, "search", map[string]any{"query": `"REQ-42 failed"`}))
		m, _ := out.Hits[0]["_matches"].([]any)
		if len(m) != 1 || !strings.Contains(m[0].(string), "req-42 failed") {
			t.Fatalf("_matches = %v", out.Hits[0]["_matches"])
		}
	})
	t.Run("no phrase no match", func(t *testing.T) {
		f := &fakeSearcher{searchRes: hitsJSON(1, []string{"boom"})}
		cs := connectInMem(t, newTestServer(toolsConfig(), f))
		out := searchOut(t, callDefault(t, cs, "search", map[string]any{"query": "boom"}))
		if _, ok := out.Hits[0]["_matches"]; ok {
			t.Errorf("_matches without fragments or phrases: %v", out.Hits[0])
		}
	})
}

func TestSearchRetriesWithoutHighlight(t *testing.T) {
	f := &fakeSearcher{
		searchRes: hitsJSON(1, []string{"boom"}),
		errs: []error{&StatusError{Status: 400, Type: "illegal_argument_exception",
			Reason: "The length of [message] field has exceeded the limit for Highlighting"}},
	}
	cs := connectInMem(t, newTestServer(toolsConfig(), f))
	out := searchOut(t, callDefault(t, cs, "search", map[string]any{"query": `"boom"`}))
	if len(f.calls) != 2 {
		t.Fatalf("calls = %d", len(f.calls))
	}
	if _, ok := f.calls[0].body["highlight"]; !ok {
		t.Errorf("first call without highlight")
	}
	if _, ok := f.calls[1].body["highlight"]; ok {
		t.Errorf("retry still has highlight")
	}
	if out.Total != 1 || len(out.Hits) != 1 {
		t.Fatalf("out = %+v", out)
	}
	if m, _ := out.Hits[0]["_matches"].([]any); len(m) != 1 || m[0] != "boom" {
		t.Errorf("fallback matches after retry: %v", out.Hits[0]["_matches"])
	}
}

func TestSearchOther400NoRetry(t *testing.T) {
	for _, err := range []error{
		&StatusError{Status: 400, Type: "parse_exception", Reason: "Cannot parse 'a AND'"},
		&StatusError{Status: 500, Type: "highlight_exception", Reason: "highlight failed"},
		errors.New("opensearch: request failed: highlight"),
	} {
		f := &fakeSearcher{searchRes: hitsJSON(1, []string{"boom"}), errs: []error{err}}
		cs := connectInMem(t, newTestServer(toolsConfig(), f))
		res := callDefault(t, cs, "search", map[string]any{"query": "boom"})
		if !res.IsError || !strings.Contains(resultText(res), err.Error()) {
			t.Errorf("%v: IsError=%v text=%q", err, res.IsError, resultText(res))
		}
		if len(f.calls) != 1 {
			t.Errorf("%v: calls = %d", err, len(f.calls))
		}
	}
	// No highlight requested (no text): a highlight 400 is not retried.
	f := &fakeSearcher{errs: []error{&StatusError{Status: 400, Type: "x", Reason: "highlight"}}}
	cs := connectInMem(t, newTestServer(toolsConfig(), f))
	if res := callDefault(t, cs, "search", nil); !res.IsError || len(f.calls) != 1 {
		t.Errorf("no-text search: IsError=%v calls=%d", res.IsError, len(f.calls))
	}
}

func TestSearchRetryOnShardHighlightFailure(t *testing.T) {
	c := &Client{}
	cases := []struct {
		cause string
		calls int
	}{
		{"The length of [message] field of [abc] doc has exceeded [1000000] - maximum allowed to be analyzed for highlighting.", 2},
		{"Failed to parse query [a AND]", 1},
	}
	for _, tc := range cases {
		f := &fakeSearcher{searchRes: hitsJSON(1, []string{"boom"}), errs: []error{c.statusError(400, shardFailure(tc.cause))}}
		cs := connectInMem(t, newTestServer(toolsConfig(), f))
		res := callDefault(t, cs, "search", map[string]any{"query": "boom"})
		if len(f.calls) != tc.calls {
			t.Errorf("%q: calls = %d, want %d", tc.cause, len(f.calls), tc.calls)
		}
		if tc.calls == 2 && res.IsError || tc.calls == 1 && !strings.Contains(resultText(res), "all shards failed") {
			t.Errorf("%q: IsError=%v text=%q", tc.cause, res.IsError, resultText(res))
		}
	}
}

const (
	capsGood = `{"fields":{"kubernetes.namespace.keyword":{"keyword":{"type":"keyword"}},` +
		`"kubernetes.namespace":{"text":{"type":"text"}},"@timestamp":{"date":{"type":"date"}},"message":{"text":{"type":"text"}}}}`
	capsTextNS = `{"fields":{"kubernetes.namespace.keyword":{"text":{"type":"text"}},` +
		`"kubernetes.namespace":{"text":{"type":"text"}},"@timestamp":{"date":{"type":"date"}},"message":{"text":{"type":"text"}}}}`
	nsWarning = "kubernetes.namespace.keyword is not a keyword field in example-eks-production-*; namespace filtering will not match"
)

func fieldCheckConfig() *Config {
	cfg := toolsConfig()
	prod := cfg.Envs["production"]
	prod.NamespaceField = "kubernetes.namespace.keyword"
	cfg.Envs["production"] = prod
	return cfg
}

func TestFieldCheckTextNamespace(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: capsTextNS}
	cs := connectInMem(t, newTestServer(fieldCheckConfig(), f))
	for _, tool := range []string{"search", "count", "histogram", "fields"} {
		var args map[string]any
		if tool == "histogram" {
			args = map[string]any{"interval": "1m"}
		}
		res := callDefault(t, cs, tool, args)
		var out struct{ Warning string }
		if err := json.Unmarshal([]byte(resultText(res)), &out); err != nil {
			t.Fatalf("%s: %v: %s", tool, err, resultText(res))
		}
		if out.Warning != nsWarning {
			t.Errorf("%s: warning = %q", tool, out.Warning)
		}
	}
}

func TestFieldCheckKeywordOK(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: capsGood}
	cs := connectInMem(t, newTestServer(fieldCheckConfig(), f))
	if out := searchOut(t, callDefault(t, cs, "search", nil)); out.Warning != "" {
		t.Errorf("warning = %q", out.Warning)
	}
}

// Two envs on one index with different field names do not share warnings.
func TestFieldCheckKeyedByFields(t *testing.T) {
	cfg := toolsConfig()
	beta := cfg.Envs["beta"]
	beta.NamespaceField = "kubernetes.namespace.keyword"
	cfg.Envs["beta"] = beta // dev keeps kubernetes.namespace, a text field
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: capsGood}
	cs := connectInMem(t, newTestServer(cfg, f))
	dev := searchOut(t, callTool(t, cs, "search", map[string]any{"env": "dev"})).Warning
	if !strings.Contains(dev, "kubernetes.namespace is not a keyword field") {
		t.Errorf("dev warning = %q", dev)
	}
	if got := searchOut(t, callTool(t, cs, "search", map[string]any{"env": "beta"})).Warning; got != "" {
		t.Errorf("beta warning = %q, want none", got)
	}
}

func TestFieldCheckMultiTypeAndTimeField(t *testing.T) {
	caps := `{"fields":{"kubernetes.namespace.keyword":{"keyword":{"type":"keyword"},"text":{"type":"text"}},` +
		`"kubernetes.namespace":{"text":{}},"@timestamp":{"long":{}},"message":{"text":{}}}}`
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: caps}
	cs := connectInMem(t, newTestServer(fieldCheckConfig(), f))
	got := searchOut(t, callDefault(t, cs, "search", nil)).Warning
	want := nsWarning + "; @timestamp is not a date field in example-eks-production-*; time filtering will not match"
	if got != want {
		t.Errorf("warning = %q", got)
	}
}

func TestFieldCheckCachedAndRefreshed(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: capsGood}
	now := fixedNow
	srv := NewServer(fieldCheckConfig(), map[string]Searcher{"": f}, func() time.Time { return now }, quietLog)
	cs := connectInMem(t, srv)
	callDefault(t, cs, "count", nil)
	now = now.Add(5 * time.Minute)
	callDefault(t, cs, "count", nil)
	if len(f.fieldCall) != 1 {
		t.Fatalf("caps calls after 5 min = %d", len(f.fieldCall))
	}
	now = now.Add(6 * time.Minute)
	callDefault(t, cs, "count", nil)
	if len(f.fieldCall) != 2 {
		t.Errorf("caps calls after 11 min = %d", len(f.fieldCall))
	}
}

func TestFieldCheckErrorRetries(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: ""}
	cs := connectInMem(t, newTestServer(fieldCheckConfig(), f))
	out := searchOut(t, callDefault(t, cs, "search", nil))
	if out.Warning != "" {
		t.Errorf("warning = %q", out.Warning)
	}
	searchOut(t, callDefault(t, cs, "search", nil))
	if len(f.fieldCall) != 2 {
		t.Errorf("caps calls = %d, want a retry", len(f.fieldCall))
	}
}

// A default field that the index lacks is left out of _source without a
// warning: default_fields is shared by all envs, so on another cluster a
// missing field is expected, and a warning only costs the agent steps.
func TestFieldCheckMissingDefaultDropped(t *testing.T) {
	caps := `{"fields":{"kubernetes.namespace.keyword":{"keyword":{}},"@timestamp":{"date":{}}}}`
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: caps}
	cs := connectInMem(t, newTestServer(fieldCheckConfig(), f))
	if got := searchOut(t, callDefault(t, cs, "search", nil)).Warning; got != "" {
		t.Errorf("search warning = %q", got)
	}
	if got := f.calls[0].body["_source"]; !reflect.DeepEqual(got, []string{"@timestamp"}) {
		t.Errorf("_source = %v, want only the fields in the index", got)
	}
	// Fields the agent names are sent as given.
	f.calls = nil
	searchOut(t, callDefault(t, cs, "search", map[string]any{"fields": []string{"message", "level"}}))
	if got := f.calls[0].body["_source"]; !reflect.DeepEqual(got, []string{"message", "level"}) {
		t.Errorf("named _source = %v", got)
	}
	var c countOutput
	if err := json.Unmarshal([]byte(resultText(callDefault(t, cs, "count", nil))), &c); err != nil {
		t.Fatal(err)
	}
	if c.Warning != "" {
		t.Errorf("count warning = %q", c.Warning)
	}
}

func TestEmptyResultNote(t *testing.T) {
	const note = "no logs at all for example-beta in this window"
	args := map[string]any{"env": "beta", "scope": "app", "query": "boom"}

	// 0 then 0: note, and the re-count has the same filters and no text.
	f := &fakeSearcher{searchRes: emptySearch}
	cs := connectInMem(t, newTestServer(toolsConfig(), f))
	if out := searchOut(t, callDefault(t, cs, "search", args)); out.Note != note {
		t.Errorf("search note = %q", out.Note)
	}
	if len(f.calls) != 2 {
		t.Fatalf("calls = %d", len(f.calls))
	}
	filter := func(i int) any { return f.calls[i].body["query"].(map[string]any)["bool"].(map[string]any)["filter"] }
	for i := 0; i < 2; i++ {
		if got := nsTermsField(t, f.calls[i].body, "kubernetes.namespace"); !reflect.DeepEqual(got, []string{"example-beta"}) {
			t.Errorf("call %d terms = %v", i, got)
		}
	}
	if !reflect.DeepEqual(filter(0), filter(1)) {
		t.Errorf("filters differ: %v vs %v", filter(0), filter(1))
	}
	if _, ok := f.calls[1].body["query"].(map[string]any)["bool"].(map[string]any)["must"].([]any)[0].(map[string]any)["match_all"]; !ok {
		t.Errorf("re-count has text: %v", f.calls[1].body)
	}
	var c countOutput
	if err := json.Unmarshal([]byte(resultText(callDefault(t, cs, "count", args))), &c); err != nil {
		t.Fatal(err)
	}
	if c.Note != note {
		t.Errorf("count note = %q", c.Note)
	}

	// 0 then 5: no note.
	g := &countSwitch{fakeSearcher: &fakeSearcher{}}
	cs = connectInMem(t, newTestServer(toolsConfig(), g))
	if out := searchOut(t, callDefault(t, cs, "search", args)); out.Note != "" {
		t.Errorf("note with logs present = %q", out.Note)
	}
	if len(g.calls) != 2 {
		t.Errorf("calls = %d", len(g.calls))
	}

	// no text: no extra count.
	f = &fakeSearcher{searchRes: emptySearch}
	cs = connectInMem(t, newTestServer(toolsConfig(), f))
	if out := searchOut(t, callDefault(t, cs, "search", map[string]any{"env": "beta"})); out.Note != "" {
		t.Errorf("note = %q", out.Note)
	}
	if len(f.calls) != 1 {
		t.Errorf("calls = %d, want 1", len(f.calls))
	}
}

// countSwitch answers the first Search with no hits and later ones with 5.
type countSwitch struct{ *fakeSearcher }

func (c *countSwitch) Search(ctx context.Context, index string, body map[string]any) (json.RawMessage, error) {
	first := len(c.calls) == 0
	if _, err := c.fakeSearcher.Search(ctx, index, body); err != nil {
		return nil, err
	}
	if first {
		return json.RawMessage(emptySearch), nil
	}
	return json.RawMessage(`{"hits":{"total":{"value":5},"hits":[]}}`), nil
}

func TestFieldCheckCountFirstThenSearch(t *testing.T) {
	caps := `{"fields":{"kubernetes.namespace.keyword":{"keyword":{}},"@timestamp":{"date":{}}}}`
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: caps}
	cs := connectInMem(t, newTestServer(fieldCheckConfig(), f))
	callDefault(t, cs, "count", nil)
	searchOut(t, callDefault(t, cs, "search", nil))
	if got := f.calls[len(f.calls)-1].body["_source"]; slices.Contains(got.([]string), "message") {
		t.Errorf("_source = %v: the check from count was not used", got)
	}
	if len(f.fieldCall) != 1 {
		t.Errorf("caps calls = %d", len(f.fieldCall))
	}
}

func TestFieldCheckMissingTimeField(t *testing.T) {
	caps := `{"fields":{"kubernetes.namespace.keyword":{"keyword":{}},"kubernetes.namespace":{"text":{}},"message":{"text":{}}}}`
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: caps}
	cs := connectInMem(t, newTestServer(fieldCheckConfig(), f))
	got := searchOut(t, callDefault(t, cs, "search", nil)).Warning
	want := "@timestamp is not a date field in example-eks-production-*; time filtering will not match"
	if !strings.HasPrefix(got, want) || strings.Contains(got, "keyword field") {
		t.Errorf("warning = %q", got)
	}
}

func TestFieldCheckNoIndex(t *testing.T) {
	// A pattern that matches no index: OpenSearch answers with empty indices
	// and fields. One warning for every tool, no field warnings.
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: `{"indices":[],"fields":{}}`}
	cs := connectInMem(t, newTestServer(fieldCheckConfig(), f))
	const want = "example-eks-production-* matches no index; every search will return 0 hits"
	for _, tool := range []string{"search", "count", "histogram", "fields"} {
		var args map[string]any
		if tool == "histogram" {
			args = map[string]any{"interval": "1m"}
		}
		var out struct{ Warning string }
		if err := json.Unmarshal([]byte(resultText(callDefault(t, cs, tool, args))), &out); err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		if out.Warning != want {
			t.Errorf("%s: warning = %q", tool, out.Warning)
		}
	}
}

func TestFieldCheckIndicesPresent(t *testing.T) {
	caps := `{"indices":["example-eks-production-2026.11.13"],` + capsGood[1:]
	f := &fakeSearcher{searchRes: emptySearch, fieldsRes: caps}
	cs := connectInMem(t, newTestServer(fieldCheckConfig(), f))
	if out := searchOut(t, callDefault(t, cs, "search", nil)); out.Warning != "" {
		t.Errorf("warning = %q", out.Warning)
	}
}

func TestSnippetsListFieldCapped(t *testing.T) {
	// Two cut strings in one list field, three far-apart markers each: at
	// most 3 snippets for the key in total, the first string's first.
	long := func(tag string) string {
		var b strings.Builder
		b.WriteString(filler(3000))
		for i := 0; i < 3; i++ {
			b.WriteString("Error: " + tag + string(rune('0'+i)) + filler(2000))
		}
		b.WriteString(filler(1000))
		return b.String()
	}
	flat := map[string]any{"message": []any{long("a"), long("b")}}
	shapeHit(flat, nil, nil, 2000, defaultErrorMarkers)
	sn := flat["_snippets"].(map[string][]string)["message"]
	if len(sn) != 3 {
		t.Fatalf("got %d snippets", len(sn))
	}
	for i, s := range sn {
		if want := "Error: a" + string(rune('0'+i)); !strings.Contains(s, want) {
			t.Errorf("snippet %d lacks %q", i, want)
		}
	}
}

func TestFieldsDescriptionListsUpstream(t *testing.T) {
	cs := connectInMem(t, newTestServer(upstreamConfig(), &fakeSearcher{}))
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name != "fields" {
			continue
		}
		for _, want := range []string{
			"beta (example-beta; upstream beta-worker; index example-eks-staging-*), dev (example-dev; index example-eks-staging-*)",
			"staging (example-staging; upstream example-worker-staging; index example-eks-staging-*)",
		} {
			if !strings.Contains(tl.Description, want) {
				t.Errorf("fields description lacks %q: %q", want, tl.Description)
			}
		}
		return
	}
	t.Fatal("no fields tool")
}

const shardFailedSearch = `{"_shards":{"total":15,"successful":14,"failed":1,"failures":[{"shard":0,"index":"example-eks-staging-2026.11.18","reason":{"type":"query_shard_exception","reason":"failed to create query: field expansion for [*] matches too many fields, limit: 1024, got: 1205"}}]},"hits":{"total":{"value":0},"hits":[]},"aggregations":{"buckets":{"buckets":[]}}}`

// A partial shard failure comes back as HTTP 200 with fewer hits. The agent must
// see it as a warning, not as "no matching logs".
func TestShardFailuresBecomeWarning(t *testing.T) {
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"search", map[string]any{"env": "beta", "query": `"boom"`}},
		{"count", map[string]any{"env": "beta", "query": `"boom"`}},
		{"histogram", map[string]any{"env": "beta", "query": `"boom"`, "interval": "1h"}},
	} {
		f := &fakeSearcher{searchRes: shardFailedSearch}
		cs := connectInMem(t, newTestServer(toolsConfig(), f))
		res := callTool(t, cs, tc.tool, tc.args)
		if res.IsError {
			t.Fatalf("%s: %s", tc.tool, resultText(res))
		}
		txt := resultText(res)
		if !strings.Contains(txt, "1 of 15 shards failed") || !strings.Contains(txt, "matches too many fields") {
			t.Errorf("%s: no shard warning in %s", tc.tool, txt)
		}
	}
}

func TestSearchSendsDefaultField(t *testing.T) {
	f := &fakeSearcher{searchRes: emptySearch}
	cs := connectInMem(t, newTestServer(toolsConfig(), f))
	if res := callTool(t, cs, "search", map[string]any{"env": "beta", "query": `"boom"`}); res.IsError {
		t.Fatalf("search: %s", resultText(res))
	}
	b, _ := json.Marshal(f.calls[0].body)
	if !strings.Contains(string(b), `"default_field":"message"`) {
		t.Errorf("no default_field in %s", b)
	}
}

func TestClusterRouting(t *testing.T) {
	cfg := toolsConfig()
	esEnv := testEnv("app-logs*", "elastic-prod")
	esEnv.Cluster = "es-prod"
	cfg.Envs["elastic-prod"] = esEnv
	def := &fakeSearcher{searchRes: emptySearch, fieldsRes: capsGood}
	esProd := &fakeSearcher{searchRes: emptySearch, fieldsRes: capsGood}
	srv := NewServer(cfg, map[string]Searcher{"": def, "es-prod": esProd}, func() time.Time { return fixedNow }, quietLog)
	cs := connectInMem(t, srv)

	for _, tool := range []string{"search", "count", "fields"} {
		if res := callTool(t, cs, tool, map[string]any{"env": "elastic-prod"}); res.IsError {
			t.Fatalf("%s: %s", tool, resultText(res))
		}
	}
	if len(def.calls) != 0 || len(def.fieldCall) != 0 {
		t.Errorf("default cluster got elastic-prod calls: %v %v", def.calls, def.fieldCall)
	}
	if len(esProd.calls) == 0 || esProd.calls[0].index != "app-logs*" {
		t.Errorf("es-prod calls = %v", esProd.calls)
	}

	callTool(t, cs, "count", map[string]any{"env": "beta"})
	if len(def.calls) != 1 || def.calls[0].index != "example-eks-staging-*" {
		t.Errorf("default calls = %v", def.calls)
	}
	// The field check is per cluster: beta's index is checked on the default cluster.
	if len(def.fieldCall) != 1 {
		t.Errorf("default field checks = %v", def.fieldCall)
	}
}

func TestNewServerPanicsOnMissingCluster(t *testing.T) {
	cfg := toolsConfig()
	e := cfg.Envs["beta"]
	e.Cluster = "nope"
	cfg.Envs["beta"] = e
	defer func() {
		if recover() == nil {
			t.Error("no panic for an env whose cluster has no searcher")
		}
	}()
	NewServer(cfg, map[string]Searcher{"": &fakeSearcher{}}, time.Now, quietLog)
}

func TestMessageFieldPerEnv(t *testing.T) {
	cfg := toolsConfig()
	cfg.DefaultFields = []string{"@timestamp", "kubernetes.namespace", "level", "message"}
	esEnv := testEnv("app-logs*", "example-elastic-prod")
	esEnv.MessageField = "log_text"
	cfg.Envs["elastic-prod"] = esEnv
	res := `{"hits":{"total":{"value":1},"hits":[{"_source":{"log_text":"a boom here"},"highlight":{"log_text":["a «boom» here"]}}]}}`
	caps := `{"fields":{"kubernetes.namespace":{"keyword":{}},"@timestamp":{"date":{}},"level":{"text":{}},"message":{"text":{}},"log_text":{"text":{}}}}`
	f := &fakeSearcher{searchRes: res, fieldsRes: caps}
	cs := connectInMem(t, newTestServer(cfg, f))

	out := searchOut(t, callTool(t, cs, "search", map[string]any{"env": "elastic-prod", "query": "boom"}))
	body := f.calls[0].body
	raw, _ := json.Marshal(body)
	if !strings.Contains(string(raw), `"default_field":"log_text"`) {
		t.Errorf("query does not search log_text: %s", raw)
	}
	if _, ok := body["highlight"].(map[string]any)["fields"].(map[string]any)["log_text"]; !ok {
		t.Errorf("highlight = %v", body["highlight"])
	}
	if got := body["_source"]; !reflect.DeepEqual(got, []string{"@timestamp", "kubernetes.namespace", "level", "log_text"}) {
		t.Errorf("_source = %v", got)
	}
	if m, _ := out.Hits[0]["_matches"].([]any); len(m) != 1 || m[0] != "a «boom» here" {
		t.Errorf("_matches = %v", out.Hits[0]["_matches"])
	}

	// An env without message_field keeps the config's message field.
	f.calls = nil
	callTool(t, cs, "search", map[string]any{"env": "beta", "query": "boom"})
	raw, _ = json.Marshal(f.calls[0].body)
	if !strings.Contains(string(raw), `"default_field":"message"`) || strings.Contains(string(raw), "log_text") {
		t.Errorf("beta body = %s", raw)
	}
}

func TestNewServerWithNoEnvs(t *testing.T) {
	cfg := toolsConfig()
	cfg.Envs = map[string]EnvTarget{}
	cs := connectInMem(t, NewServer(cfg, map[string]Searcher{}, func() time.Time { return fixedNow }, quietLog))
	res := callTool(t, cs, "search", map[string]any{"env": "beta"})
	if !res.IsError || !strings.Contains(resultText(res), "no env is set up: give a cluster its credentials, then run `opensearch-mcp check`") {
		t.Errorf("res = %v", resultText(res))
	}
}
