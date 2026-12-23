// Command flyerbase-checker is the platform's checker for shared problems
// (issue #345; docs/problems.md, "The platform's checker"). It checks each
// hand-in to the problems it serves against the spec the hand-in names,
// and records the verdict with its own workload token, which needs the
// checker role. Hand-ins are pull requests on one repository, checked
// against the head of its branch. It also writes the lock card each
// attacked spec waits for (issue #344), from a spec check on that head
// with every lock assistant's attack on the spec.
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
	"github.com/ns-consult/flyerbase/internal/sandbox"
	"github.com/ns-consult/flyerbase/internal/telemetry"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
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
	sandbox                         sandboxConfig
	poll, retry                     time.Duration
	once                            bool
}

// sandboxConfig is where -runner sandbox claims its pods.
type sandboxConfig struct {
	warmPool, namespace, kubecfg string
	port                         int
	readyTimeout                 time.Duration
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
	fs.StringVar(&c.runner, "runner", "", `where checks run: "sandbox", in fresh sandbox pods, or "local", in this process (local development only)`)
	fs.StringVar(&c.sandbox.warmPool, "sandbox-warm-pool", "", "with -runner sandbox: the SandboxWarmPool of check executor pods to claim from")
	fs.StringVar(&c.sandbox.namespace, "sandbox-namespace", "", "namespace of the warm pool and its claims (default: this pod's)")
	fs.IntVar(&c.sandbox.port, "sandbox-port", 8888, "the check executor's port in its pod")
	fs.DurationVar(&c.sandbox.readyTimeout, "sandbox-ready-timeout", 2*time.Minute, "how long to wait for a claimed pod")
	fs.StringVar(&c.sandbox.kubecfg, "kubeconfig", "", "kubeconfig file for claiming pods (default: in-cluster config)")
	fs.Func("protect", "a path no hand-in may change, as a glob such as problems/**; repeatable", func(s string) error {
		c.protect = append(c.protect, s)
		return nil
	})
	fs.DurationVar(&c.poll, "poll", 30*time.Second, "time between looks for hand-ins with no verdict and specs waiting for their lock card")
	fs.DurationVar(&c.retry, "retry", time.Minute, "first wait before a check that couldn't run is tried again; it doubles up to an hour")
	fs.BoolVar(&c.once, "once", false, "check the hand-ins and write the lock cards waiting now, print how many verdicts and cards were written, and exit")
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
	case c.runner != "sandbox" && c.runner != "local":
		return c, fmt.Errorf(`-runner %q: want "sandbox", or "local" for local development`, c.runner)
	case c.runner == "sandbox" && c.sandbox.warmPool == "":
		return c, errors.New("-runner sandbox needs -sandbox-warm-pool, the warm pool of check executor pods")
	case c.runner == "sandbox" && (c.sandbox.port <= 0 || c.sandbox.port > 65535 || c.sandbox.readyTimeout <= 0):
		return c, fmt.Errorf("-sandbox-port %d and -sandbox-ready-timeout %s: want a port and a positive wait", c.sandbox.port, c.sandbox.readyTimeout)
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

// runnerOf is where checks run.
func runnerOf(c config) (checker.Runner, error) {
	if c.runner == "local" {
		slog.Warn("the local runner runs each hand-in's code in this process, next to the checker's credentials: use it for local development only")
		return checker.Local{Checker: problems.Checker{}}, nil
	}
	claims, err := c.sandbox.claims()
	if err != nil {
		return nil, err
	}
	slog.Info("checking in sandbox pods", "namespace", claims.Namespace, "warmPool", claims.WarmPool)
	return &checker.Sandbox{Pods: claims}, nil
}

func (s sandboxConfig) claims() (*sandbox.Claims, error) {
	var cfg *rest.Config
	var err error
	if s.kubecfg != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", s.kubecfg)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ns := s.namespace
	if ns == "" {
		b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
		if err != nil {
			return nil, errors.New("set -sandbox-namespace: not running in a pod")
		}
		ns = strings.TrimSpace(string(b))
	}
	return &sandbox.Claims{Client: dyn, Namespace: ns, WarmPool: s.warmPool, Port: s.port, ReadyTimeout: s.readyTimeout}, nil
}

// worker checks hand-ins with r, and writes lock cards with it too when
// it runs spec checks, as the local and sandbox runners do.
func worker(c config, r checker.Runner) *checker.Worker {
	repo := c.repo
	w := &checker.Worker{
		Data:      desk.Client{URL: c.dataURL, Auth: checkerAuth(c)},
		Repo:      &repo,
		Runner:    r,
		Problems:  c.problems,
		Protected: c.protect,
		Retry:     c.retry,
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
	r, err := runnerOf(c)
	if err != nil {
		return err
	}
	w := worker(c, r)
	if c.once {
		n, err := w.Once(ctx)
		cards, cerr := w.Cards(ctx)
		_, _ = fmt.Fprintf(stdout, "recorded %d %s, wrote %d %s\n", n, plural(n, "verdict"), cards, plural(cards, "card"))
		return errors.Join(err, cerr)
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
	slog.Info("checking hand-ins and writing lock cards", "addr", c.addr, "data", c.dataURL, "problems", c.problems, "repository", c.repo.URL,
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
