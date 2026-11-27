package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Version is the server version that MCP clients see. The release build
// sets it with -ldflags "-X github.com/apikdech/opensearch-mcp/search.Version=<version>".
var Version = "dev"

const (
	defaultSearchSize = 20
	maxFieldsOutput   = 500
	maxSearchFields   = 50
	maxShardReason    = 200 // runes per shard failure reason in a warning
	maxShardReasons   = 2
)

// Searcher is the read-only OpenSearch surface the tools use. The index is
// always the env's configured index, never a tool argument.
type Searcher interface {
	Search(ctx context.Context, index string, body map[string]any) (json.RawMessage, error)
	FieldCaps(ctx context.Context, index string) (json.RawMessage, error)
}

type searchInput struct {
	Env    string   `json:"env,omitempty" jsonschema:"environment (required); one of the envs listed in the description"`
	Scope  string   `json:"scope,omitempty" jsonschema:"all (default): the env's own and upstream namespaces; app: own only; upstream: the services it calls (logs only)"`
	Query  string   `json:"query,omitempty" jsonschema:"Lucene query_string text; empty matches everything"`
	From   string   `json:"from,omitempty" jsonschema:"start of the window: RFC 3339 or now-<N>(s|m|h|d); default now-1h"`
	To     string   `json:"to,omitempty" jsonschema:"end of the window: RFC 3339 or now; default now"`
	Size   int      `json:"size,omitempty" jsonschema:"number of hits to return (default 20)"`
	Fields []string `json:"fields,omitempty" jsonschema:"fields to return; default time, namespace and message"`
}

type countInput struct {
	Env   string `json:"env,omitempty" jsonschema:"environment (required); one of the envs listed in the description"`
	Scope string `json:"scope,omitempty" jsonschema:"all (default): the env's own and upstream namespaces; app: own only; upstream: the services it calls (logs only)"`
	Query string `json:"query,omitempty" jsonschema:"Lucene query_string text; empty matches everything"`
	From  string `json:"from,omitempty" jsonschema:"start of the window: RFC 3339 or now-<N>(s|m|h|d); default now-1h"`
	To    string `json:"to,omitempty" jsonschema:"end of the window: RFC 3339 or now; default now"`
}

type histogramInput struct {
	Env      string `json:"env,omitempty" jsonschema:"environment (required); one of the envs listed in the description"`
	Scope    string `json:"scope,omitempty" jsonschema:"all (default): the env's own and upstream namespaces; app: own only; upstream: the services it calls (logs only)"`
	Query    string `json:"query,omitempty" jsonschema:"Lucene query_string text; empty matches everything"`
	From     string `json:"from,omitempty" jsonschema:"start of the window: RFC 3339 or now-<N>(s|m|h|d); default now-1h"`
	To       string `json:"to,omitempty" jsonschema:"end of the window: RFC 3339 or now; default now"`
	Interval string `json:"interval" jsonschema:"bucket width <N>(s|m|h|d), for example 1m or 1h"`
}

type fieldsInput struct {
	Env   string `json:"env,omitempty" jsonschema:"environment (required); one of the envs listed in the description"`
	Scope string `json:"scope,omitempty" jsonschema:"all (default): the env's own and upstream namespaces; app: own only; upstream: the services it calls (logs only)"`
}

type searchOutput struct {
	Total     int              `json:"total"`
	Hits      []map[string]any `json:"hits"`
	Truncated bool             `json:"truncated,omitempty"`
	Note      string           `json:"note,omitempty"`
	Warning   string           `json:"warning,omitempty"`
}

type countOutput struct {
	Count   int    `json:"count"`
	Note    string `json:"note,omitempty"`
	Warning string `json:"warning,omitempty"`
}

type bucket struct {
	Time  string `json:"time"`
	Count int    `json:"count"`
}

type histogramOutput struct {
	Interval string   `json:"interval"`
	Buckets  []bucket `json:"buckets"`
	Warning  string   `json:"warning,omitempty"`
}

