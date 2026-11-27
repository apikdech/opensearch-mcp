// Package search implements opensearch-mcp: a read-only log search MCP
// sidecar. Every query is forced into the env's index and namespaces.
// This file is the YAML config loader.
package search

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/apikdech/opensearch-mcp/envfile"
)

const (
	defaultTokenEnv   = "OPENSEARCH_MCP_TOKEN"
	defaultQueryField = "message"

	defaultMaxWindow       = 168 * time.Hour
	defaultMaxSize         = 100
	defaultMaxMessageChars = 2000
	defaultMaxResultBytes  = 102400
	defaultSearchTimeout   = 20 * time.Second
	defaultMaxBuckets      = 200
)

// defaultErrorMarkers are the error markers in priority order.
var defaultErrorMarkers = []string{`'msg':`, `"msg":`, "error_message", "Error:", "Exception", "Traceback"}

// Config is opensearch-mcp's configuration. The envs come from the env file
// that EnvsFile names; they are not part of the YAML.
type Config struct {
	Listen        string   `yaml:"listen"`
	OpenSearch    OSConfig `yaml:"opensearch"`
	DefaultFields []string `yaml:"default_fields"` // search's default _source fields
	// QueryDefaultField is the field that query text without a field name
	// searches (query_string default_field). Default "message".
	QueryDefaultField string   `yaml:"query_default_field"`
	TokenEnv          string   `yaml:"token_env"`
	EnvsFile          string   `yaml:"envs_file"`
	Limits            Limits   `yaml:"limits"`
	ErrorMarkers      []string `yaml:"error_markers"` // case-sensitive, in priority order
	// Clusters are more log clusters, by name. An env picks one with its
	// cluster key in the env file; an env without it uses OpenSearch.
	Clusters  map[string]OSConfig  `yaml:"clusters"`
	Envs      map[string]EnvTarget `yaml:"-"`
	passwords map[string]string    // by cluster name; "" is OpenSearch
	disabled  map[string]bool      // lenient mode: clusters turned off; "" is OpenSearch
}

// LoadOptions tune LoadConfig.
type LoadOptions struct {
	// Lenient is for local stdio use: listen and token_env are not required,
	// and a cluster without a url or without its password is turned off with
	// a warning instead of failing the load.
	Lenient bool
}

