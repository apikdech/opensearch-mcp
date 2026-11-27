package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/apikdech/opensearch-mcp/search"
	"github.com/apikdech/opensearch-mcp/secrets"
)

const checkTimeout = 15 * time.Second

// check loads the config leniently, builds a client per enabled cluster and
// tests each one. It returns the process exit code.
func check(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "/etc/opensearch-mcp/config.yaml", "path to the opensearch-mcp YAML config")
	secretsPath := fs.String("secrets", "", "path to a chmod 600 KEY=VALUE file of environment variables")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *secretsPath != "" {
		if err := secrets.Load(*secretsPath); err != nil {
			fmt.Fprintln(stderr, "load secrets:", err)
			return 1
		}
	}
	cfg, err := search.LoadConfig(*configPath, search.LoadOptions{Lenient: true})
	if err != nil {
		fmt.Fprintln(stderr, "load config:", err)
		return 1
	}
	clusters, buildErrs := buildClients(cfg)
	return runCheck(cfg, clusters, buildErrs, stdout)
}

// buildClients builds a client per enabled cluster. A cluster whose client
// cannot be built is in the error map instead, so the check reports it and
// goes on with the other clusters.
func buildClients(cfg *search.Config) (map[string]search.Searcher, map[string]error) {
	clusters := map[string]search.Searcher{}
	errs := map[string]error{}
	for _, name := range cfg.ActiveClusters() {
		client, err := search.NewClient(cfg.ClusterConfig(name), cfg.ClusterPassword(name), cfg.Limits.SearchTimeout)
		if err != nil {
			errs[name] = err
			continue
		}
		clusters[name] = client
	}
	return clusters, errs
}

func clusterLabel(name string) string {
	if name == "" {
		return "opensearch"
	}
	return name
}

// runCheck searches once on each enabled cluster and prints one line per
// cluster: "ok   <name>" or "fail <name>: <reason>", then "off  <name>: no
// credentials" for each cluster that is turned off. buildErrs holds the
// clusters whose client could not be built. It returns 0 when every enabled
// cluster answers, otherwise 1.
func runCheck(cfg *search.Config, clusters map[string]search.Searcher, buildErrs map[string]error, out io.Writer) int {
	code := 0
	for _, name := range cfg.ActiveClusters() {
		label := clusterLabel(name)
		if err := buildErrs[name]; err != nil {
			fmt.Fprintf(out, "fail %s: %s\n", label, failReason(err))
			code = 1
			continue
		}
		s, ok := clusters[name]
		if !ok {
			fmt.Fprintf(out, "fail %s: no client\n", label)
			code = 1
			continue
		}
		index := ""
		for _, env := range sortedEnvNames(cfg, name) {
			index = cfg.Envs[env].Index
			break
		}
		if index == "" {
			fmt.Fprintf(out, "fail %s: no env uses this cluster\n", label)
			code = 1
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
		_, err := s.Search(ctx, index, map[string]any{"size": 0})
		cancel()
		if err != nil {
			fmt.Fprintf(out, "fail %s: %s\n", label, failReason(err))
			code = 1
			continue
		}
		fmt.Fprintf(out, "ok   %s\n", label)
	}
	for _, name := range cfg.Disabled() {
		fmt.Fprintf(out, "off  %s: no credentials\n", name)
	}
	return code
}

// sortedEnvNames returns the names of the envs on one cluster, sorted.
func sortedEnvNames(cfg *search.Config, cluster string) []string {
	var names []string
	for n, e := range cfg.Envs {
		if e.Cluster == cluster {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// failReason names an HTTP failure by its status code; the client already
// scrubs the password from other errors.
func failReason(err error) string {
	var se *search.StatusError
	if errors.As(err, &se) {
		return fmt.Sprintf("status %d", se.Status)
	}
	return err.Error()
}
