// Command flyerbase-sandbox-exec is the executor inside a sandbox pod
// (ADR-0012): it answers POST /v1/run from flyerbase-sandbox, runs one
// program at a time with python3, node or bash in a fresh directory under
// -dir, and reports exit code, output and duration. The pod is the
// isolation boundary; this binary only bounds time and output.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/internal/sandbox"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("flyerbase-sandbox-exec", "err", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("flyerbase-sandbox-exec", flag.ContinueOnError)
	addr := fs.String("addr", ":8888", "listen address")
	dir := fs.String("dir", os.TempDir(), "where each run gets its working directory")
	maxTimeout := fs.Duration("max-timeout", sandbox.Defaults.MaxTimeout, "longest run accepted")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if st, err := os.Stat(*dir); err != nil || !st.IsDir() {
		return fmt.Errorf("-dir %q is not a directory", *dir)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	r := &sandbox.Runner{Dir: *dir, Limits: sandbox.Limits{MaxTimeout: *maxTimeout}}
	// No read timeout beyond the header: a run lasts up to max-timeout.
	srv := &http.Server{Addr: *addr, Handler: r.Handler(), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	slog.Info("listening", "addr", *addr, "dir", *dir)
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}