// Disabled returns the names of the clusters that lenient loading turned off,
// sorted. The default cluster is reported as "opensearch".
func (c *Config) Disabled() []string {
	names := []string{}
	for n := range c.disabled {
		if n == "" {
			n = "opensearch"
		}
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ActiveClusters returns the clusters to connect to, with "" (the default
// OpenSearch) first and the others sorted. Clusters that lenient loading
// turned off are left out.
func (c *Config) ActiveClusters() []string {
	var names []string
	if !c.disabled[""] {
		names = append(names, "")
	}
	for _, n := range c.ClusterNames() {
		if !c.disabled[n] {
			names = append(names, n)
		}
	}
	return names
}

// EnvTarget is what the log tools search for one env: its index, its fields
// and its own and upstream namespaces. The env file loader has filled the
// field names with the file's defaults.
type EnvTarget struct {
	Index          string
	NamespaceField string
	TimeField      string
	Namespace      string
	Upstream       []string
	Cluster        string // a key of Config.Clusters; "" is OpenSearch
	// MessageField holds the log text: query text without a field name
	// searches it, search highlights it and returns it by default. "" means
	// message and query_default_field.
	MessageField string
}

// OSConfig locates the OpenSearch cluster. The password comes from PasswordEnv.
type OSConfig struct {
	URL         string `yaml:"url"`
	Username    string `yaml:"username"`
	PasswordEnv string `yaml:"password_env"`
	CAFile      string `yaml:"ca_file"`
}

// Limits bound the cost and size of every search.
type Limits struct {
	MaxWindow       time.Duration `yaml:"max_window"`
	MaxSize         int           `yaml:"max_size"`
	MaxMessageChars int           `yaml:"max_message_chars"`
	MaxResultBytes  int           `yaml:"max_result_bytes"`
	SearchTimeout   time.Duration `yaml:"search_timeout"`
	MaxBuckets      int           `yaml:"max_buckets"`
}

// Password returns the OpenSearch password resolved at load time.
func (c *Config) Password() string { return c.passwords[""] }

// ClusterPassword returns the password of the named cluster resolved at load
// time; "" is OpenSearch.
func (c *Config) ClusterPassword(name string) string { return c.passwords[name] }

// ClusterNames returns the names of the extra clusters, sorted.
func (c *Config) ClusterNames() []string { return sortedNames(c.Clusters) }

// ClusterConfig returns the named cluster; "" is OpenSearch.
func (c *Config) ClusterConfig(name string) OSConfig {
	if name == "" {
		return c.OpenSearch
	}
	return c.Clusters[name]
}

// LoadConfig reads, defaults and validates the YAML file at path and resolves
// the OpenSearch password from the environment. Errors name fields and env
// vars, never values.
func LoadConfig(path string, opts LoadOptions) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("search config: %w", err)
	}
	defer f.Close()

	var cfg Config
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("search config %s: %w", path, err)
	}
	cfg.applyDefaults()
	if err := cfg.validateAndResolve(opts); err != nil {
		return nil, fmt.Errorf("search config %s: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.TokenEnv == "" {
		c.TokenEnv = defaultTokenEnv
	}
	if c.QueryDefaultField == "" {
		c.QueryDefaultField = defaultQueryField
	}
	if len(c.ErrorMarkers) == 0 {
		c.ErrorMarkers = append([]string(nil), defaultErrorMarkers...)
	}
	l := &c.Limits
	if l.MaxWindow == 0 {
		l.MaxWindow = defaultMaxWindow
	}
	if l.MaxSize == 0 {
		l.MaxSize = defaultMaxSize
	}
	if l.MaxMessageChars == 0 {
		l.MaxMessageChars = defaultMaxMessageChars
	}
	if l.MaxResultBytes == 0 {
		l.MaxResultBytes = defaultMaxResultBytes
	}
	if l.SearchTimeout == 0 {
		l.SearchTimeout = defaultSearchTimeout
	}
	if l.MaxBuckets == 0 {
		l.MaxBuckets = defaultMaxBuckets
	}
}

func (c *Config) validateAndResolve(opts LoadOptions) error {
	c.disabled = map[string]bool{}
	if c.Listen == "" && !opts.Lenient {
		return errors.New("listen is required")
	}
	if !opts.Lenient || c.OpenSearch.URL != "" {
		if err := validateCluster("opensearch", c.OpenSearch); err != nil {
			return err
		}
	}
	for _, name := range sortedNames(c.Clusters) {
		if name == "" {
			return errors.New("clusters: a cluster name is empty")
		}
		if opts.Lenient && c.Clusters[name].URL == "" {
			continue
		}
		if err := validateCluster("clusters."+name, c.Clusters[name]); err != nil {
			return err
		}
	}
	l := c.Limits
	if l.MaxWindow < 0 || l.MaxSize < 0 || l.MaxMessageChars < 0 || l.MaxResultBytes < 0 || l.SearchTimeout < 0 || l.MaxBuckets < 0 {
		return errors.New("limits must be positive")
	}
	for _, m := range c.ErrorMarkers {
		if m == "" {
			return errors.New("error_markers: a marker is empty")
		}
	}
	if c.EnvsFile == "" {
		return errors.New("envs_file is required")
	}
	file, err := envfile.Load(c.EnvsFile)
	if err != nil {
		return fmt.Errorf("envs_file: %w", err)
	}
	c.Envs = make(map[string]EnvTarget, len(file.Envs))
	for name, e := range file.Envs {
		c.Envs[name] = EnvTarget{
			Index:          e.Index,
			NamespaceField: e.NamespaceField,
			TimeField:      e.TimeField,
			Namespace:      e.Namespace,
			Upstream:       append([]string(nil), e.Upstream...),
			Cluster:        e.Cluster,
			MessageField:   e.MessageField,
		}
	}
	for _, name := range sortedNames(c.Envs) {
		if cl := c.Envs[name].Cluster; cl != "" {
			if _, ok := c.Clusters[cl]; !ok {
				return fmt.Errorf("envs_file: envs.%s.cluster: unknown cluster %q; clusters: %s", name, cl, strings.Join(sortedNames(c.Clusters), ", "))
			}
		}
	}

	c.passwords = map[string]string{}
	if err := c.resolvePassword("opensearch", "", c.OpenSearch, opts); err != nil {
		return err
	}
	for _, name := range sortedNames(c.Clusters) {
		if err := c.resolvePassword("clusters."+name, name, c.Clusters[name], opts); err != nil {
			return err
		}
	}
	for name, e := range c.Envs {
		if c.disabled[e.Cluster] {
			delete(c.Envs, name)
		}
	}
	return nil
}

// validateCluster checks the URL and password_env of the cluster at path p.
func validateCluster(p string, o OSConfig) error {
	u, err := url.Parse(o.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("%s.url must be an https URL with a host", p)
	}
	if o.PasswordEnv == "" {
		return fmt.Errorf("%s.password_env is required", p)
	}
	return nil
}

// resolvePassword reads the password of the cluster at path p. In lenient
// mode a cluster without a url or without its password is turned off and one
// warning names the cluster and the variable, never a value.
func (c *Config) resolvePassword(p, name string, o OSConfig, opts LoadOptions) error {
	if opts.Lenient && o.URL == "" {
		c.disable(name, fmt.Sprintf("%s.url is empty", p))
		return nil
	}
	pw := os.Getenv(o.PasswordEnv)
	if pw == "" {
		if opts.Lenient {
			c.disable(name, fmt.Sprintf("environment variable %s is unset or empty", o.PasswordEnv))
			return nil
		}
		return fmt.Errorf("%s.password_env: environment variable %s is unset or empty", p, o.PasswordEnv)
	}
	c.passwords[name] = pw
	return nil
}

func (c *Config) disable(name, why string) {
	c.disabled[name] = true
	label := name
	if label == "" {
		label = "opensearch"
	}
	fmt.Fprintf(os.Stderr, "opensearch-mcp: cluster %s is turned off: %s\n", label, why)
}

func sortedNames[V any](m map[string]V) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
