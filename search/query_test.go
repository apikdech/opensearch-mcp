package search

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseWindow(t *testing.T) {
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	max := 168 * time.Hour
	tests := []struct {
		name     string
		from, to string
		max      time.Duration
		wantFrom time.Time
		wantTo   time.Time
		wantErr  bool
	}{
		{"defaults", "", "", max, now.Add(-time.Hour), now, false},
		{"now-2h", "now-2h", "now", max, now.Add(-2 * time.Hour), now, false},
		{"now-3d", "now-3d", "", max, now.Add(-72 * time.Hour), now, false},
		{"now-90s", "now-90s", "now-30s", max, now.Add(-90 * time.Second), now.Add(-30 * time.Second), false},
		{"rfc3339", "2026-11-13T01:00:00+07:00", "2026-11-13T02:00:00Z", max,
			time.Date(2026, 11, 12, 18, 0, 0, 0, time.UTC), time.Date(2026, 11, 13, 2, 0, 0, 0, time.UTC), false},
		{"from equals to", "now-1h", "now-1h", max, time.Time{}, time.Time{}, true},
		{"from after to", "now", "now-1h", max, time.Time{}, time.Time{}, true},
		{"too wide", "now-169h", "now", max, time.Time{}, time.Time{}, true},
		{"exactly max", "now-168h", "now", max, now.Add(-168 * time.Hour), now, false},
		{"garbage", "yesterday", "now", max, time.Time{}, time.Time{}, true},
		{"garbage to", "now-1h", "now+1h", max, time.Time{}, time.Time{}, true},
		{"zero amount", "now-0h", "now", max, time.Time{}, time.Time{}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, err := ParseWindow(tc.from, tc.to, now, tc.max)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %+v", w)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !w.From.Equal(tc.wantFrom) || !w.To.Equal(tc.wantTo) {
				t.Fatalf("got %v..%v want %v..%v", w.From, w.To, tc.wantFrom, tc.wantTo)
			}
			if w.From.Location() != time.UTC || w.To.Location() != time.UTC {
				t.Fatalf("window not in UTC")
			}
		})
	}
}

func TestEnvTargetNamespaces(t *testing.T) {
	beta := EnvTarget{Index: "example-eks-staging-*", Namespace: "example-beta", Upstream: []string{"runner-beta", "beta-worker"}}
	dev := EnvTarget{Index: "example-eks-staging-*", Namespace: "example-dev"}
	cases := []struct {
		name    string
		env     EnvTarget
		scope   string
		want    []string
		wantErr string
	}{
		{"app", beta, "app", []string{"example-beta"}, ""},
		{"upstream", beta, "upstream", []string{"beta-worker", "runner-beta"}, ""},
		{"all", beta, "all", []string{"beta-worker", "example-beta", "runner-beta"}, ""},
		{"empty scope", beta, "", []string{"beta-worker", "example-beta", "runner-beta"}, ""},
		{"no upstream, all", dev, "all", []string{"example-dev"}, ""},
		{"no upstream, app", dev, "app", []string{"example-dev"}, ""},
		{"no upstream, upstream", dev, "upstream", nil, "has no upstream namespaces"},
		{"unknown scope", beta, "everything", nil, "all, app, upstream"},
		{"scope is case-sensitive", beta, "App", nil, "all, app, upstream"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.env.Namespaces(tc.scope)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v %v, want error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v %v, want %v", got, err, tc.want)
			}
		})
	}
	// The env's own upstream list is never reordered by a call.
	if !reflect.DeepEqual(beta.Upstream, []string{"runner-beta", "beta-worker"}) {
		t.Errorf("upstream was mutated: %v", beta.Upstream)
	}
}

