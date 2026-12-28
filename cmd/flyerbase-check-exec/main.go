// Command flyerbase-check-exec is the check executor in a checker sandbox
// pod (issue #345; docs/problems.md, "The platform's checker"). It answers
// POST /v1/check from flyerbase-checker -runner sandbox, runs one phase of a
// check at a time in a fresh directory under -dir with the image's git and
// go, and answers with what it found: the gates' verdict, the report of the
// second run or of the hidden tests, or a spec's card. The pod is the
// isolation boundary: it has no network and no credentials, and it is
// discarded after one phase.
//
// $FLYERBASE_CHECK_MEMORY is how much memory the pod has, in bytes. Each program in it
// may use up to three quarters of that, so a test whose program takes ever more
// memory fails, where the pod would have gone and its check with it.
//
// $FLYERBASE_NODE_MODULES is the directory with the npm packages that the image has, for
// specs whose tests run in Node (problems.Checker.NodeModules).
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
	"strconv"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/problems"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("flyerbase-check-exec", "err", err)
		os.Exit(1)
	}
}

// memoryEnv is the environment variable with the memory that the pod has, in bytes. It isn't a
// flag, since an executor from before there was one would refuse that.
const memoryEnv = "FLYERBASE_CHECK_MEMORY"

// nodeEnv is the one with the directory of the npm packages.
const nodeEnv = "FLYERBASE_NODE_MODULES"

type config struct {
	addr, dir, warmCache, goCache string
	maxJob                        int64
	memory                        uint64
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
	if v := os.Getenv(memoryEnv); v != "" {
		var err error
		if c.memory, err = strconv.ParseUint(v, 10, 63); err != nil || c.memory == 0 {
			return c, fmt.Errorf("%s=%q: want a number of bytes", memoryEnv, v)
		}
	}
	return c, nil
}

const (
	// reserved is how much of its address space a Go program sets aside at its start and mostly
	// never uses, some 700 MB. The limit counts that too.
	reserved = 768 << 20
	// mostFile is how large a file in the pod may get. The largest that a check has is its
	// base's pack, which came with the request.
	mostFile = 2 * checker.DefaultMaxJob
)

// limits are what each program in the pod may use, by the memory that the pod has. The rest of
// that is for the others there.
func (c config) limits() (space, file uint64) {
	return c.memory/4*3 + reserved, uint64(max(mostFile, 2*c.maxJob))
}

func run(args []string) error {
	c, err := parse(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if c.memory > 0 {
		if err := hold(c.limits()); err != nil { // the checks work without
			slog.Warn("what each program may use has no limit", "err", err)
		}
	}
	e := &checker.Exec{Dir: c.dir, MaxJob: c.maxJob, WarmCache: c.warmCache, GoCache: c.goCache,
		Checker: problems.Checker{NodeModules: os.Getenv(nodeEnv)}}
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
