// Package app is the process skeleton shared by the manager and the agent.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Setup adds routes and starts background work bound to ctx. The returned
// function waits for that work to stop.
type Setup func(ctx context.Context, mux *http.ServeMux) (func(), error)

// Main runs the binary and returns its exit code. "healthcheck" as the first
// argument checks an already running process, so images need no curl.
func Main(name, addr string, args []string, setup Setup) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch {
	case len(args) == 0:
		err = serve(ctx, name, addr, setup)
	case len(args) == 1 && args[0] == "healthcheck":
		err = Check(ctx, addr)
	default:
		err = fmt.Errorf("usage: %s [healthcheck]", name)
	}
	if err != nil {
		slog.Error("failed", "component", name, "error", err)
		return 1
	}
	return 0
}

// Handler serves GET /healthz.
func Handler() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

func serve(ctx context.Context, name, addr string, setup Setup) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := Handler()
	wait, err := setup(ctx, mux)
	if err != nil {
		return err
	}
	defer func() { cancel(); wait() }()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	// long polls end with ctx, so shutdown does not wait for them
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	slog.Info("listening", "component", name, "addr", ln.Addr().String())

	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()

	select {
	case err = <-done:
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = srv.Shutdown(shutdown)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Check requests /healthz of the process listening on addr.
func Check(ctx context.Context, addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %s", resp.Status)
	}
	return nil
}

// Env returns the environment variable or a default.
func Env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
