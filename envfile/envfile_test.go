package envfile

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeEnvFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "envs.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const envHead = `defaults: {repo: example-backend, version_json_path: "$.version_number", namespace_field: ns.kw, time_field: "@timestamp"}
repos: {example-backend: {}, example-frontend: {ref: main}}
envs:
`

func TestLoad(t *testing.T) {
	f, err := Load("testdata/envs.yaml")
	if err != nil {
		t.Fatal(err)
	}
	ui := f.Envs["app-staging"].Services["ui"]
	if ui.Health.URL != "https://staging.example.com/api/health" {
		t.Errorf("ui url = %q", ui.Health.URL)
	}
	if ui.Health.Version.JSONPath != "$.version_number" || ui.Repo != "example-backend" {
		t.Errorf("ui = %+v", ui)
	}
	if ui.Health.ExpectedStatus != 200 || ui.Health.Timeout == 0 {
		t.Errorf("health defaults not applied: %+v", ui.Health)
	}
	if got := f.Envs["app-prod"].Database; got != "" {
		t.Errorf("app-prod database = %q", got)
	}
	if got := f.Envs["app-staging"].NamespaceField; got != "kubernetes.namespace.keyword" {
		t.Errorf("namespace field = %q", got)
	}
	if got := f.Envs["app-staging"].TimeField; got != "@timestamp" {
		t.Errorf("time field = %q", got)
	}
	if !slices.Contains(f.Envs["app-staging"].Hosts(), "staging.example.com") {
		t.Errorf("hosts = %v", f.Envs["app-staging"].Hosts())
	}
}

func TestLoadNoHealth(t *testing.T) {
	f, err := Load("testdata/envs.yaml")
	if err != nil {
		t.Fatal(err)
	}
	svcs := f.Envs["app-dev"].Services
	if len(svcs) != 1 {
		t.Fatalf("services = %v", svcs)
	}
	app, ok := svcs["app"]
	if !ok || app.Repo != "example-backend" || app.Health.URL != "" {
		t.Errorf("app = %+v", app)
	}
}

func TestLoadMappingService(t *testing.T) {
	p := writeEnvFile(t, envHead+`  beta:
    index: i
    namespace: a
    health:
      be: {url: "https://be.example.com/h", repo: example-frontend, version: {header: X-V}}
`)
	f, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	be := f.Envs["beta"].Services["be"]
	if be.Repo != "example-frontend" || be.Health.Version.Header != "X-V" || be.Health.Version.JSONPath != "" {
		t.Errorf("be = %+v", be)
	}
}

func TestLoadUpstreamIsOtherEnvsNamespace(t *testing.T) {
	p := writeEnvFile(t, envHead+`  beta: {index: i, namespace: example-beta, upstream: [example-prod]}
  production: {index: i, namespace: example-prod}
`)
	_, err := Load(p)
	want := `upstream namespace "example-prod" is the namespace of env production`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestLoadSharedUpstreamAllowed(t *testing.T) {
	p := writeEnvFile(t, envHead+`  beta: {index: i, namespace: a, upstream: [example-worker-staging]}
  qa: {index: i, namespace: b, upstream: [example-worker-staging]}
