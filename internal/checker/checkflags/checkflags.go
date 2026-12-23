// Package checkflags is what the commands that run checks have in common,
// flyerbase-checker and flyerbase-lock-assistant: the flags that name the
// repository the checks are about, and say where they run.
package checkflags

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/sandbox"
)

// WrapUp is how long a command that stops gets to end the check in progress
// once its grace is over, and to give back the sandbox pods it holds.
const WrapUp = 10 * time.Second

// Flags are the flags' values.
type Flags struct {
	Repo checker.Repo
	// Where is where checks run: "sandbox", in fresh pods that Sandbox
	// claims, or "local", in this process.
	Where   string
	Sandbox sandbox.Cluster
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
	fs.StringVar(&f.Sandbox.Namespace, "sandbox-namespace", "", "namespace of the warm pool and its claims (default: this pod's)")
	fs.IntVar(&f.Sandbox.Port, "sandbox-port", 8888, "the check executor's port in its pod")
	fs.DurationVar(&f.Sandbox.ReadyTimeout, "sandbox-ready-timeout", 5*time.Minute, "how long to wait for a claimed pod")
	fs.StringVar(&f.Sandbox.Kubeconfig, "kubeconfig", "", "kubeconfig file for claiming pods (default: in-cluster config)")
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
	if errors.Is(err, sandbox.ErrNoNamespace) {
		return nil, fmt.Errorf("set -sandbox-namespace: %w", err)
	}
	if err != nil {
		return nil, err
	}
	slog.Info("checking in sandbox pods", "namespace", claims.Namespace, "warmPool", claims.WarmPool)
	return &checker.Sandbox{Pods: claims}, nil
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