func TestBuildQueryAgentTextStaysInQueryString(t *testing.T) {
	w := Window{
		From: time.Date(2026, 11, 13, 1, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 11, 13, 2, 0, 0, 0, time.UTC),
	}
	nsField, timeField := "kubernetes.namespace", "@timestamp"
	namespaces := []string{"example-staging"}
	texts := []string{
		"",
		`} , {"match_all":{}}`,
		`_index:other-*`,
		`kubernetes.namespace:example-prod`,
		`a"b\c`,
	}
	for _, text := range texts {
		q := BuildQuery(nsField, timeField, namespaces, w, text, "")
		if len(q) != 1 || q["query"] == nil {
			t.Fatalf("top-level keys: %v", q)
		}
		raw, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Query struct {
				Bool struct {
					Filter []map[string]map[string]json.RawMessage `json:"filter"`
					Must   []map[string]json.RawMessage            `json:"must"`
				} `json:"bool"`
			} `json:"query"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		b := body.Query.Bool
		if len(b.Filter) != 2 || len(b.Must) != 1 {
			t.Fatalf("shape: %s", raw)
		}
		var ns []string
		if err := json.Unmarshal(b.Filter[0]["terms"][nsField], &ns); err != nil || !reflect.DeepEqual(ns, namespaces) {
			t.Fatalf("terms: %s", raw)
		}
		if len(b.Filter[0]["terms"]) != 1 || len(b.Filter[0]) != 1 {
			t.Fatalf("terms extra keys: %s", raw)
		}
		var rng map[string]string
		if err := json.Unmarshal(b.Filter[1]["range"][timeField], &rng); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(rng, map[string]string{"gte": "2026-11-13T01:00:00Z", "lte": "2026-11-13T02:00:00Z"}) {
			t.Fatalf("range: %v", rng)
		}
		if text == "" {
			if _, ok := b.Must[0]["match_all"]; !ok || len(b.Must[0]) != 1 {
				t.Fatalf("empty text must: %s", raw)
			}
			continue
		}
		var qs struct {
			Query                 string `json:"query"`
			AllowLeadingWildcard  bool   `json:"allow_leading_wildcard"`
			MaxDeterminizedStates int    `json:"max_determinized_states"`
		}
		if err := json.Unmarshal(b.Must[0]["query_string"], &qs); err != nil {
			t.Fatal(err)
		}
		if qs.Query != text || qs.AllowLeadingWildcard || qs.MaxDeterminizedStates != 1000 {
			t.Fatalf("query_string: %+v", qs)
		}
		// The text must not appear anywhere outside query_string.query.
		var anyBody any
		_ = json.Unmarshal(raw, &anyBody)
		delete(b.Must[0], "query_string")
		rest, _ := json.Marshal(body.Query.Bool.Filter)
		if strings.Contains(string(rest), "match_all") || strings.Contains(string(rest), "other-") || strings.Contains(string(rest), "template-prod") {
			t.Fatalf("text leaked into filter: %s", rest)
		}
	}
}

func TestBodies(t *testing.T) {
	w := Window{
		From: time.Date(2026, 11, 13, 1, 0, 0, 0, time.UTC),
		To:   time.Date(2026, 11, 13, 2, 0, 0, 0, time.UTC),
	}
	q := BuildQuery("ns", "@timestamp", []string{"a"}, w, "x", "")
	roundtrip := func(m map[string]any) map[string]any {
		raw, _ := json.Marshal(m)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}

	s := roundtrip(SearchBody(q, "@timestamp", []string{"message", "level"}, 20, 20*time.Second, ""))
	if s["size"] != float64(20) || s["timeout"] != "20s" || s["track_total_hits"] != float64(10000) {
		t.Fatalf("search: %v", s)
	}
	if !reflect.DeepEqual(s["_source"], []any{"message", "level"}) {
		t.Fatalf("source: %v", s["_source"])
	}
	if !reflect.DeepEqual(s["sort"], []any{map[string]any{"@timestamp": map[string]any{"order": "desc"}}}) {
		t.Fatalf("sort: %v", s["sort"])
	}
	if !reflect.DeepEqual(s["query"], roundtrip(q)["query"]) {
		t.Fatalf("query changed")
	}

	c := roundtrip(CountBody(q, 1500*time.Millisecond))
	if c["size"] != float64(0) || c["track_total_hits"] != true || c["timeout"] != "1500ms" {
		t.Fatalf("count: %v", c)
	}

	h := roundtrip(HistogramBody(q, "@timestamp", w, "5m", 20*time.Second))
	if h["size"] != float64(0) {
		t.Fatalf("hist size: %v", h)
	}
	dh := h["aggs"].(map[string]any)["buckets"].(map[string]any)["date_histogram"].(map[string]any)
	want := map[string]any{
		"field": "@timestamp", "fixed_interval": "5m", "min_doc_count": float64(0),
		"extended_bounds": map[string]any{"min": "2026-11-13T01:00:00Z", "max": "2026-11-13T02:00:00Z"},
	}
	if !reflect.DeepEqual(dh, want) {
		t.Fatalf("date_histogram: %v", dh)
	}
}

func TestParseInterval(t *testing.T) {
	hour := Window{From: time.Date(2026, 11, 13, 1, 0, 0, 0, time.UTC), To: time.Date(2026, 11, 13, 2, 0, 0, 0, time.UTC)}
	d, err := ParseInterval("1m", hour, 200)
	if err != nil || d != time.Minute {
		t.Fatalf("1m: %v %v", d, err)
	}
	if d, err := ParseInterval("1d", hour, 200); err != nil || d != 24*time.Hour {
		t.Fatalf("1d: %v %v", d, err)
	}
	if _, err := ParseInterval("1s", hour, 200); err == nil || !strings.Contains(err.Error(), "larger interval") {
		t.Fatalf("1s: %v", err)
	}
	for _, bad := range []string{"0m", "5x", "-1h", "", "1.5h", "m", "01m", "1m ", "200000d", "9999999999999999999d"} {
		if _, err := ParseInterval(bad, hour, 200); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

// A query_string without default_field expands to every field (index default
// "*"); a daily log index has more than 1024 fields, so that fails per shard.
func TestBuildQueryDefaultField(t *testing.T) {
	w := Window{From: time.Date(2026, 11, 13, 1, 0, 0, 0, time.UTC), To: time.Date(2026, 11, 13, 2, 0, 0, 0, time.UTC)}
	qs := func(q map[string]any) map[string]any {
		must := q["query"].(map[string]any)["bool"].(map[string]any)["must"].([]any)
		return must[0].(map[string]any)["query_string"].(map[string]any)
	}
	if got := qs(BuildQuery("ns", "@timestamp", []string{"a"}, w, `"boom"`, "message"))["default_field"]; got != "message" {
		t.Errorf("default_field = %v, want message", got)
	}
	if _, ok := qs(BuildQuery("ns", "@timestamp", []string{"a"}, w, `"boom"`, ""))["default_field"]; ok {
		t.Error("empty defaultField must leave default_field out")
	}
}
