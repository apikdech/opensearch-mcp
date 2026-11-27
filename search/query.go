package search

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"time"
)

// Window is a closed time range, always in UTC.
type Window struct{ From, To time.Time }

var (
	relativeTime = regexp.MustCompile(`^now(?:-([1-9][0-9]*)(s|m|h|d))?$`)
	intervalRe   = regexp.MustCompile(`^([1-9][0-9]*)(s|m|h|d)$`)
)

func unitDuration(u string) time.Duration {
	switch u {
	case "s":
		return time.Second
	case "m":
		return time.Minute
	case "h":
		return time.Hour
	default: // "d"
		return 24 * time.Hour
	}
}

func parseTimeValue(s string, now time.Time) (time.Time, error) {
	if m := relativeTime.FindStringSubmatch(s); m != nil {
		if m[1] == "" {
			return now.UTC(), nil
		}
		n, err := strconv.Atoi(m[1])
		if err != nil || n > 100000 {
			return time.Time{}, fmt.Errorf("time %q: amount too large", s)
		}
		return now.Add(-time.Duration(n) * unitDuration(m[2])).UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("time %q: use RFC 3339 or now / now-<N>(s|m|h|d)", s)
	}
	return t.UTC(), nil
}

// ParseWindow accepts RFC 3339 or now / now-<N>(s|m|h|d); "" means now-1h for
// from and now for to. It requires from < to and to-from <= max.
func ParseWindow(from, to string, now time.Time, max time.Duration) (Window, error) {
	if from == "" {
		from = "now-1h"
	}
	if to == "" {
		to = "now"
	}
	f, err := parseTimeValue(from, now)
	if err != nil {
		return Window{}, fmt.Errorf("from: %w", err)
	}
	t, err := parseTimeValue(to, now)
	if err != nil {
		return Window{}, fmt.Errorf("to: %w", err)
	}
	if !f.Before(t) {
		return Window{}, errors.New("from must be before to")
	}
	if t.Sub(f) > max {
		return Window{}, fmt.Errorf("window %s is longer than the allowed %s", t.Sub(f), max)
	}
	return Window{From: f, To: t}, nil
}

// Scope values of the log tools.
const (
	ScopeAll      = "all"      // the env's own and upstream namespaces
	ScopeApp      = "app"      // the env's own namespace
	ScopeUpstream = "upstream" // the env's upstream namespaces
)

// Namespaces returns the namespaces of the env for scope ("" = all), sorted
// and de-duplicated. An unknown scope errors with the allowed scopes; scope
// upstream with no upstream namespaces is an error, never an empty list.
func (e EnvTarget) Namespaces(scope string) ([]string, error) {
	var out []string
	switch scope {
	case "", ScopeAll:
		out = append([]string{e.Namespace}, e.Upstream...)
	case ScopeApp:
		out = []string{e.Namespace}
	case ScopeUpstream:
		if len(e.Upstream) == 0 {
			return nil, errors.New("this env has no upstream namespaces; use scope app or all")
		}
		out = append(out, e.Upstream...)
	default:
		return nil, fmt.Errorf("unknown scope %q; allowed scopes: %s, %s, %s", scope, ScopeAll, ScopeApp, ScopeUpstream)
	}
	sort.Strings(out)
	return slices.Compact(out), nil
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// BuildQuery returns {"query": ...}. The namespace terms and the time range are
// filters built from trusted values; the agent's text is only ever the value of
// query_string.query. Empty text becomes match_all. defaultField is the field
// that text without a field name searches; empty leaves the index default,
// which is "*" and fails on indices with more than 1024 fields.
func BuildQuery(nsField, timeField string, namespaces []string, w Window, text, defaultField string) map[string]any {
	var must map[string]any
	if text == "" {
		must = map[string]any{"match_all": map[string]any{}}
	} else {
		qs := map[string]any{
			"query":                   text,
			"allow_leading_wildcard":  false,
			"max_determinized_states": 1000,
		}
		if defaultField != "" {
			qs["default_field"] = defaultField
		}
		must = map[string]any{"query_string": qs}
	}
	return map[string]any{"query": map[string]any{"bool": map[string]any{
		"filter": []any{
			map[string]any{"terms": map[string]any{nsField: namespaces}},
			map[string]any{"range": map[string]any{timeField: map[string]any{
				"gte": rfc3339(w.From),
				"lte": rfc3339(w.To),
			}}},
		},
		"must": []any{must},
	}}}
}

// osDuration renders d in OpenSearch duration syntax.
func osDuration(d time.Duration) string {
	if d%time.Second == 0 {
		return strconv.FormatInt(int64(d/time.Second), 10) + "s"
	}
	return strconv.FormatInt(d.Milliseconds(), 10) + "ms"
}

// SearchBody wraps q (from BuildQuery) with sort, _source, size and timeout.
// A non-empty highlight asks for up to 3 fragments of 300 characters of that
// field, with the matched terms between « and ».
func SearchBody(q map[string]any, timeField string, fields []string, size int, timeout time.Duration, highlight string) map[string]any {
	body := map[string]any{
		"query":            q["query"],
		"size":             size,
		"sort":             []any{map[string]any{timeField: map[string]any{"order": "desc"}}},
		"_source":          fields,
		"track_total_hits": 10000,
		"timeout":          osDuration(timeout),
	}
	if highlight != "" {
		body["highlight"] = map[string]any{
			"pre_tags":  []string{"«"},
			"post_tags": []string{"»"},
			"fields": map[string]any{highlight: map[string]any{
				"fragment_size":       300,
				"number_of_fragments": 3,
			}},
		}
	}
	return body
}

// CountBody returns a size-0 body that tracks the exact total.
func CountBody(q map[string]any, timeout time.Duration) map[string]any {
	return map[string]any{
		"query":            q["query"],
		"size":             0,
		"track_total_hits": true,
		"timeout":          osDuration(timeout),
	}
}

// HistogramBody returns a size-0 date_histogram body over the window.
func HistogramBody(q map[string]any, timeField string, w Window, interval string, timeout time.Duration) map[string]any {
	return map[string]any{
		"query":            q["query"],
		"size":             0,
		"track_total_hits": true,
		"timeout":          osDuration(timeout),
		"aggs": map[string]any{"buckets": map[string]any{"date_histogram": map[string]any{
			"field":           timeField,
			"fixed_interval":  interval,
			"min_doc_count":   0,
			"extended_bounds": map[string]any{"min": rfc3339(w.From), "max": rfc3339(w.To)},
		}}},
	}
}

// ParseInterval parses ^[1-9][0-9]*(s|m|h|d)$ and rejects intervals that would
// make more than maxBuckets buckets over w.
func ParseInterval(s string, w Window, maxBuckets int) (time.Duration, error) {
	m := intervalRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("interval %q: use <N>(s|m|h|d), for example 1m or 1h", s)
	}
	unit := unitDuration(m[2])
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n > int64(math.MaxInt64)/int64(unit) {
		return 0, fmt.Errorf("interval %q: amount too large", s)
	}
	d := time.Duration(n) * unit
	buckets := int64(w.To.Sub(w.From)/d) + 1
	if buckets > int64(maxBuckets) {
		return 0, fmt.Errorf("interval %s gives about %d buckets, more than the limit of %d; use a larger interval", s, buckets, maxBuckets)
	}
	return d, nil
}
