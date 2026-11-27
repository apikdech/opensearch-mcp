package envfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// File is the env file. Several tools can share one file; each reads the keys
// it needs.
type File struct {
	Defaults Defaults        `yaml:"defaults"`
	Repos    map[string]Repo `yaml:"repos"`
	Envs     map[string]Env  `yaml:"envs"`
}

// Defaults fills the fields an env or a service leaves out.
type Defaults struct {
	Repo            string `yaml:"repo"`
	VersionJSONPath string `yaml:"version_json_path"`
	NamespaceField  string `yaml:"namespace_field"`
	TimeField       string `yaml:"time_field"`
}

// Env is one environment of the env file.
type Env struct {
	AlsoCalled []string `yaml:"also_called"`
	// Cluster names the log cluster of opensearch-mcp (its clusters key).
	// "" is its default opensearch cluster. The log search does not use it.
	Cluster string `yaml:"cluster"`
	// MessageField is the field that holds the log text, for opensearch-mcp.
	// "" means its default (message).
	MessageField   string             `yaml:"message_field"`
	Index          string             `yaml:"index"`
	Namespace      string             `yaml:"namespace"`
	Upstream       []string           `yaml:"upstream"`
	Database       string             `yaml:"database"`
	NamespaceField string             `yaml:"namespace_field"` // "" means defaults
	TimeField      string             `yaml:"time_field"`      // "" means defaults
	Services       map[string]Service `yaml:"health"`
	// Sentry says where sentry-mcp finds the env's errors and traces. nil
	// means the env has no Sentry. The log search does not use it.
	Sentry *Sentry `yaml:"sentry"`
}

// Sentry maps an env to Sentry: an instance of the sentry-mcp
// config, and each Sentry project of the env with the Sentry environment
// its events carry in this env (projects can tag one env differently).
type Sentry struct {
	Instance string            `yaml:"instance"`
	Projects map[string]string `yaml:"projects"`
}

// Service is a deployed service: its repo and the health target that
// reports the deployed commit. The target may have no URL.
type Service struct {
	Repo   string
	Health HealthTarget
}

// noHealthService is the service name of an env that has no health entry.
const noHealthService = "app"

// UnmarshalYAML reads a scalar as the health URL, or a mapping with the keys
// url, repo, version, expected_status, timeout and headers.
func (s *Service) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		var u string
		if err := n.Decode(&u); err != nil {
			return err
		}
		*s = Service{Health: HealthTarget{URL: u}}
		return nil
	case yaml.MappingNode:
		// Node.Decode is not strict, so decode a copy of the node again
		// through a strict decoder. This rejects unknown keys at every depth.
		data, err := yaml.Marshal(n)
		if err != nil {
			return err
		}
		var raw struct {
			Repo         string `yaml:"repo"`
			HealthTarget `yaml:",inline"`
		}
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&raw); err != nil {
			return fmt.Errorf("line %d: health entry: %w", n.Line, err)
		}
		*s = Service{Repo: raw.Repo, Health: raw.HealthTarget}
		return nil
	}
	return fmt.Errorf("line %d: a health entry must be a URL or a mapping", n.Line)
}

// Load reads and validates the env file at path.
func Load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read env file: %w", err)
	}
	f := &File{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(f); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse env file %s: %w", path, err)
	}
	f.applyDefaults()
	if err := f.validate(); err != nil {
		return nil, fmt.Errorf("invalid env file %s: %w", path, err)
	}
	return f, nil
}

func (f *File) applyDefaults() {
	for name, env := range f.Envs {
		if env.NamespaceField == "" {
			env.NamespaceField = f.Defaults.NamespaceField
		}
		if env.TimeField == "" {
			env.TimeField = f.Defaults.TimeField
		}
		if len(env.Services) == 0 {
			env.Services = map[string]Service{noHealthService: {Repo: f.Defaults.Repo}}
		}
		for svcName, svc := range env.Services {
			if svc.Repo == "" {
				svc.Repo = f.Defaults.Repo
			}
			if svc.Health.URL != "" {
				applyHealthDefaults(&svc.Health)
				if v := &svc.Health.Version; v.JSONPath == "" && v.Header == "" && v.Regex == "" {
					v.JSONPath = f.Defaults.VersionJSONPath
				}
			}
			env.Services[svcName] = svc
		}
		f.Envs[name] = env
	}
}

