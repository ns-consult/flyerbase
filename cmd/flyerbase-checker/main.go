// Command flyerbase-checker is the platform's checker for shared problems
// (issue #345; docs/problems.md, "The platform's checker"). It checks each
// hand-in to the problems it serves against the spec the hand-in names,
// and records the verdict with its own workload token, which needs the
// checker role. Hand-ins are pull requests on one repository, checked
// against the head of its branch.
//
// -runner local runs each check in this process, so a hand-in's code runs
// next to the checker's credentials: it is for local development only.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		slog.Error("flyerbase-checker", "err", err)
		os.Exit(1)
	}
}

type config struct {
	addr, dataURL, authURL, saToken string
	trustHeader                     bool
	problems, protect               []string
	repo                            checker.Repo
	runner                          string
	poll, retry                     time.Duration
	once                            bool
}

func parse(args []string) (config, error) {
	fs := flag.NewFlagSet("flyerbase-checker", flag.ContinueOnError)
	var c config
	var problemList string
	fs.StringVar(&c.addr, "addr", ":8080", "listen address for /healthz and /metrics")
	fs.StringVar(&c.dataURL, "data", "http://flyerbase-data:8080", "Data API base URL")
	fs.StringVar(&c.authURL, "auth", "", "Auth API base URL, where the checker exchanges its service account token for its workload token, which needs the checker role")
	fs.StringVar(&c.saToken, "sa-token", "/var/run/secrets/flyerbase/token", "projected service account token (audience flyerbase-auth)")
	fs.BoolVar(&c.trustHeader, "trust-payload-header", false, "without -auth, send the checker's claims unsigned in X-Jwt-Payload (tests and local development only)")
	fs.StringVar(&problemList, "problems", "", "comma-separated ids of the problems whose hand-ins to check")
	fs.StringVar(&c.repo.URL, "repository", "", "the repository whose pull requests are the hand-ins, such as https://github.com/ns-consult/flyerbase")
	fs.StringVar(&c.repo.Remote, "remote", "", "where git fetches the repository from (default: -repository with .git)")
	fs.StringVar(&c.repo.Branch, "branch", "main", "the branch pull requests merge into, which hand-ins are checked against")
	fs.StringVar(&c.repo.Dir, "mirror", filepath.Join(os.TempDir(), "flyerbase-checker", "mirror"), "directory for the repository's local mirror")
	fs.StringVar(&c.runner, "runner", "", `where checks run: "local", in this process (local development only)`)
	fs.Func("protect", "a path no hand-in may change, as a glob such as problems/**; repeatable", func(s string) error {
		c.protect = append(c.protect, s)
		return nil
	})
	fs.DurationVar(&c.poll, "poll", 30*time.Second, "time between looks for hand-ins with no verdict")
	fs.DurationVar(&c.retry, "retry", time.Minute, "first wait before a check that couldn't run is tried again; it doubles up to an hour")
	fs.BoolVar(&c.once, "once", false, "check the hand-ins waiting now, print how many verdicts were recorded, and exit")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	for _, p := range strings.Split(problemList, ",") {
		if p = strings.TrimSpace(p); p != "" {
			c.problems = append(c.problems, p)
		}
	}
	u, err := url.Parse(c.repo.URL)
	switch {
	case fs.NArg() > 0:
		return c, fmt.Errorf("unexpected arguments %q", fs.Args())
	case len(c.problems) == 0:
		return c, errors.New("set -problems, the problems whose hand-ins to check")
	case err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return c, fmt.Errorf("-repository %q: want the https address of a repository", c.repo.URL)
	case c.runner != "local":
		return c, fmt.Errorf(`-runner %q: only "local" runs checks so far, in this process, for local development`, c.runner)
	case c.authURL == "" && !c.trustHeader:
		return c, errors.New("set -auth, the Auth API that gives the checker its workload token, or -trust-payload-header for local development")
	case c.poll <= 0 || c.retry <= 0:
		return c, fmt.Errorf("-poll %s and -retry %s must be positive", c.poll, c.retry)
	}
	return c, nil
}

// checkerAuth sets the checker's own credentials on its Data API calls:
// its workload token from the Auth API, exchanged for its service account
// token, or, in local development, unsigned workload claims with the
// checker role.
func checkerAuth(c config) func(*http.Request) error {
	if c.trustHeader && c.authURL == "" {
		claims, _ := json.Marshal(caller.Claims{Sub: "flyerbase-checker", Kind: "workload", Roles: []string{"checker"}})
		payload := base64.RawURLEncoding.EncodeToString(claims)
		return func(r *http.Request) error { r.Header.Set(caller.PayloadHeader, payload); return nil }
	}
	tokens := &agent.AuthTokens{URL: c.authURL, ServiceAccountTokenFile: c.saToken}
	return func(r *http.Request) error {
		cr, err := tokens.For(r.Context(), nil, false)
		if err != nil {
			return fmt.Errorf("the checker's workload token: %w", err)
		}
		cr.Apply(r)
		return nil
	}
}

func worker(c config) *checker.Worker {
	repo := c.repo
	return &checker.Worker{
		Data:      desk.Client{URL: c.dataURL, Auth: checkerAuth(c)},
		Repo:      &repo,
		Runner:    checker.Local{Checker: problems.Checker{}},
		Problems:  c.problems,
		Protected: c.protect,
		Retry:     c.retry,
	}
}

func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return mux
}

func run(args []string, stdout io.Writer) error {
	c, err := parse(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	slog.Warn("the local runner runs each hand-in's code in this process, next to the checker's credentials: use it for local development only")
	w := worker(c)
	if c.once {
		n, err := w.Once(ctx)
		_, _ = fmt.Fprintf(stdout, "recorded %d %s\n", n, map[bool]string{true: "verdict", false: "verdicts"}[n == 1])
		return err
	}
	shutdown, err := telemetry.Setup(ctx, "flyerbase-checker")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	srv := &http.Server{Addr: c.addr, Handler: handler(), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	go w.Run(ctx, c.poll)
	slog.Info("checking hand-ins", "addr", c.addr, "data", c.dataURL, "problems", c.problems, "repository", c.repo.URL,
		"branch", c.repo.Branch, "poll", c.poll)
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}