type fieldsOutput struct {
	Fields    []string `json:"fields"`
	Truncated bool     `json:"truncated,omitempty"`
	Warning   string   `json:"warning,omitempty"`
}

// NewServer returns the MCP server. Every tool takes a required env; the env
// fixes the cluster, the index and the namespaces, so a tool call can only
// reach what the env file lists. clusters holds a Searcher for each cluster
// name; "" is the default OpenSearch. It panics if an env's cluster has none.
func NewServer(cfg *Config, clusters map[string]Searcher, now func() time.Time, log *slog.Logger) *mcp.Server {
	for name, e := range cfg.Envs {
		if clusters[e.Cluster] == nil {
			panic(fmt.Sprintf("search: env %s: no searcher for cluster %q", name, e.Cluster))
		}
	}
	t := &toolset{cfg: cfg, clusters: clusters, now: now, log: log, checks: &fieldCheckers{log: log}}
	l := cfg.Limits
	envs := t.envNames()
	common := fmt.Sprintf("Read-only log search. env is required. Envs (namespace; upstream namespaces; index): %s. "+
		"scope: all (default) searches the env's own and upstream namespaces, app only its own, upstream only the services it calls (logs only; their code is not available). "+
		"Window default now-1h..now, at most %s. Results are cut at %d bytes. Strings longer than %d characters keep their head and tail; "+
		"search returns text around the matches in _matches and error text from the cut middle in _snippets.",
		t.envList(envs), l.MaxWindow, l.MaxResultBytes, l.MaxMessageChars)

	srv := mcp.NewServer(&mcp.Implementation{Name: "opensearch-mcp", Version: Version}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search",
		Description: fmt.Sprintf("Search log lines, newest first. %s size is at most %d (default %d).", common, l.MaxSize, defaultSearchSize),
	}, t.search)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "count",
		Description: "Count matching log lines. " + common,
	}, t.count)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "histogram",
		Description: fmt.Sprintf("Count matching log lines per time bucket, to find when something started. %s At most %d buckets.", common, l.MaxBuckets),
	}, t.histogram)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "fields",
		Description: fmt.Sprintf("List the field names and types of the env's log index, so you do not guess the schema. env is required. Envs (namespace; upstream namespaces; index): %s. At most %d entries.", t.envList(envs), maxFieldsOutput),
	}, t.fields)
	return srv
}

type toolset struct {
	cfg      *Config
	clusters map[string]Searcher
	now      func() time.Time
	log      *slog.Logger
	checks   *fieldCheckers
}

// searcher returns the Searcher of the env's cluster.
func (t *toolset) searcher(target EnvTarget) Searcher { return t.clusters[target.Cluster] }

func (t *toolset) envNames() []string {
	envs := make([]string, 0, len(t.cfg.Envs))
	for e := range t.cfg.Envs {
		envs = append(envs, e)
	}
	sort.Strings(envs)
	return envs
}

// target returns the env's search target. An empty env and an unknown env
// are errors that list the allowed envs.
func (t *toolset) target(env string) (EnvTarget, error) {
	if len(t.cfg.Envs) == 0 {
		return EnvTarget{}, errors.New("no env is set up: give a cluster its credentials, then run `opensearch-mcp check`")
	}
	if env == "" {
		return EnvTarget{}, fmt.Errorf("env is required; envs: %s", strings.Join(t.envNames(), ", "))
	}
	target, ok := t.cfg.Envs[env]
	if !ok {
		return EnvTarget{}, fmt.Errorf("unknown env %q; allowed envs: %s", env, strings.Join(t.envNames(), ", "))
	}
	return target, nil
}

// envList renders envs as "beta (ns; upstream u1, u2; index I), dev (ns; index I)".
func (t *toolset) envList(envs []string) string {
	parts := make([]string, 0, len(envs))
	for _, e := range envs {
		en := t.cfg.Envs[e]
		if len(en.Upstream) == 0 {
			parts = append(parts, fmt.Sprintf("%s (%s; index %s)", e, en.Namespace, en.Index))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%s; upstream %s; index %s)", e, en.Namespace, strings.Join(en.Upstream, ", "), en.Index))
	}
	return strings.Join(parts, ", ")
}