// EnvNames returns the env names, sorted.
func (f *File) EnvNames() []string { return sortedKeys(f.Envs) }

// Hosts returns the lower-cased hosts of the health URLs of the env, sorted
// and unique.
func (e Env) Hosts() []string {
	var hosts []string
	for _, svc := range e.Services {
		u, err := url.Parse(svc.Health.URL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		hosts = append(hosts, strings.ToLower(u.Hostname()))
	}
	sort.Strings(hosts)
	return slices.Compact(hosts)
}

func (f *File) validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if len(f.Envs) == 0 {
		add("envs: at least one env is required")
	}
	for _, name := range sortedKeys(f.Repos) {
		if w := f.Repos[name].WebURL; w != "" {
			if u, err := url.Parse(w); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				add("repos.%s.web_url must be an absolute http(s) URL, got %q", name, w)
			}
		}
	}
	names := f.EnvNames()
	nsOwner := map[string]string{} // first env (sorted) that owns a namespace
	for _, name := range names {
		if ns := f.Envs[name].Namespace; ns != "" && nsOwner[ns] == "" {
			nsOwner[ns] = name
		}
	}
	aliasOwner := map[string]string{}
	hostOwner := map[string]string{}
	sentryOwner := map[[3]string]string{} // (instance, project, environment) -> env
	for _, name := range names {
		env := f.Envs[name]
		p := "envs." + name
		if env.Index == "" {
			add("%s.index is required", p)
		}
		switch {
		case env.Namespace == "":
			add("%s.namespace is required", p)
		case nsOwner[env.Namespace] != name:
			add("%s.namespace: namespace %q is used by envs %s and %s", p, env.Namespace, nsOwner[env.Namespace], name)
		}
		for _, up := range env.Upstream {
			switch owner := nsOwner[up]; {
			case up == env.Namespace:
				add("%s.upstream: upstream namespace %q is the env's own namespace", p, up)
			case owner != "":
				add("%s.upstream: upstream namespace %q is the namespace of env %s", p, up, owner)
			}
		}
		for _, a := range env.AlsoCalled {
			if other, ok := aliasOwner[a]; ok && other != name {
				add("%s.also_called: also_called %q is used by envs %s and %s", p, a, other, name)
			} else {
				aliasOwner[a] = name
			}
		}
		for _, svcName := range sortedKeys(env.Services) {
			svc := env.Services[svcName]
			sp := p + ".health." + svcName
			if svc.Repo == "" {
				add("%s: repo is required (set defaults.repo)", sp)
			} else if _, ok := f.Repos[svc.Repo]; !ok {
				add("%s.repo %q is not in repos", sp, svc.Repo)
			}
			if svc.Health.URL == "" && svcName == noHealthService {
				continue // an env without health: no URL to check
			}
			for _, e := range validateHealth(sp, svc.Health) {
				add("%s", e)
			}
		}
		if s := env.Sentry; s != nil {
			switch {
			case s.Instance == "":
				add("%s.sentry.instance is required", p)
			case len(s.Projects) == 0:
				add("%s.sentry.projects: at least one project is required", p)
			}
			for _, proj := range sortedKeys(s.Projects) {
				envName := s.Projects[proj]
				if proj == "" || envName == "" {
					add("%s.sentry.projects.%s: project and environment are required", p, proj)
					continue
				}
				// One (instance, project, environment) names one env, so a
				// Sentry link maps back to exactly one env.
				k := [3]string{s.Instance, proj, envName}
				if other, ok := sentryOwner[k]; ok && other != name {
					add("%s.sentry: project %q with environment %q on sentry instance %q is used by envs %s and %s", p, proj, envName, s.Instance, other, name)
				} else {
					sentryOwner[k] = name
				}
			}
		}
		for _, h := range env.Hosts() {
			if other, ok := hostOwner[h]; ok && other != name {
				add("%s.health: host %q is used by envs %s and %s", p, h, other, name)
			} else {
				hostOwner[h] = name
			}
		}
	}
	return errors.Join(errs...)
}
