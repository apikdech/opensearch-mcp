package search

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const fieldCheckEvery = 10 * time.Minute

// fieldChecker compares the configured field names with the real mapping
// (_field_caps), once per index and then at most every 10 minutes. A failed
// check is never cached, so the next call retries it.
type fieldChecker struct {
	log *slog.Logger

	mu      sync.Mutex
	checked bool
	at      time.Time
	all     []string
	missing []string
}

// warnings returns the warnings for every tool (all) and the default fields
// that are not in the index (missing). Search leaves missing fields out
// without a warning: default_fields is shared by all envs, so a field of one
// cluster is often absent on another. The server logs them instead. It never
// fails: when _field_caps fails it logs, returns nothing and tries again next
// time.
func (f *fieldChecker) warnings(ctx context.Context, s Searcher, index, nsField, timeField string, defaults []string, now time.Time) (all, missing []string) {
	f.mu.Lock()
	if f.checked && now.Sub(f.at) < fieldCheckEvery {
		all, missing = f.all, f.missing
		f.mu.Unlock()
		return all, missing
	}
	f.mu.Unlock()
	// The HTTP call runs outside the lock; concurrent first calls may each
	// fetch once, which is harmless.
	raw, err := s.FieldCaps(ctx, index)
	var types map[string]map[string]json.RawMessage
	var indices *[]string
	if err == nil {
		var resp struct {
			// A pointer: an absent key (older or stub responses) is not
			// the same as an empty list (the pattern matches no index).
			Indices *[]string                             `json:"indices"`
			Fields  map[string]map[string]json.RawMessage `json:"fields"`
		}
		if err = json.Unmarshal(raw, &resp); err != nil {
			err = fmt.Errorf("unreadable field_caps response")
		}
		types, indices = resp.Fields, resp.Indices
	}
	if err != nil {
		if f.log != nil {
			f.log.Warn("field check failed; continuing without it", "index", index, "err", err.Error())
		}
		return nil, nil
	}

	if indices != nil && len(*indices) == 0 {
		// No index behind the pattern: the field warnings would only be
		// noise, so this is the one warning.
		all = append(all, fmt.Sprintf("%s matches no index; every search will return 0 hits", index))
	} else {
		if !onlyType(types[nsField], "keyword") {
			all = append(all, fmt.Sprintf("%s is not a keyword field in %s; namespace filtering will not match", nsField, index))
		}
		if !onlyType(types[timeField], "date") {
			all = append(all, fmt.Sprintf("%s is not a date field in %s; time filtering will not match", timeField, index))
		}
		for _, d := range defaults {
			if _, ok := types[d]; !ok {
				missing = append(missing, d)
			}
		}
		if len(missing) > 0 && f.log != nil {
			f.log.Info("default fields not in index; search leaves them out", "index", index, "fields", strings.Join(missing, ","))
		}
	}
	f.mu.Lock()
	f.all, f.missing, f.checked, f.at = all, missing, true, now
	f.mu.Unlock()
	return all, missing
}

// onlyType reports whether keyword-style type want is the field's only type.
func onlyType(m map[string]json.RawMessage, want string) bool {
	_, ok := m[want]
	return ok && len(m) == 1
}

func joinWarnings(ws ...[]string) string {
	var all []string
	for _, w := range ws {
		all = append(all, w...)
	}
	return strings.Join(all, "; ")
}

// checkKey identifies one field check: two envs on one index with different
// field names need separate warnings, and one index name on two clusters is
// two indices.
type checkKey struct{ cluster, index, nsField, timeField string }

// fieldCheckers keeps one fieldChecker for each (cluster, index, namespace
// field, time field).
type fieldCheckers struct {
	log *slog.Logger

	mu sync.Mutex
	by map[checkKey]*fieldChecker
}

// forKey returns the checker of k, creating it on first use.
func (c *fieldCheckers) forKey(k checkKey) *fieldChecker {
	c.mu.Lock()
	defer c.mu.Unlock()
	fc, ok := c.by[k]
	if !ok {
		if c.by == nil {
			c.by = map[checkKey]*fieldChecker{}
		}
		fc = &fieldChecker{log: c.log}
		c.by[k] = fc
	}
	return fc
}
