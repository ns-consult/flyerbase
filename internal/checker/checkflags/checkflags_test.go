package checkflags

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/sandbox"
)

func parse(t *testing.T, args ...string) (*Flags, error) {
	t.Helper()
	fs := flag.NewFlagSet("flyerbase-test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := &Flags{}
	f.Add(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return f, f.Check()
}

func TestCheck(t *testing.T) {
	repository := []string{"-repository", "https://github.com/acme/calc"}
	pods := slices.Concat(repository, []string{"-runner", "sandbox", "-sandbox-warm-pool", "checks"})
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, `-repository "": want the https address`},
		{[]string{"-repository", "http://github.com/acme/calc"}, "want the https address"},
		{[]string{"-repository", "https://u:p@github.com/acme/calc"}, "want the https address"},
		{[]string{"-repository", "https://github.com/acme/calc?x=1"}, "want the https address"},
		{[]string{"-repository", "https://github.com/acme/calc#x"}, "want the https address"},
		{[]string{"-repository", "https:///acme/calc"}, "want the https address"},
		{[]string{"-repository", "https://github.com/%zz"}, "want the https address"},
		{repository, `-runner "": want "sandbox"`},
		{slices.Concat(repository, []string{"-runner", "remote"}), `-runner "remote"`},
		{slices.Concat(repository, []string{"-runner", "sandbox"}), "-sandbox-warm-pool"},
		{slices.Concat(pods, []string{"-sandbox-port", "0"}), "-sandbox-port 0"},
		{slices.Concat(pods, []string{"-sandbox-port", "65536"}), "-sandbox-port 65536"},
		{slices.Concat(pods, []string{"-sandbox-ready-timeout", "0s"}), "a positive wait"},
	} {
		if _, err := parse(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.args, err, c.want)
		}
	}
	f, err := parse(t, slices.Concat(pods, []string{"-sandbox-port", "65535"})...)
	want := Flags{Repo: checker.Repo{URL: "https://github.com/acme/calc", Branch: "main", Dir: filepath.Join(os.TempDir(), "flyerbase-test", "mirror")},
		Where: "sandbox", Sandbox: sandbox.Cluster{WarmPool: "checks", Port: 65535, ReadyTimeout: 5 * time.Minute}}
	if err != nil || *f != want {
		t.Errorf("%+v, %v; want %+v", *f, err, want)
	}
	// Where the pods are doesn't matter to checks in this process.
	f, err = parse(t, slices.Concat(repository, []string{"-runner", "local", "-sandbox-port", "0", "-remote", "/srv/calc.git", "-branch", "next", "-mirror", "/work/mirror"})...)
	if err != nil || f.Repo.Remote != "/srv/calc.git" || f.Repo.Branch != "next" || f.Repo.Dir != "/work/mirror" {
		t.Errorf("%+v, %v", *f, err)
	}
}

func TestRunner(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:6443"}}]
users: [{name: u, user: {token: t}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-repository", "https://github.com/acme/calc", "-runner", "sandbox", "-sandbox-warm-pool", "checks", "-kubeconfig", kubeconfig}
	f, err := parse(t, slices.Concat(args, []string{"-sandbox-namespace", "sandboxes", "-sandbox-port", "9000", "-sandbox-ready-timeout", "30s"})...)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.Runner()
	if err != nil {
		t.Fatal(err)
	}
	s, ok := r.(*checker.Sandbox)
	if !ok {
		t.Fatalf("runner %T", r)
	}
	if p, ok := s.Pods.(*sandbox.Claims); !ok || p.Namespace != "sandboxes" || p.WarmPool != "checks" || p.Port != 9000 ||
		p.ReadyTimeout != 30*time.Second || p.Client == nil {
		t.Fatalf("pods %+v", s.Pods)
	}
	// Outside a pod, the namespace has to be named.
	if f, err = parse(t, args...); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Runner(); err == nil || !strings.Contains(err.Error(), "set -sandbox-namespace") {
		t.Errorf("no namespace: %v", err)
	}
	// And so does the cluster.
	f.Sandbox.Kubeconfig = ""
	if _, err := f.Runner(); err == nil || !strings.Contains(err.Error(), "kubernetes config") {
		t.Errorf("no cluster: %v", err)
	}
	// The local runner is the local runner.
	if f, err = parse(t, "-repository", "https://github.com/acme/calc", "-runner", "local"); err != nil {
		t.Fatal(err)
	}
	if r, err := f.Runner(); err != nil {
		t.Fatal(err)
	} else if _, ok := r.(checker.Local); !ok {
		t.Errorf("local runner %T", r)
	}
}

func TestList(t *testing.T) {
	for in, want := range map[string][]string{"": nil, " , ": nil, "p1": {"p1"}, "p1, p2,,p3 ,": {"p1", "p2", "p3"}} {
		if got := List(in); !slices.Equal(got, want) {
			t.Errorf("List(%q) = %q, want %q", in, got, want)
		}
	}
}
