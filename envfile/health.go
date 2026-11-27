package envfile

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"time"
)

const (
	defaultExpectedStatus = 200
	defaultHealthTimeout  = 10 * time.Second
)

// Repo is a repo that services deploy from. Ref "" means the commit comes
// from the env's health targets; "main" means always that ref. WebURL is the
// repo's web page (https://github.com/org/repo); a tool can use it to link
// each commit to <web_url>/commit/<sha>.
type Repo struct {
	Ref    string `yaml:"ref"`
	WebURL string `yaml:"web_url"`
}

// HealthTarget is a health endpoint that reports the deployed version.
type HealthTarget struct {
	URL            string            `yaml:"url"`             // full URL, for example https://api.example.com/healthz
	ExpectedStatus int               `yaml:"expected_status"` // default 200
	Timeout        time.Duration     `yaml:"timeout"`         // default 10s
	Headers        map[string]string `yaml:"headers"`
	Version        VersionSource     `yaml:"version"`
}

// VersionSource says where a health response carries the deployed version.
// Exactly one field must be set.
type VersionSource struct {
	JSONPath string `yaml:"json_path"`
	Header   string `yaml:"header"`
	Regex    string `yaml:"regex"`
}

// applyHealthDefaults fills the expected status and timeout of a health target.
func applyHealthDefaults(h *HealthTarget) {
	if h.ExpectedStatus == 0 {
		h.ExpectedStatus = defaultExpectedStatus
	}
	if h.Timeout == 0 {
		h.Timeout = defaultHealthTimeout
	}
}

// validateHealth returns one problem per line, relative to the env.
func validateHealth(p string, h HealthTarget) []string {
	var out []string
	u, err := url.Parse(h.URL)
	if h.URL == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		out = append(out, fmt.Sprintf("%s.url must be an absolute http(s) URL", p))
	}
	n := 0
	for _, s := range []string{h.Version.JSONPath, h.Version.Header, h.Version.Regex} {
		if s != "" {
			n++
		}
	}
	if n != 1 {
		out = append(out, fmt.Sprintf("%s.version: set exactly one of json_path, header, regex", p))
	}
	if h.Version.Regex != "" {
		re, err := regexp.Compile(h.Version.Regex)
		switch {
		case err != nil:
			out = append(out, fmt.Sprintf("%s.version.regex: %v", p, err))
		case re.NumSubexp() < 1:
			out = append(out, fmt.Sprintf("%s.version.regex: needs a capture group for the version", p))
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
