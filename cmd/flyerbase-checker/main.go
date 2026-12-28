// Command flyerbase-checker is the platform's checker for shared problems
// (issue #345; docs/problems.md, "The platform's checker"). It checks each
// hand-in to the problems it serves against the spec the hand-in names,
// and records the verdict with its own workload token, which needs the
// checker role. Hand-ins are pull requests on one repository, checked
// against the head of its branch. It also writes the lock card each
// attacked spec waits for (issue #344), from a spec check on that head
// with every lock assistant's attack on the spec, and marks a task done
// once a hand-in that passed has merged into the branch.
//
// -runner sandbox runs each check in sandbox pods it claims from a warm
// pool of check executors (flyerbase-check-exec), where the hand-in's code
// has no network and no credentials. -runner local runs each check in this
// process, so a hand-in's code runs next to the checker's credentials: it
// is for local development only.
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
	"os"
	"time"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/checker/checkflags"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/drain"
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
	checks                          checkflags.Flags
	poll, retry, grace              time.Duration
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
	c.checks.Add(fs)
	fs.Func("protect", "a path no hand-in may change, as a glob such as problems/**; repeatable", func(s string) error {
		c.protect = append(c.protect, s)
		return nil
	})
	fs.DurationVar(&c.poll, "poll", 30*time.Second, "time between looks for hand-ins with no verdict and specs waiting for their lock card, and at whether the spec being checked still waits for its card")
	fs.DurationVar(&c.retry, "retry", time.Minute, "first wait before a check that couldn't run is tried again; it doubles up to an hour")
	fs.DurationVar(&c.grace, "grace", 0, "how long the check in progress may go on once the checker is told to stop (SIGTERM); 0 cuts it off, and the next checker starts it from the beginning")
	fs.BoolVar(&c.once, "once", false, "check the hand-ins and write the lock cards waiting now, mark the tasks whose work has merged, take back the ones whose work was reverted, print how many of each, and exit")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	c.problems = checkflags.List(problemList)
	switch {
	case fs.NArg() > 0:
		return c, fmt.Errorf("unexpected arguments %q", fs.Args())
	case len(c.problems) == 0:
		return c, errors.New("set -problems, the problems whose hand-ins to check")
	}
	if err := c.checks.Check(); err != nil {
		return c, err
	}
	switch {
	case c.authURL == "" && !c.trustHeader:
		return c, errors.New("set -auth, the Auth API that gives the checker its workload token, or -trust-payload-header for local development")
	case c.poll <= 0 || c.retry <= 0:
		return c, fmt.Errorf("-poll %s and -retry %s must be positive", c.poll, c.retry)
	case c.grace < 0:
		return c, fmt.Errorf("-grace %s can't be negative", c.grace)
	case c.once && c.checks.Lease != "":
		return c, errors.New("-once does its work now, so it can't wait for its turn: leave out -lease")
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

// worker checks hand-ins with r, and writes lock cards with it too when
// it runs spec checks, as the local and sandbox runners do.
func worker(c config, r checker.Runner) *checker.Worker {
	repo := c.checks.Repo
	w := &checker.Worker{
		Data:      desk.Client{URL: c.dataURL, Auth: checkerAuth(c), Kept: &desk.Kept{}},
		Repo:      &repo,
		Runner:    r,
		Problems:  c.problems,
		Protected: c.protect,
		Retry:     c.retry,
		Grace:     c.grace,
		Watch:     c.poll,
		Beside:    c.checks.Where == "sandbox" && c.checks.AtOnce > 1,
		// A card's runs on the base go one after the other in one pod, and take about as
		// long as all of its fakes' together. So two pods are what it keeps at work. A
		// hand-in has a use for three, and the next one gets those that it doesn't need.
		CardsAtOnce:   c.checks.AtOnce / 2,
		HandinsAtOnce: c.checks.AtOnce / 2,
	}
	if s, ok := r.(checker.SpecRunner); ok {
		w.Specs = s
	}
	return w
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func run(args []string, stdout io.Writer) error {
	c, err := parse(args)
	if err != nil {
		return err
	}
	ctx, stop := drain.Signals()
	defer stop()
	r, err := c.checks.Runner()
	if err != nil {
		return err
	}
	w := worker(c, r)
	if c.once {
		n, err := w.Once(ctx)
		cards, cerr := w.Cards(ctx)
		merged, merr := w.Merged(ctx)
		reverted, rerr := w.Reverted(ctx)
		_, _ = fmt.Fprintf(stdout, "recorded %d %s, wrote %d %s, marked %d %s done, found reverted work on %d %s\n", n, plural(n, "verdict"), cards, plural(cards, "card"),
			merged, plural(merged, "task"), reverted, plural(reverted, "task"))
		return errors.Join(err, cerr, merr, rerr)
	}
	shutdown, err := telemetry.Setup(ctx, "flyerbase-checker")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	slog.Info("checking hand-ins and writing lock cards", "addr", c.addr, "data", c.dataURL, "problems", c.problems, "repository", c.checks.Repo.URL,
		"branch", c.checks.Repo.Branch, "poll", c.poll, "grace", c.grace, "lease", c.checks.Lease)
	return c.checks.Serve(ctx, c.addr, c.grace, func(ctx context.Context) { w.Run(ctx, c.poll) })
}
