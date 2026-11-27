// Command opensearch-mcp is a read-only log search MCP sidecar. Every query
// is forced into the env's index and namespaces.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apikdech/opensearch-mcp/mcpserve"
	"github.com/apikdech/opensearch-mcp/search"
	"github.com/apikdech/opensearch-mcp/secrets"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "health" {
		if err := health(os.Args[2:], os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "check" {
		os.Exit(check(os.Args[2:], os.Stdout, os.Stderr))
	}
	configPath := flag.String("config", "/etc/opensearch-mcp/config.yaml", "path to the opensearch-mcp YAML config")
	stdio := flag.Bool("stdio", false, "serve one MCP client on stdin/stdout (a local client such as Claude Code); no listen address or bearer token; a cluster without credentials is turned off")
	secretsPath := flag.String("secrets", "", "path to a chmod 600 KEY=VALUE file of environment variables (a value already in the environment wins)")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	if *secretsPath != "" {
		if err := secrets.Load(*secretsPath); err != nil {
			log.Error("load secrets", "err", err)
			os.Exit(1)
		}
	}
	cfg, err := search.LoadConfig(*configPath, search.LoadOptions{Lenient: *stdio})
	if err != nil {
		log.Error("load config", "err", err)
		os.Exit(1)
	}
	clusters := map[string]search.Searcher{}
	for _, name := range cfg.ActiveClusters() {
		client, err := search.NewClient(cfg.ClusterConfig(name), cfg.ClusterPassword(name), cfg.Limits.SearchTimeout)
		if err != nil {
			log.Error("opensearch client", "cluster", name, "err", err)
			os.Exit(1)
		}
		clusters[name] = client
	}
	srv := search.NewServer(cfg, clusters, time.Now, log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if *stdio {
		// stdout carries the protocol; logs stay on stderr.
		if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
			log.Error("stdio server failed", "err", err)
			os.Exit(1)
		}
		return
	}
	token, err := mcpserve.TokenFromEnv(cfg.TokenEnv)
	if err != nil {
		log.Error("token", "err", err)
		os.Exit(1)
	}
	h := mcpserve.NewHTTPHandler(srv, token, log)
	if err := mcpserve.Serve(ctx, cfg.Listen, h, log); err != nil {
		log.Error("server failed", "err", err)
		os.Exit(1)
	}
}
