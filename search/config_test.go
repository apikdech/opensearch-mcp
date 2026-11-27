package search

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apikdech/opensearch-mcp/envfile"
)

const testPW = "hunter2-distinct"

func writeCfg(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func wantLimits() Limits {
	return Limits{
		MaxWindow: 168 * time.Hour, MaxSize: 100, MaxMessageChars: 2000,
		MaxResultBytes: 102400, SearchTimeout: 20 * time.Second, MaxBuckets: 200,
	}
}

const envFileBody = `defaults: {repo: example-backend, version_json_path: "$.version_number", namespace_field: kubernetes.namespace.keyword, time_field: "@timestamp"}
repos: {example-backend: {}}
envs:
  beta:
    index: "example-eks-staging-*"
    namespace: example-beta
    upstream: [beta-worker]
  production:
    index: "example-eks-production-*"
    namespace: example-prod
`

// envsConfig writes the env file and a config that points at it.
func envsConfig(t *testing.T, extra string) string {
	t.Helper()
	envs := filepath.Join(t.TempDir(), "envs.yaml")
	if err := os.WriteFile(envs, []byte(envFileBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return writeCfg(t, fmt.Sprintf(`
listen: 127.0.0.1:8091
opensearch: {url: "https://os.example:9200", username: u, password_env: OPENSEARCH_PASSWORD}
envs_file: %s
%s`, envs, extra))
}

func TestLoadConfigEnvsFile(t *testing.T) {
	t.Setenv("OPENSEARCH_PASSWORD", testPW)
	c, err := LoadConfig(envsConfig(t, ""), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:8091" || c.TokenEnv != "OPENSEARCH_MCP_TOKEN" || c.Password() != testPW {
		t.Errorf("top-level fields: %+v", c)
	}
	if got := c.Envs["production"].Index; got != "example-eks-production-*" {
		t.Errorf("production index = %q", got)
	}
	want := EnvTarget{
		Index: "example-eks-staging-*", NamespaceField: "kubernetes.namespace.keyword", TimeField: "@timestamp",
		Namespace: "example-beta", Upstream: []string{"beta-worker"},
	}
	if !reflect.DeepEqual(c.Envs["beta"], want) {
		t.Errorf("beta = %+v", c.Envs["beta"])
	}
	if len(c.Envs) != 2 {
		t.Errorf("envs = %v", c.Envs)
	}
	if c.Limits != wantLimits() {
		t.Errorf("limits = %+v", c.Limits)
	}
	wantMarkers := []string{`'msg':`, `"msg":`, "error_message", "Error:", "Exception", "Traceback"}
	if !reflect.DeepEqual(c.ErrorMarkers, wantMarkers) {
		t.Errorf("error_markers = %q", c.ErrorMarkers)
	}
}

func TestLoadConfigNoEnvsFile(t *testing.T) {
	t.Setenv("OPENSEARCH_PASSWORD", testPW)
	_, err := LoadConfig(writeCfg(t, `
listen: 127.0.0.1:8091
opensearch: {url: "https://os.example:9200", username: u, password_env: OPENSEARCH_PASSWORD}
`), LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "envs_file is required") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadConfigRejectsProfiles(t *testing.T) {
	t.Setenv("OPENSEARCH_PASSWORD", testPW)
	_, err := LoadConfig(envsConfig(t, "profiles:\n  staging: {index: x-*, envs: {a: n1}}\n"), LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "field profiles not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadConfigEnvsFileMissing(t *testing.T) {
	t.Setenv("OPENSEARCH_PASSWORD", testPW)
	_, err := LoadConfig(writeCfg(t, `
listen: 127.0.0.1:8091
opensearch: {url: "https://os.example:9200", username: u, password_env: OPENSEARCH_PASSWORD}
envs_file: /nonexistent/envs.yaml
`), LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "envs_file") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadConfigRejects(t *testing.T) {
	cases := []struct {
		name, extra, unset, want string
	}{
		{"unknown key", "bogus: 1\n", "", "bogus"},
		{"old time_field", "time_field: ts\n", "", "time_field"},
		{"old namespace_field", "namespace_field: ns\n", "", "namespace_field"},
		{"password unset", "", "OPENSEARCH_PASSWORD", "OPENSEARCH_PASSWORD"},
		{"empty marker", "error_markers: [\"Error:\", \"\"]\n", "", "error_markers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OPENSEARCH_PASSWORD", testPW)
			if tc.unset != "" {
				os.Unsetenv(tc.unset)
			}
			_, err := LoadConfig(envsConfig(t, tc.extra), LoadOptions{})
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q lacks %q", err, tc.want)
			}
			if strings.Contains(err.Error(), testPW) {
				t.Errorf("error may leak password: %q", err)
			}
		})
	}
	t.Run("http url", func(t *testing.T) {
		t.Setenv("OPENSEARCH_PASSWORD", testPW)
		p := envsConfig(t, "")
		b, _ := os.ReadFile(p)
		os.WriteFile(p, []byte(strings.Replace(string(b), "https://", "http://", 1)), 0o600)
		if _, err := LoadConfig(p, LoadOptions{}); err == nil || !strings.Contains(err.Error(), "https") {
			t.Fatalf("err = %v", err)
		}
	})
}

const exampleEnvs = "../examples/envs.yaml"

func TestExampleEnvFile(t *testing.T) {
	f, err := envfile.Load(exampleEnvs)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"app-es-prod", "app-prod", "app-staging"}
	if got := f.EnvNames(); !reflect.DeepEqual(got, want) {
		t.Errorf("envs = %v, want %v", got, want)
	}
	if f.Envs["app-prod"].Database != "" {
		t.Error("app-prod has a database")
	}
	if c := f.Envs["app-es-prod"]; c.Cluster != "es-prod" || c.MessageField != "" || c.Database != "" {
		t.Errorf("app-es-prod = %+v", c)
	}
	if f.Envs["app-staging"].Database != "example_staging" {
		t.Errorf("app-staging database = %q", f.Envs["app-staging"].Database)
	}
}

func TestLoadConfigExample(t *testing.T) {
	t.Setenv("OPENSEARCH_PASSWORD", "s3cret")
	t.Setenv("ES_PROD_PASSWORD", "es-s3cret")
	raw, err := os.ReadFile("../examples/opensearch-mcp.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The example names the path inside the container; point it at the example env file.
	abs, err := filepath.Abs(exampleEnvs)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(raw), "/etc/opensearch-mcp/envs.yaml", abs, 1)
	if body == string(raw) {
		t.Fatal("the example has no envs_file: /etc/opensearch-mcp/envs.yaml")
	}
	c, err := LoadConfig(writeCfg(t, body), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:8091" || c.TokenEnv != "OPENSEARCH_MCP_TOKEN" {
		t.Errorf("top-level fields: %+v", c)
	}
	if c.Password() != "s3cret" {
		t.Error("password not resolved")
	}
	staging := EnvTarget{Index: "app-logs*", NamespaceField: "kubernetes.namespace.keyword",
		TimeField: "@timestamp", Namespace: "example-staging", Upstream: []string{"example-worker-staging"}}
	if !reflect.DeepEqual(c.Envs["app-staging"], staging) {
		t.Errorf("app-staging = %+v", c.Envs["app-staging"])
	}
	if c.ClusterPassword("es-prod") != "es-s3cret" || c.Envs["app-es-prod"].Cluster != "es-prod" {
		t.Error("es-prod cluster not resolved")
	}
	if c.Envs["app-prod"].Namespace != "example-prod" || len(c.Envs) != 3 {
		t.Errorf("envs = %+v", c.Envs)
	}
	if c.Limits != wantLimits() {
		t.Errorf("limits = %+v", c.Limits)
	}
	// The field names of the real index (checked against the production
	// index): container.name, not container_name; no pod name field.
	wantFields := []string{"@timestamp", "kubernetes.namespace", "kubernetes.container.name", "kubernetes.deployment.name", "otelTraceID", "level", "message"}
	if !slices.Equal(c.DefaultFields, wantFields) {
		t.Errorf("default_fields = %v, want %v", c.DefaultFields, wantFields)
	}
}

const clusterEnvFileBody = `defaults: {repo: example-backend, version_json_path: "$.version_number", namespace_field: kubernetes.namespace.keyword, time_field: "@timestamp"}
repos: {example-backend: {}}
envs:
  beta:
    index: "example-eks-staging-*"
    namespace: example-beta
  elastic-prod:
    cluster: es-prod
    index: "app-logs*"
    namespace: elastic-prod
`

// clusterConfig writes clusterEnvFileBody and a config with the given
// clusters block.
func clusterConfig(t *testing.T, clusters string) string {
	t.Helper()
	envs := filepath.Join(t.TempDir(), "envs.yaml")
	if err := os.WriteFile(envs, []byte(clusterEnvFileBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return writeCfg(t, fmt.Sprintf(`
listen: 127.0.0.1:8091
opensearch: {url: "https://os.example:9200", username: u, password_env: OPENSEARCH_PASSWORD}
envs_file: %s
%s`, envs, clusters))
}

const prodCluster = `clusters:
  es-prod: {url: "https://es.example:9243", username: ro, password_env: ES_PROD_PASSWORD}
`

func TestLoadConfigClusters(t *testing.T) {
	t.Setenv("OPENSEARCH_PASSWORD", testPW)
	t.Setenv("ES_PROD_PASSWORD", "es-prod-pw")
	c, err := LoadConfig(clusterConfig(t, prodCluster), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Envs["elastic-prod"].Cluster; got != "es-prod" {
		t.Errorf("elastic-prod cluster = %q", got)
	}
	if got := c.Envs["beta"].Cluster; got != "" {
		t.Errorf("beta cluster = %q", got)
	}
	if got := c.Clusters["es-prod"].URL; got != "https://es.example:9243" {
		t.Errorf("es-prod url = %q", got)
	}
	if c.ClusterPassword("es-prod") != "es-prod-pw" || c.ClusterPassword("") != testPW {
		t.Error("cluster passwords not resolved")
	}
}

func TestLoadConfigClustersReject(t *testing.T) {
	cases := []struct{ name, clusters, unset, want string }{
		{"unknown cluster", "", "", `envs.elastic-prod.cluster: unknown cluster "es-prod"`},
		{"cluster password unset", prodCluster, "ES_PROD_PASSWORD", "ES_PROD_PASSWORD"},
		{"cluster http url", strings.Replace(prodCluster, "https://", "http://", 1), "", "clusters.es-prod.url"},
		{"cluster no password_env", "clusters:\n  es-prod: {url: \"https://es.example:9243\", username: ro}\n", "", "clusters.es-prod.password_env"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OPENSEARCH_PASSWORD", testPW)
			t.Setenv("ES_PROD_PASSWORD", "es-prod-pw")
			if tc.unset != "" {
				os.Unsetenv(tc.unset)
			}
			_, err := LoadConfig(clusterConfig(t, tc.clusters), LoadOptions{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "es-prod-pw") {
				t.Errorf("error may leak password: %q", err)
			}
		})
	}
}

func TestExampleSecondClusterHealthUsesBuildID(t *testing.T) {
	f, err := envfile.Load(exampleEnvs)
	if err != nil {
		t.Fatal(err)
	}
	svcs := f.Envs["app-es-prod"].Services
	if len(svcs) != 1 {
		t.Fatalf("app-es-prod services = %v", svcs)
	}
	for name, s := range svcs {
		if s.Health.Version.JSONPath != "$.build_id" || s.Repo != "example-backend" {
			t.Errorf("app-es-prod.%s: version = %+v, repo = %q", name, s.Health.Version, s.Repo)
		}
	}
}

const lenientEnvFileBody = `defaults: {repo: example-backend, version_json_path: "$.version_number", namespace_field: kubernetes.namespace.keyword, time_field: "@timestamp"}
repos: {example-backend: {}}
envs:
  beta:
    index: "example-eks-staging-*"
    namespace: example-beta
  elastic-prod:
    cluster: es-prod
    index: "app-logs*"
    namespace: elastic-prod
`

// lenientConfig writes a config without listen. opensearch is the default
// cluster block ("" for none).
func lenientConfig(t *testing.T, opensearch string) string {
	t.Helper()
	envs := filepath.Join(t.TempDir(), "envs.yaml")
	if err := os.WriteFile(envs, []byte(lenientEnvFileBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return writeCfg(t, fmt.Sprintf("%senvs_file: %s\n%s", opensearch, envs, prodCluster))
}

const defaultBlock = "opensearch: {url: \"https://os.example:9200\", username: u, password_env: OPENSEARCH_PASSWORD}\n"

func TestLoadConfigLenientDropsClusterWithoutPassword(t *testing.T) {
	t.Setenv("OPENSEARCH_PASSWORD", testPW)
	t.Setenv("ES_PROD_PASSWORD", "")
	c, err := LoadConfig(lenientConfig(t, defaultBlock), LoadOptions{Lenient: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Envs["beta"]; !ok {
		t.Error("beta missing")
	}
	if _, ok := c.Envs["elastic-prod"]; ok {
		t.Error("elastic-prod should be dropped")
	}
	if got := c.Disabled(); !slices.Equal(got, []string{"es-prod"}) {
		t.Errorf("Disabled = %v", got)
	}
	if got := c.ActiveClusters(); !slices.Equal(got, []string{""}) {
		t.Errorf("ActiveClusters = %v", got)
	}
}

func TestLoadConfigLenientWithoutDefaultCluster(t *testing.T) {
	t.Setenv("ES_PROD_PASSWORD", "es-prod-pw")
	c, err := LoadConfig(lenientConfig(t, ""), LoadOptions{Lenient: true})
	if err != nil {
		t.Fatal(err)
	}
	names := sortedNames(c.Envs)
	if !slices.Equal(names, []string{"elastic-prod"}) {
		t.Errorf("envs = %v", names)
	}
	if got := c.Disabled(); !slices.Equal(got, []string{"opensearch"}) {
		t.Errorf("Disabled = %v", got)
	}
	if got := c.ActiveClusters(); !slices.Equal(got, []string{"es-prod"}) {
		t.Errorf("ActiveClusters = %v", got)
	}
}

func TestLoadConfigStrictStillRequiresListenAndPasswords(t *testing.T) {
	t.Setenv("OPENSEARCH_PASSWORD", testPW)
	t.Setenv("ES_PROD_PASSWORD", "es-prod-pw")
	_, err := LoadConfig(lenientConfig(t, defaultBlock), LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "listen is required") {
		t.Errorf("err = %v", err)
	}
}
