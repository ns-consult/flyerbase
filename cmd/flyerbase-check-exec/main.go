// Command flyerbase-check-exec is the check executor in a checker sandbox
// pod (issue #345; docs/problems.md, "The platform's checker"). It answers
// POST /v1/check from flyerbase-checker -runner sandbox, runs one phase of a
// check at a time in a fresh directory under -dir with the image's git and
// go, and answers with what it found: the gates' verdict, the report of the
// second run or of the hidden tests, or a spec's card. The pod is the
// isolation boundary: it has no network and no credentials, and it is
// discarded after one phase.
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
	"path/filepath"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/internal/checker"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("flyerbase-check-exec", "err", err)
		os.Exit(1)
	}
}

type config struct {
	addr, dir, warmCache, goCache string
	maxJob                        int64
}

func parse(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("flyerbase-check-exec", flag.ContinueOnError)
	fs.StringVar(&c.addr, "addr", ":8888", "listen address")
	fs.StringVar(&c.dir, "dir", os.TempDir(), "where each check gets its directory")
	fs.StringVar(&c.warmCache, "warm-cache", "", "a Go build cache that the checks' own, at $GOCACHE, starts off with; it is only read")
	fs.Int64Var(&c.maxJob, "max-job", checker.DefaultMaxJob, "largest check request, in bytes: the base's pack, the patch and the spec's files")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if st, err := os.Stat(c.dir); err != nil || !st.IsDir() {
		return c, fmt.Errorf("-dir %q is not a directory", c.dir)
	}
	if c.warmCache != "" {
		if st, err := os.Stat(c.warmCache); err != nil || !st.IsDir() {
			return c, fmt.Errorf("-warm-cache %q is not a directory", c.warmCache)
		}
		if c.goCache = os.Getenv("GOCACHE"); !filepath.IsAbs(c.goCache) {
			return c, errors.New("-warm-cache needs GOCACHE, the checks' own build cache")
		}
	}
	if c.maxJob <= 0 {
		return c, fmt.Errorf("-max-job %d: want a positive size", c.maxJob)
	}
	return c, nil
}

func run(args []string) error {
	c, err := parse(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	e := &checker.Exec{Dir: c.dir, MaxJob: c.maxJob, WarmCache: c.warmCache, GoCache: c.goCache}
	// No read or write timeout beyond the header: a check lasts as long as
	// its spec's timeout and the build allow.
	srv := &http.Server{Addr: c.addr, Handler: e.Handler(), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	slog.Info("listening", "addr", c.addr, "dir", c.dir)
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}