// prepare validates env, scope and window and builds the forced filter
// query. The namespaces come from the env file only; scope only selects among
// them.
func (t *toolset) prepare(env, scope, from, to, text string) (EnvTarget, map[string]any, Window, error) {
	target, err := t.target(env)
	if err != nil {
		return EnvTarget{}, nil, Window{}, err
	}
	ns, err := target.Namespaces(scope)
	if err != nil {
		return EnvTarget{}, nil, Window{}, err
	}
	w, err := ParseWindow(from, to, t.now(), t.cfg.Limits.MaxWindow)
	if err != nil {
		return EnvTarget{}, nil, Window{}, err
	}
	queryField := t.cfg.QueryDefaultField
	if target.MessageField != "" {
		queryField = target.MessageField
	}
	return target, BuildQuery(target.NamespaceField, target.TimeField, ns, w, text, queryField), w, nil
}

// messageField is the field that holds the env's log text.
func messageField(target EnvTarget) string {
	if target.MessageField != "" {
		return target.MessageField
	}
	return "message"
}

// defaultFields is what search returns when the agent names no fields. An
// env with its own message field gets it in place of message.
func (t *toolset) defaultFields(target EnvTarget) []string {
	if len(t.cfg.DefaultFields) == 0 {
		// _source holds the stored field, not its .keyword sub-field.
		return []string{target.TimeField, strings.TrimSuffix(target.NamespaceField, ".keyword"), messageField(target)}
	}
	out := slices.Clone(t.cfg.DefaultFields)
	for i, f := range out {
		if f == "message" {
			out[i] = messageField(target)
		}
	}
	return out
}

// fieldWarnings checks the env's fields against the mapping of its index.
// The default fields are always passed, so the cached result serves search
// whichever tool ran the check first; other tools ignore missing.
func (t *toolset) fieldWarnings(ctx context.Context, target EnvTarget) (all, missing []string) {
	return t.checks.forKey(checkKey{target.Cluster, target.Index, target.NamespaceField, target.TimeField}).warnings(ctx, t.searcher(target), target.Index, target.NamespaceField, target.TimeField, t.defaultFields(target), t.now())
}

