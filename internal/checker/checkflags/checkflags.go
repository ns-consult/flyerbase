// Package checkflags is what the commands that run checks have in common,
// flyerbase-checker and flyerbase-lock-assistant: the flags that name the
// repository the checks are about, say where they run and have the command's
// pods take turns, and how the command works in a pod.
package checkflags

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/sandbox"
	"github.com/ns-consult/flyerbase/internal/standby"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// wrapUp is how long a command that stops gets to end the check in progress
// once its grace is over, and to give back the sandbox pods and the lease it
// holds.
const wrapUp = 10 * time.Second

// Flags are the flags' values.
type Flags struct {
	Repo checker.Repo
	// Where is where checks run: "sandbox", in fresh pods that Sandbox
	// claims, or "local", in this process.
	Where   string
	Sandbox sandbox.Cluster
	// AtOnce is how many of those pods may be at work at the same time.
	AtOnce int
	// Lease is the Lease in Sandbox's namespace by which the command's pods
	// take turns, if they do.
	Lease string
}

// Runner runs every kind of check.
type Runner interface {
	checker.Runner
	checker.SpecRunner
	checker.FakeRunner
}

// Add adds the flags to a command's. The mirror goes in a directory named
// after the command, unless -mirror says otherwise.
func (f *Flags) Add(fs *flag.FlagSet) {
	fs.StringVar(&f.Repo.URL, "repository", "", "the repository whose pull requests are the hand-ins, such as https://github.com/ns-consult/flyerbase")
	fs.StringVar(&f.Repo.Remote, "remote", "", "where git fetches the repository from (default: -repository with .git)")
	fs.StringVar(&f.Repo.Branch, "branch", "main", "the branch pull requests merge into, which hand-ins are checked against")
	fs.StringVar(&f.Repo.Dir, "mirror", filepath.Join(os.TempDir(), fs.Name(), "mirror"), "directory for the repository's local mirror")
	fs.StringVar(&f.Where, "runner", "", `where checks run: "sandbox", in fresh sandbox pods, or "local", in this process (local development only)`)
	fs.StringVar(&f.Sandbox.WarmPool, "sandbox-warm-pool", "", "with -runner sandbox: the SandboxWarmPool of check executor pods to claim from")
	fs.StringVar(&f.Sandbox.Namespace, "sandbox-namespace", "", "namespace of the warm pool, its claims and -lease (default: this pod's)")
	fs.IntVar(&f.Sandbox.Port, "sandbox-port", 8888, "the check executor's port in its pod")
	fs.DurationVar(&f.Sandbox.ReadyTimeout, "sandbox-ready-timeout", 5*time.Minute, "how long to wait for a claimed pod")
	fs.IntVar(&f.AtOnce, "sandbox-at-once", 1, "how many pods may be at work at the same time; with more than one, a spec check tries its wrong fixes beside each other, and hand-ins and spec checks don't wait for one another; from four on, one spec check and one hand-in go on at a time for every two of them")
	fs.StringVar(&f.Sandbox.Kubeconfig, "kubeconfig", "", "kubeconfig file for claiming pods and for -lease (default: in-cluster config)")
	fs.StringVar(&f.Lease, "lease", "", "work only while this pod holds the Kubernetes Lease of this name, and stand by while another does; empty works at once, whoever else does")
}

// Check says what is wrong with the flags, if anything is.
func (f *Flags) Check() error {
	u, err := url.Parse(f.Repo.URL)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return fmt.Errorf("-repository %q: want the https address of a repository", f.Repo.URL)
	case f.Where != "sandbox" && f.Where != "local":
		return fmt.Errorf(`-runner %q: want "sandbox", or "local" for local development`, f.Where)
	case f.Where == "sandbox" && f.Sandbox.WarmPool == "":
		return errors.New("-runner sandbox needs -sandbox-warm-pool, the warm pool of check executor pods")
	case f.Where == "sandbox" && (f.Sandbox.Port <= 0 || f.Sandbox.Port > 65535 || f.Sandbox.ReadyTimeout <= 0):
		return fmt.Errorf("-sandbox-port %d and -sandbox-ready-timeout %s: want a port and a positive wait", f.Sandbox.Port, f.Sandbox.ReadyTimeout)
	case f.Where == "sandbox" && f.AtOnce < 1:
		return fmt.Errorf("-sandbox-at-once %d: want at least 1", f.AtOnce)
	}
	return nil
}

// Runner is where the flags say checks run. In this process, a hand-in's
// code runs next to the command's credentials, so it warns.
func (f *Flags) Runner() (Runner, error) {
	if f.Where == "local" {
		slog.Warn("the local runner runs each hand-in's code in this process, next to its credentials: use it for local development only")
		return checker.Local{}, nil
	}
	claims, err := f.Sandbox.Claims()
	if err != nil {
		return nil, flagFor(err)
	}
	slog.Info("checking in sandbox pods", "namespace", claims.Namespace, "warmPool", claims.WarmPool, "atOnce", f.AtOnce)
	return &checker.Sandbox{Pods: claims, AtOnce: f.AtOnce}, nil
}

// Turns are the turns that the command's pods take by -lease, each under its
// pod's name. Without -lease there are none, which is nil.
func (f *Flags) Turns() (*standby.Turns, error) {
	if f.Lease == "" {
		return nil, nil
	}
	cluster, namespace, err := f.Sandbox.Connect()
	if err != nil {
		return nil, fmt.Errorf("-lease %s: %w", f.Lease, flagFor(err))
	}
	pod, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("-lease %s: this pod's name: %w", f.Lease, err)
	}
	return standby.New(cluster, namespace, f.Lease, pod)
}

// Serve has the command work whenever it is its pod's turn, until ctx ends.
// What it has begun then may go on for up to grace. Next to it, addr serves
// /metrics, and /healthz for the pod's readiness.
func (f *Flags) Serve(ctx context.Context, addr string, grace time.Duration, work func(context.Context)) error {
	turns, err := f.Turns()
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: addr, Handler: handler(turns.Ready), ReadHeaderTimeout: 5 * time.Second}
	return drain.Serve(ctx, srv, grace+wrapUp, func() { turns.Run(ctx, work) })
}

func handler(ready func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready() {
			http.Error(w, "the pod doesn't know yet whose turn it is", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return mux
}

// flagFor names the flag that would have prevented an error, if one would.
func flagFor(err error) error {
	if errors.Is(err, sandbox.ErrNoNamespace) {
		return fmt.Errorf("set -sandbox-namespace: %w", err)
	}
	return err
}

// List is the names in a comma-separated list, without the empty ones.
func List(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