`)
	if _, err := Load(p); err != nil {
		t.Fatal(err)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name, body, want string
	}{
		{"missing index", "  beta: {namespace: a}\n", "envs.beta.index is required"},
		{"missing namespace", "  beta: {index: i}\n", "envs.beta.namespace is required"},
		{"duplicate namespace", "  beta: {index: i, namespace: x}\n  qa: {index: i, namespace: x}\n",
			`namespace "x" is used by envs beta and qa`},
		{"upstream is own namespace", "  beta: {index: i, namespace: a, upstream: [a]}\n",
			"is the env's own namespace"},
		{"duplicate also_called", "  beta: {index: i, namespace: a, also_called: [sandbox]}\n  qa: {index: i, namespace: b, also_called: [sandbox]}\n",
			`also_called "sandbox" is used by envs beta and qa`},
		{"duplicate host", "  beta: {index: i, namespace: a, health: {ui: 'https://h.example.com/x'}}\n  qa: {index: i, namespace: b, health: {ui: 'https://H.example.com/y'}}\n",
			`host "h.example.com" is used by envs beta and qa`},
		{"unknown repo", "  beta: {index: i, namespace: a, health: {ui: {url: 'https://h.example.com/x', repo: nope}}}\n",
			`envs.beta.health.ui.repo "nope" is not in repos`},
		{"unknown key", "  beta: {index: i, namespace: a, nope: 1}\n", "field nope not found"},
		{"unknown health key", "  beta: {index: i, namespace: a, health: {ui: {url: 'https://h.example.com/x', nope: 1}}}\n", "field nope not found"},
		{"unknown version key", "  beta: {index: i, namespace: a, health: {ui: {url: 'https://h.example.com/x', version: {jsonpath: x}}}}\n", "field jsonpath not found"},
		{"bad url", "  beta: {index: i, namespace: a, health: {ui: 'not a url'}}\n",
			"envs.beta.health.ui.url must be an absolute http(s) URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeEnvFile(t, envHead+tt.body))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}

	t.Run("bad web_url", func(t *testing.T) {
		body := "defaults: {repo: example-backend}\nrepos: {example-backend: {web_url: 'github.com/org/example-backend'}}\nenvs:\n  beta: {index: i, namespace: a}\n"
		_, err := Load(writeEnvFile(t, body))
		want := "repos.example-backend.web_url must be an absolute http(s) URL"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
	})

	t.Run("no repo and no default", func(t *testing.T) {
		body := "repos: {example-backend: {}}\nenvs:\n  beta: {index: i, namespace: a, health: {ui: 'https://h.example.com/x'}}\n"
		_, err := Load(writeEnvFile(t, body))
		want := "envs.beta.health.ui: repo is required (set defaults.repo)"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
	})
	t.Run("no envs", func(t *testing.T) {
		_, err := Load(writeEnvFile(t, "repos: {example-backend: {}}\n"))
		if err == nil || !strings.Contains(err.Error(), "envs: at least one env is required") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		if _, err := Load(filepath.Join(t.TempDir(), "none.yaml")); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestLoadCluster(t *testing.T) {
	f, err := Load(writeEnvFile(t, envHead+`  elastic-prod: {cluster: es-prod, index: "app-logs*", namespace: example-es}
  beta: {index: "x-*", namespace: b}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Envs["elastic-prod"].Cluster; got != "es-prod" {
		t.Errorf("elastic-prod cluster = %q", got)
	}
	if got := f.Envs["beta"].Cluster; got != "" {
		t.Errorf("beta cluster = %q, want default", got)
	}
}

func TestLoadMessageField(t *testing.T) {
	f, err := Load(writeEnvFile(t, envHead+`  elastic-prod: {cluster: es-prod, index: "app-logs*", namespace: example-elastic-prod, message_field: log_text}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Envs["elastic-prod"].MessageField; got != "log_text" {
		t.Errorf("message_field = %q", got)
	}
}

func TestLoadSentry(t *testing.T) {
	f, err := Load(writeEnvFile(t, envHead+`  elastic-prod:
    index: "app-logs*"
    namespace: example-elastic-prod
    sentry:
      instance: sentry-example
      projects: {example-backend: example-production, example-frontend: production}
  beta: {index: "x-*", namespace: b}
`))
	if err != nil {
		t.Fatal(err)
	}
	s := f.Envs["elastic-prod"].Sentry
	if s == nil || s.Instance != "sentry-example" || s.Projects["example-frontend"] != "production" || len(s.Projects) != 2 {
		t.Fatalf("sentry = %+v", s)
	}
	if f.Envs["beta"].Sentry != nil {
		t.Errorf("beta sentry = %+v, want none", f.Envs["beta"].Sentry)
	}
}

func TestLoadSentryRejects(t *testing.T) {
	for _, tc := range []struct{ name, envs, want string }{
		{"no instance", `  a: {index: "x-*", namespace: a, sentry: {projects: {p: e}}}
`, "envs.a.sentry.instance is required"},
		{"no projects", `  a: {index: "x-*", namespace: a, sentry: {instance: i}}
`, "envs.a.sentry.projects"},
		{"empty environment", `  a: {index: "x-*", namespace: a, sentry: {instance: i, projects: {p: ""}}}
`, "envs.a.sentry.projects.p"},
		{"pair in two envs", `  a: {index: "x-*", namespace: a, sentry: {instance: i, projects: {p: beta}}}
  b: {index: "x-*", namespace: b, sentry: {instance: i, projects: {p: beta}}}
`, `project "p" with environment "beta" on sentry instance "i" is used by envs a and b`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeEnvFile(t, envHead+tc.envs))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	// The same project and environment on another instance is another pair.
	if _, err := Load(writeEnvFile(t, envHead+`  a: {index: "x-*", namespace: a, sentry: {instance: i, projects: {p: beta}}}
  b: {index: "x-*", namespace: b, sentry: {instance: j, projects: {p: beta}}}
`)); err != nil {
		t.Fatal(err)
	}
}