// emptyNote tells "no matching logs" from "nothing logged here": for a text
// search with no hits it counts the same namespaces and window without text.
func (t *toolset) emptyNote(ctx context.Context, target EnvTarget, scope string, w Window, text string) string {
	if text == "" {
		return ""
	}
	ns, err := target.Namespaces(scope)
	if err != nil {
		return ""
	}
	raw, err := t.searcher(target).Search(ctx, target.Index, CountBody(BuildQuery(target.NamespaceField, target.TimeField, ns, w, "", ""), t.cfg.Limits.SearchTimeout))
	if err != nil {
		t.log.Warn("empty-result re-count failed", "index", target.Index, "err", err.Error())
		return ""
	}
	var resp struct {
		Hits struct {
			Total struct {
				Value int `json:"value"`
			} `json:"total"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.log.Warn("empty-result re-count unreadable", "index", target.Index)
		return ""
	}
	if resp.Hits.Total.Value != 0 {
		return ""
	}
	return fmt.Sprintf("no logs at all for %s in this window", strings.Join(ns, ", "))
}

func (t *toolset) logCall(tool, env, scope, from, to string, start time.Time, hits int, err error) {
	attrs := []any{"index", t.cfg.Envs[env].Index, "tool", tool, "env", env, "scope", scope, "from", from, "to", to,
		"duration", time.Since(start).Round(time.Millisecond).String(), "hits", hits}
	if err != nil {
		attrs = append(attrs, "err", err.Error())
	}
	t.log.Info("tool call", attrs...)
}

func (t *toolset) search(ctx context.Context, _ *mcp.CallToolRequest, in searchInput) (_ *mcp.CallToolResult, out searchOutput, err error) {
	start := time.Now()
	defer func() { t.logCall("search", in.Env, in.Scope, in.From, in.To, start, len(out.Hits), err) }()
	l := t.cfg.Limits
	size := in.Size
	if size == 0 {
		size = defaultSearchSize
	}
	if size < 0 || size > l.MaxSize {
		return nil, out, fmt.Errorf("size %d is out of range: use 1 to %d", in.Size, l.MaxSize)
	}
	target, err := t.target(in.Env)
	if err != nil {
		return nil, out, err
	}
	fields := in.Fields
	if len(fields) == 0 {
		fields = t.defaultFields(target)
	}
	if len(fields) > maxSearchFields {
		return nil, out, fmt.Errorf("fields: at most %d fields", maxSearchFields)
	}
	for _, f := range fields {
		if f == "" {
			return nil, out, errors.New("fields: empty field name")
		}
	}
	_, q, w, err := t.prepare(in.Env, in.Scope, in.From, in.To, in.Query)
	if err != nil {
		return nil, out, err
	}
	all, missing := t.fieldWarnings(ctx, target)
	out.Warning = joinWarnings(all)
	if len(in.Fields) == 0 && len(missing) > 0 {
		kept := slices.DeleteFunc(slices.Clone(fields), func(f string) bool { return slices.Contains(missing, f) })
		if len(kept) > 0 {
			fields = kept
		}
	}
	highlight := ""
	if in.Query != "" {
		highlight = messageField(target)
	}
	raw, err := t.searcher(target).Search(ctx, target.Index, SearchBody(q, target.TimeField, fields, size, l.SearchTimeout, highlight))
	if highlight != "" && highlightRejected(err) {
		t.log.Warn("highlight rejected; searching again without it", "index", target.Index, "err", err.Error())
		raw, err = t.searcher(target).Search(ctx, target.Index, SearchBody(q, target.TimeField, fields, size, l.SearchTimeout, ""))
	}
	if err != nil {
		return nil, out, err
	}
	var resp struct {
		Hits struct {
			Total struct {
				Value int `json:"value"`
			} `json:"total"`
			Hits []struct {
				Source    map[string]any      `json:"_source"`
				Highlight map[string][]string `json:"highlight"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, out, errors.New("unreadable OpenSearch response")
	}
	out.Warning = joinWarnings(nonEmpty(out.Warning), nonEmpty(shardWarning(raw)))
	out.Total = resp.Hits.Total.Value
	out.Hits = make([]map[string]any, 0, len(resp.Hits.Hits))
	phrases := queryPhrases(in.Query)
	for _, h := range resp.Hits.Hits {
		flat := map[string]any{}
		flatten("", h.Source, flat)
		shapeHit(flat, h.Highlight[highlight], phrases, l.MaxMessageChars, t.cfg.ErrorMarkers)
		out.Hits = append(out.Hits, flat)
	}
	if out.Total == 0 {
		out.Note = t.emptyNote(ctx, target, in.Scope, w, in.Query)
	}
	capResult(&out, l.MaxResultBytes)
	return nil, out, nil
}

// flatten turns nested _source objects into dotted keys, so the keys match
// the field names the agent passes in "fields" and "query".
func flatten(prefix string, in map[string]any, out map[string]any) {
	for k, v := range in {
		key := prefix + k
		if m, ok := v.(map[string]any); ok {
			flatten(key+".", m, out)
		} else {
			out[key] = v
		}
	}
}

// highlightRejected reports a 400 from OpenSearch that names highlighting in
// its type, reason or root causes (a shard failure names it only there).
func highlightRejected(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 400 {
		return false
	}
	for _, s := range []string{se.Type, se.Reason, se.RootCause} {
		if strings.Contains(strings.ToLower(s), "highlight") {
			return true
		}
	}
	return false
}

// shapeHit adds _matches (the highlight fragments, else up to 3 local matches
// of the query's quoted phrases in any string field) and _snippets (error text
// from the middle of each cut string, by field) to a flattened hit, then cuts
// its long strings to head and tail. Matches and snippets use the full strings.
func shapeHit(flat map[string]any, fragments, phrases []string, max int, markers []string) {
	keys := make([]string, 0, len(flat))
	for k := range flat {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	matches := fragments
	if len(matches) == 0 && len(phrases) > 0 {
	scan:
		for _, k := range keys {
			for _, s := range stringsOf(flat[k]) {
				for _, m := range matchPhrases(s, phrases) {
					matches = append(matches, m)
					if len(matches) == maxMatches {
						break scan
					}
				}
			}
		}
	}

	head, tail := headTail(max)
	snippets := map[string][]string{}
	cut := func(k, s string) string {
		c, ok := cutHeadTail(s, max)
		// At most maxSnippets per key in total, also across a list's strings.
		if ok && len(snippets[k]) < maxSnippets {
			sn := append(snippets[k], errorSnippets(s, head, tail, markers)...)
			snippets[k] = sn[:min(len(sn), maxSnippets)]
		}
		return c
	}
	for _, k := range keys {
		switch x := flat[k].(type) {
		case string:
			flat[k] = cut(k, x)
		case []any:
			for i, e := range x {
				if s, ok := e.(string); ok {
					x[i] = cut(k, s)
				}
			}
		}
	}
	for k, v := range snippets {
		if len(v) == 0 {
			delete(snippets, k)
		}
	}

	if len(matches) > 0 {
		flat["_matches"] = matches
	}
	if len(snippets) > 0 {
		flat["_snippets"] = snippets
	}
}

// stringsOf returns v if it is a string, or the strings of a list.
func stringsOf(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		var out []string
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// capResult drops trailing hits until the JSON fits in maxBytes.
func capResult(o *searchOutput, maxBytes int) {
	size := func() int { b, _ := json.Marshal(o); return len(b) }
	total := len(o.Hits)
	for size() > maxBytes && len(o.Hits) > 0 {
		o.Hits = o.Hits[:len(o.Hits)-1]
		o.Truncated = true
		o.Note = fmt.Sprintf("%d more hits not shown", total-len(o.Hits))
	}
}

func (t *toolset) count(ctx context.Context, _ *mcp.CallToolRequest, in countInput) (_ *mcp.CallToolResult, out countOutput, err error) {
	start := time.Now()
	defer func() { t.logCall("count", in.Env, in.Scope, in.From, in.To, start, out.Count, err) }()
	target, q, w, err := t.prepare(in.Env, in.Scope, in.From, in.To, in.Query)
	if err != nil {
		return nil, out, err
	}
	all, _ := t.fieldWarnings(ctx, target)
	out.Warning = joinWarnings(all)
	raw, err := t.searcher(target).Search(ctx, target.Index, CountBody(q, t.cfg.Limits.SearchTimeout))
	if err != nil {
		return nil, out, err
	}
	var resp struct {
		Hits struct {
			Total struct {
				Value int `json:"value"`
			} `json:"total"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, out, errors.New("unreadable OpenSearch response")
	}
	out.Warning = joinWarnings(nonEmpty(out.Warning), nonEmpty(shardWarning(raw)))
	out.Count = resp.Hits.Total.Value
	if out.Count == 0 {
		out.Note = t.emptyNote(ctx, target, in.Scope, w, in.Query)
	}
	return nil, out, nil
}

func (t *toolset) histogram(ctx context.Context, _ *mcp.CallToolRequest, in histogramInput) (_ *mcp.CallToolResult, out histogramOutput, err error) {
	start := time.Now()
	defer func() { t.logCall("histogram", in.Env, in.Scope, in.From, in.To, start, len(out.Buckets), err) }()
	target, q, w, err := t.prepare(in.Env, in.Scope, in.From, in.To, in.Query)
	if err != nil {
		return nil, out, err
	}
	d, err := ParseInterval(in.Interval, w, t.cfg.Limits.MaxBuckets)
	if err != nil {
		return nil, out, err
	}
	all, _ := t.fieldWarnings(ctx, target)
	out.Warning = joinWarnings(all)
	interval := fmt.Sprintf("%ds", int64(d/time.Second))
	raw, err := t.searcher(target).Search(ctx, target.Index, HistogramBody(q, target.TimeField, w, interval, t.cfg.Limits.SearchTimeout))
	if err != nil {
		return nil, out, err
	}
	var resp struct {
		Aggs struct {
			Buckets struct {
				Buckets []struct {
					Key         int64  `json:"key"`
					KeyAsString string `json:"key_as_string"`
					DocCount    int    `json:"doc_count"`
				} `json:"buckets"`
			} `json:"buckets"`
		} `json:"aggregations"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, out, errors.New("unreadable OpenSearch response")
	}
	out.Warning = joinWarnings(nonEmpty(out.Warning), nonEmpty(shardWarning(raw)))
	out.Interval = in.Interval
	out.Buckets = make([]bucket, 0, len(resp.Aggs.Buckets.Buckets))
	for _, b := range resp.Aggs.Buckets.Buckets {
		ts := b.KeyAsString
		if ts == "" {
			ts = time.UnixMilli(b.Key).UTC().Format(time.RFC3339)
		}
		out.Buckets = append(out.Buckets, bucket{Time: ts, Count: b.DocCount})
	}
	return nil, out, nil
}

func (t *toolset) fields(ctx context.Context, _ *mcp.CallToolRequest, in fieldsInput) (_ *mcp.CallToolResult, out fieldsOutput, err error) {
	start := time.Now()
	defer func() { t.logCall("fields", in.Env, in.Scope, "", "", start, len(out.Fields), err) }()
	target, err := t.target(in.Env)
	if err != nil {
		return nil, out, err
	}
	if in.Scope != "" {
		if _, err := target.Namespaces(in.Scope); err != nil {
			return nil, out, err
		}
	}
	all, _ := t.fieldWarnings(ctx, target)
	out.Warning = joinWarnings(all)
	raw, err := t.searcher(target).FieldCaps(ctx, target.Index)
	if err != nil {
		return nil, out, err
	}
	var resp struct {
		Fields map[string]map[string]struct {
			Type string `json:"type"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, out, errors.New("unreadable OpenSearch response")
	}
	names := make([]string, 0, len(resp.Fields))
	for n := range resp.Fields {
		if !strings.HasPrefix(n, "_") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out.Fields = []string{}
	for _, n := range names {
		if len(out.Fields) == maxFieldsOutput {
			out.Truncated = true
			break
		}
		types := make([]string, 0, len(resp.Fields[n]))
		for ty := range resp.Fields[n] {
			types = append(types, ty)
		}
		sort.Strings(types)
		out.Fields = append(out.Fields, n+": "+strings.Join(types, "/"))
	}
	return nil, out, nil
}

// shardWarning reports the shards that failed in a 200 response. OpenSearch
// then returns the hits of the other shards only, so an empty result does not
// mean "no matching logs". It returns "" when no shard failed.
func shardWarning(raw json.RawMessage) string {
	var resp struct {
		Shards struct {
			Total    int `json:"total"`
			Failed   int `json:"failed"`
			Failures []struct {
				Reason struct {
					Reason string `json:"reason"`
				} `json:"reason"`
			} `json:"failures"`
		} `json:"_shards"`
	}
	if json.Unmarshal(raw, &resp) != nil || resp.Shards.Failed == 0 {
		return ""
	}
	var reasons []string
	for _, f := range resp.Shards.Failures {
		r := cutRunes(f.Reason.Reason, maxShardReason)
		if r != "" && !slices.Contains(reasons, r) && len(reasons) < maxShardReasons {
			reasons = append(reasons, r)
		}
	}
	w := fmt.Sprintf("%d of %d shards failed, so results are incomplete", resp.Shards.Failed, resp.Shards.Total)
	if len(reasons) > 0 {
		w += ": " + strings.Join(reasons, "; ")
	}
	return w
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
