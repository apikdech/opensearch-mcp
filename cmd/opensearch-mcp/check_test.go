package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/apikdech/opensearch-mcp/search"
)

type okSearcher struct{}

func (okSearcher) Search(context.Context, string, map[string]any) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (okSearcher) FieldCaps(context.Context, string) (json.RawMessage, error) { return nil, nil }

type failSearcher struct{ status int }

func (f failSearcher) Search(context.Context, string, map[string]any) (json.RawMessage, error) {
	return nil, &search.StatusError{Status: f.status, Type: "security_exception", Reason: "bad creds"}
}
func (failSearcher) FieldCaps(context.Context, string) (json.RawMessage, error) { return nil, nil }

func checkConfig(t *testing.T, defaultPW, prodPW string) *search.Config {
	t.Helper()
	t.Setenv("CHECK_OS_PW", defaultPW)
	t.Setenv("CHECK_ES_PW", prodPW)
	dir := t.TempDir()
	envs := filepath.Join(dir, "envs.yaml")
	require.NoError(t, os.WriteFile(envs, []byte(`defaults: {repo: example-backend, version_json_path: "$.version_number", namespace_field: kubernetes.namespace.keyword, time_field: "@timestamp"}
repos: {example-backend: {}}
envs:
  beta:
    index: "example-eks-staging-*"
    namespace: example-beta
  prod:
    cluster: es-prod
    index: "app-logs*"
    namespace: prod
`), 0o600))
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(fmt.Sprintf(`opensearch: {url: "https://os.example:9200", username: u, password_env: CHECK_OS_PW}
clusters:
  es-prod: {url: "https://es.example:9243", username: ro, password_env: CHECK_ES_PW}
envs_file: %s
`, envs)), 0o600))
	cfg, err := search.LoadConfig(cfgPath, search.LoadOptions{Lenient: true})
	require.NoError(t, err)
	return cfg
}

func TestCheckReportsPerCluster(t *testing.T) {
	cfg := checkConfig(t, "pw-one", "s3cret")
	var out bytes.Buffer
	code := runCheck(cfg, map[string]search.Searcher{"": okSearcher{}, "es-prod": failSearcher{status: 401}}, nil, &out)
	assert.Equal(t, 1, code)
	assert.Contains(t, out.String(), "ok   opensearch")
	assert.Contains(t, out.String(), "fail es-prod: status 401")
	assert.NotContains(t, out.String(), "s3cret")
}

func TestCheckListsTurnedOffClusters(t *testing.T) {
	cfg := checkConfig(t, "pw-one", "")
	var out bytes.Buffer
	code := runCheck(cfg, map[string]search.Searcher{"": okSearcher{}}, nil, &out)
	assert.Equal(t, 0, code)
	assert.Contains(t, out.String(), "ok   opensearch")
	assert.Contains(t, out.String(), "off  es-prod: no credentials")
}

// A cluster whose client cannot be built is a fail line on stdout; the
// check goes on with the other clusters.
func TestCheckReportsClientBuildError(t *testing.T) {
	t.Setenv("CHECK_OS_PW", "pw-one")
	t.Setenv("CHECK_ES_PW", "s3cret")
	dir := t.TempDir()
	envs := filepath.Join(dir, "envs.yaml")
	require.NoError(t, os.WriteFile(envs, []byte(`defaults: {repo: example-backend}
repos: {example-backend: {}}
envs:
  beta: {index: "app-logs*", namespace: example-beta}
  prod: {cluster: es-prod, index: "app-logs*", namespace: prod}
`), 0o600))
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(fmt.Sprintf(`opensearch: {url: "https://127.0.0.1:1", username: u, password_env: CHECK_OS_PW, ca_file: %s}
clusters:
  es-prod: {url: "https://127.0.0.1:1", username: ro, password_env: CHECK_ES_PW}
envs_file: %s
`, filepath.Join(dir, "missing-ca.pem"), envs)), 0o600))
	var out, errOut bytes.Buffer
	code := check([]string{"--config", cfgPath}, &out, &errOut)
	assert.Equal(t, 1, code)
	assert.Contains(t, out.String(), "fail opensearch: opensearch: read ca_file")
	assert.Contains(t, out.String(), "fail es-prod: ")
	assert.Empty(t, errOut.String())
	assert.NotContains(t, out.String(), "s3cret")
}
