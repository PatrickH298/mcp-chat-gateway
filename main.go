// Command mcp-chat-gateway stands between a chat application and a model with
// OpenAI's chat completions API, and gives the model tools from MCP servers
// that the application knows nothing about.
//
// It runs those tools itself. The application's own tools it leaves to the
// application, which keeps its permissions and approvals.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

const usage = `usage: mcp-chat-gateway [healthcheck | --version]

Without an argument, serves chat completions. Its settings are in the file
that GATEWAY_CONFIG names, described in README.md.
`

func run(args, environ []string, stdout, stderr io.Writer) int {
	command := ""
	if len(args) == 1 {
		command = args[0]
	}
	switch {
	case len(args) == 0, command == "healthcheck":
	case command == "--version":
		fmt.Fprintln(stdout, "mcp-chat-gateway", version)
		return 0
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}

	cfg, err := loadConfig(environ)
	if err != nil {
		fmt.Fprintln(stderr, "mcp-chat-gateway:", err)
		return 2
	}

	if command == "healthcheck" {
		if err := checkHealth(cfg.Listen); err != nil {
			fmt.Fprintln(stderr, "unhealthy:", err)
			return 1
		}
		return 0
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, cfg, log); err != nil {
		log.Error("stopped", "error", err)
		return 1
	}
	return 0
}

// serve answers requests until ctx ends.
func serve(ctx context.Context, cfg config, log *slog.Logger) error {
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           newGateway(cfg, log).handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       time.Minute,
		// No WriteTimeout: an answer takes as long as the model needs, and
		// ends when the application hangs up.
		IdleTimeout: 2 * time.Minute,
	}
	log.Info("serving", "version", version, "listen", listener.Addr().String(),
		"upstream", cfg.Upstream, "servers", len(cfg.Servers))

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	log.Info("stopping")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// checkHealth asks the server listening on the given address for /healthz.
// The image has no shell or curl, so its health check runs this program.
func checkHealth(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	client := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{}}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return nil
}
