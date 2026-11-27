// Package mcpserve holds the HTTP plumbing of an MCP server: bearer auth,
// health check and graceful serving.
package mcpserve

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	minTokenLen     = 32
	maxBodyBytes    = 1 << 20 // 1 MiB
	shutdownTimeout = 5 * time.Second
)

// TokenFromEnv reads the bearer token from the named variable. Errors name
// the variable and never contain its value.
func TokenFromEnv(name string) (string, error) {
	tok := os.Getenv(name)
	if tok == "" {
		return "", fmt.Errorf("set %s to a bearer token of at least %d characters (for example: openssl rand -hex 32)", name, minTokenLen)
	}
	if len(tok) < minTokenLen {
		return "", fmt.Errorf("the token in %s is too short: it must have at least %d characters", name, minTokenLen)
	}
	return tok, nil
}

// NewHTTPHandler serves /mcp (bearer auth, then server) and GET /healthz (no
// auth).
//
// The handler is stateless. In stateless mode the SDK answers GET and DELETE
// on /mcp with 405.
func NewHTTPHandler(server *mcp.Server, token string, log *slog.Logger) http.Handler {
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		MaxRequestBodyBytes: maxBodyBytes,
	})
	want := sha256.Sum256([]byte(token))
	authed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The auth scheme is case-insensitive (RFC 7235).
		scheme, got, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		ok = ok && strings.EqualFold(scheme, "Bearer")
		sum := sha256.Sum256([]byte(got))
		if !ok || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			// Never log the presented token.
			log.Warn("unauthorized request", "method", r.Method, "path", r.URL.Path, "remote", r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	})

	mux := http.NewServeMux()
	mux.Handle("/mcp", authed)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "ok\n")
	})
	return mux
}

// Serve listens on addr until ctx is done, then shuts down gracefully.
//
// WriteTimeout is unset on purpose: a tool call can run for a long time and
// would be cut by it.
func Serve(ctx context.Context, addr string, h http.Handler, log *slog.Logger) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	hs := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
	log.Info("listening", "addr", ln.Addr().String())
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		hs.Close()
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// healthClient ignores HTTP(S)_PROXY: the check must dial the sidecar itself.
var healthClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{Transport: tr}
}()

// Health GETs url and returns nil on 200. The runtime images have no curl,
// so the Docker HEALTHCHECK uses a subcommand built on this.
func Health(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}
	resp, err := healthClient.Do(req)
	if err != nil {
		return fmt.Errorf("health check failed: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health check failed: status %d", resp.StatusCode)
	}
	return nil
}
