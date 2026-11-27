package main

import (
	"context"
	"flag"
	"io"

	"github.com/apikdech/opensearch-mcp/mcpserve"
)

const defaultHealthURL = "http://127.0.0.1:8091/healthz"

// health checks a running server. The runtime image has no curl, so the
// Docker HEALTHCHECK uses this subcommand.
func health(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", defaultHealthURL, "health URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return mcpserve.Health(context.Background(), *url)
}
