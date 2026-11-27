package mcpserve

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testToken = "0123456789abcdef0123456789abcdef"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type noArgs struct{}

func serverWithTool(name string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: name, Description: name}, func(context.Context, *mcp.CallToolRequest, noArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name}}}, nil, nil
	})
	return s
}

type headerTransport struct{ h map[string]string }

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.h {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func toolNames(t *testing.T, url string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hc := &http.Client{Transport: headerTransport{map[string]string{
		"Authorization": "Bearer " + testToken,
	}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: url + "/mcp", HTTPClient: hc}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	return names
}

func do(t *testing.T, method, url string, hdr map[string]string, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestTokenFromEnv(t *testing.T) {
	const name = "DEBUGMCP_TEST_TOKEN"
	t.Setenv(name, "")
	if _, err := TokenFromEnv(name); err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("unset: want error naming %s, got %v", name, err)
	}
	short := strings.Repeat("s", 31)
	t.Setenv(name, short)
	if _, err := TokenFromEnv(name); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), short) {
		t.Fatalf("short: bad error %v", err)
	}
	ok := strings.Repeat("k", 32)
	t.Setenv(name, ok)
	got, err := TokenFromEnv(name)
	if err != nil || got != ok {
		t.Fatalf("32 chars: got %q, %v", got, err)
	}
}

func TestHandlerAuth(t *testing.T) {
	ts := httptest.NewServer(NewHTTPHandler(serverWithTool("a"), testToken, quiet))
	defer ts.Close()
	for name, auth := range map[string]string{"none": "", "basic": "Basic x", "wrong": "Bearer nope"} {
		hdr := map[string]string{}
		if auth != "" {
			hdr["Authorization"] = auth
		}
		code, body := do(t, "POST", ts.URL+"/mcp", hdr, "{}")
		if code != 401 || strings.TrimSpace(body) != "unauthorized" {
			t.Errorf("%s: got %d %q", name, code, body)
		}
	}
	code, _ := do(t, "POST", ts.URL+"/mcp", map[string]string{"Authorization": "bearer " + testToken}, "{}")
	if code == 401 || code == 403 {
		t.Errorf("lowercase scheme rejected: %d", code)
	}
}

// The sidecars no longer route by a profile header: a valid bearer alone
// reaches the server.
func TestNoProfileHeaderNeeded(t *testing.T) {
	ts := httptest.NewServer(NewHTTPHandler(serverWithTool("a"), testToken, quiet))
	defer ts.Close()
	code, _ := do(t, "POST", ts.URL+"/mcp", map[string]string{"Authorization": "Bearer " + testToken}, "{}")
	if code == 403 {
		t.Errorf("request without X-Debug-Profile was refused: %d", code)
	}
	if got := toolNames(t, ts.URL); len(got) != 1 || got[0] != "a" {
		t.Errorf("tools = %v", got)
	}
}

func TestHealthz(t *testing.T) {
	ts := httptest.NewServer(NewHTTPHandler(serverWithTool("a"), testToken, quiet))
	defer ts.Close()
	if code, body := do(t, "GET", ts.URL+"/healthz", nil, ""); code != 200 || body != "ok\n" {
		t.Errorf("healthz: %d %q", code, body)
	}
	if err := Health(context.Background(), ts.URL+"/healthz"); err != nil {
		t.Errorf("Health: %v", err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer bad.Close()
	if err := Health(context.Background(), bad.URL); err == nil {
		t.Error("Health against 500: want error")
	}
}

// HTTP(S)_PROXY in the environment must never change where the health check
// dials.
func TestHealthIgnoresProxyEnv(t *testing.T) {
	tr, ok := healthClient.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("health transport %T must have Proxy == nil", healthClient.Transport)
	}
}
