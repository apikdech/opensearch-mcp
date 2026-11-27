package search

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	maxResponseBytes = 16 << 20
	maxErrorReason   = 300
	maxRootCauses    = 4
)

// Client calls only _search and _field_caps on one OpenSearch cluster.
type Client struct {
	base     string
	username string
	password string
	http     *http.Client
}

// NewClient builds a client. TLS verification is always on; cfg.CAFile adds a
// CA to the system pool. The HTTP timeout is searchTimeout + 5s.
func NewClient(cfg OSConfig, password string, searchTimeout time.Duration) (*Client, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" {
		return nil, errors.New("opensearch: invalid url")
	}
	u.User = nil
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if cfg.CAFile != "" {
		pemBytes, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("opensearch: read ca_file: %w", err)
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, errors.New("opensearch: ca_file has no valid PEM certificate")
		}
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	return &Client{
		base:     strings.TrimRight(u.String(), "/"),
		username: cfg.Username,
		password: password,
		http: &http.Client{
			Transport: tr,
			Timeout:   searchTimeout + 5*time.Second,
			// Never follow redirects: they would carry the credentials along.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Search POSTs body to <index>/_search.
func (c *Client) Search(ctx context.Context, index string, body map[string]any) (json.RawMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("opensearch: encode body: %w", err)
	}
	return c.do(ctx, http.MethodPost, index, "_search", "ignore_unavailable=true", payload)
}

// FieldCaps GETs <index>/_field_caps?fields=*.
func (c *Client) FieldCaps(ctx context.Context, index string) (json.RawMessage, error) {
	return c.do(ctx, http.MethodGet, index, "_field_caps", "fields=*&ignore_unavailable=true", nil)
}

func (c *Client) do(ctx context.Context, method, index, endpoint, query string, payload []byte) (json.RawMessage, error) {
	target := c.base + "/" + url.PathEscape(index) + "/" + endpoint + "?" + query
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return nil, errors.New("opensearch: build request failed")
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drops the URL, which may carry userinfo
		}
		return nil, fmt.Errorf("opensearch: request failed: %s", c.scrub(err.Error()))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("opensearch: read response failed: %s", c.scrub(err.Error()))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, c.statusError(resp.StatusCode, data)
	}
	if len(data) > maxResponseBytes {
		return nil, errors.New("opensearch: response too large")
	}
	return json.RawMessage(data), nil
}

// StatusError is a non-2xx OpenSearch response. Type and Reason are already
// scrubbed of the password and cut to maxErrorReason runes. RootCause joins the
// "type: reason" of error.root_cause[] and error.failed_shards[].reason
// (scrubbed, each reason cut, at most maxRootCauses); it is not part of Error().
type StatusError struct {
	Status       int
	Type, Reason string
	RootCause    string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("opensearch: %d %s: %s", e.Status, e.Type, e.Reason)
}

func (c *Client) statusError(status int, data []byte) error {
	type cause struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
	}
	var e struct {
		Error struct {
			Type         string  `json:"type"`
			Reason       string  `json:"reason"`
			RootCause    []cause `json:"root_cause"`
			FailedShards []struct {
				Reason cause `json:"reason"`
			} `json:"failed_shards"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &e) // a non-JSON body yields empty fields
	typ := c.cutReason(e.Error.Type)
	if typ == "" {
		typ = "unknown"
	}
	causes := e.Error.RootCause
	for _, fs := range e.Error.FailedShards {
		causes = append(causes, fs.Reason)
	}
	var parts []string
	seen := map[cause]bool{}
	for _, rc := range causes {
		if len(parts) == maxRootCauses {
			break
		}
		if (rc.Type == "" && rc.Reason == "") || seen[rc] {
			continue
		}
		seen[rc] = true
		parts = append(parts, c.cutReason(rc.Type)+": "+c.cutReason(rc.Reason))
	}
	return &StatusError{Status: status, Type: typ, Reason: c.cutReason(e.Error.Reason), RootCause: strings.Join(parts, "; ")}
}

// cutReason scrubs s and cuts it to maxErrorReason runes.
func (c *Client) cutReason(s string) string {
	s = c.scrub(s)
	if r := []rune(s); len(r) > maxErrorReason {
		s = string(r[:maxErrorReason])
	}
	return s
}

// scrub removes the password from text that may echo it.
func (c *Client) scrub(s string) string {
	if c.password == "" {
		return s
	}
	return strings.ReplaceAll(s, c.password, "[redacted]")
}
