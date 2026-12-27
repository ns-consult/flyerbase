package checkflags

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	leasev1 "k8s.io/api/coordination/v1"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/sandbox"
	"github.com/ns-consult/flyerbase/internal/telemetry"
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
		{slices.Concat(pods, []string{"-sandbox-at-once", "0"}), "-sandbox-at-once 0: want at least 1"},
	} {
		if _, err := parse(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.args, err, c.want)
		}
	}
	f, err := parse(t, slices.Concat(pods, []string{"-sandbox-port", "65535"})...)
	want := Flags{Repo: checker.Repo{URL: "https://github.com/acme/calc", Branch: "main", Dir: filepath.Join(os.TempDir(), "flyerbase-test", "mirror")},
		Where: "sandbox", Sandbox: sandbox.Cluster{WarmPool: "checks", Port: 65535, ReadyTimeout: 5 * time.Minute}, AtOnce: 1}
	if err != nil || *f != want {
		t.Errorf("%+v, %v; want %+v", *f, err, want)
	}
	// Where the pods are doesn't matter to checks in this process.
	f, err = parse(t, slices.Concat(repository, []string{"-runner", "local", "-sandbox-port", "0", "-sandbox-at-once", "0", "-remote", "/srv/calc.git", "-branch", "next", "-mirror", "/work/mirror"})...)
	if err != nil || f.Repo.Remote != "/srv/calc.git" || f.Repo.Branch != "next" || f.Repo.Dir != "/work/mirror" {
		t.Errorf("%+v, %v", *f, err)
	}
}

// kubeconfig is a file that says where the cluster is.
func kubeconfig(t *testing.T, server string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(file, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "`+server+`"}}]
users: [{name: u, user: {token: t}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestRunner(t *testing.T) {
	args := []string{"-repository", "https://github.com/acme/calc", "-runner", "sandbox", "-sandbox-warm-pool", "checks",
		"-kubeconfig", kubeconfig(t, "https://127.0.0.1:6443")}
	f, err := parse(t, slices.Concat(args, []string{"-sandbox-namespace", "sandboxes", "-sandbox-port", "9000", "-sandbox-ready-timeout", "30s", "-sandbox-at-once", "2"})...)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.Runner()
	if err != nil {
		t.Fatal(err)
	}
	s, ok := r.(*checker.Sandbox)
	if !ok || s.AtOnce != 2 {
		t.Fatalf("runner %T %+v", r, r)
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

func TestTurns(t *testing.T) {
	args := []string{"-repository", "https://github.com/acme/calc", "-runner", "local", "-kubeconfig", kubeconfig(t, "https://127.0.0.1:6443")}
	// Without -lease the command works at once, on a cluster or not.
	f, err := parse(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	if turns, err := f.Turns(); turns != nil || err != nil {
		t.Fatalf("without -lease: %v, %v", turns, err)
	}
	if f, err = parse(t, append(args, "-lease", "checker")...); err != nil {
		t.Fatal(err)
	}
	if turns, err := f.Turns(); err == nil || !strings.Contains(err.Error(), "-lease checker: set -sandbox-namespace") || turns != nil {
		t.Errorf("no namespace: %v, %v", turns, err)
	}
	f.Sandbox.Namespace = "checks"
	if turns, err := f.Turns(); err != nil || turns == nil || turns.Ready() {
		t.Errorf("with -lease: %v, %v", turns, err)
	}
	f.Sandbox.Kubeconfig = ""
	if turns, err := f.Turns(); err == nil || !strings.Contains(err.Error(), "-lease checker: kubernetes config") || turns != nil {
		t.Errorf("no cluster: %v, %v", turns, err)
	}
	if err := f.Serve(t.Context(), "127.0.0.1:0", 0, func(context.Context) { t.Error("it works without a turn") }); err == nil {
		t.Error("it serves with no cluster to take turns on")
	}
}

// With -lease the command isn't ready until it knows whose turn it is. It
// works in its own turn, which lasts until what it has begun is done.
func TestServe(t *testing.T) {
	shutdown, err := telemetry.Setup(t.Context(), "flyerbase-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })
	asked, answer := make(chan struct{}, 1), make(chan struct{})
	var holder atomic.Value
	holder.Store("")
	const leases = "/apis/coordination.k8s.io/v1/namespaces/checks/leases"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l := &leasev1.Lease{}
		l.Name, l.Namespace, l.ResourceVersion = "checker", "checks", "1"
		switch {
		case r.Method == http.MethodGet && r.URL.Path == leases+"/checker":
			select {
			case asked <- struct{}{}:
			default:
			}
			<-answer
			h := holder.Load().(string)
			l.Spec.HolderIdentity = &h
		case r.Method == http.MethodPut && r.URL.Path == leases+"/checker":
			b, _ := io.ReadAll(r.Body)
			if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(b, nil, l); err != nil {
				t.Errorf("a lease nobody can read: %v", err)
			}
			h := ""
			if l.Spec.HolderIdentity != nil {
				h = *l.Spec.HolderIdentity
			}
			holder.Store(h)
		default:
			t.Errorf("asked to %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(l)
	}))
	t.Cleanup(api.Close)
	f, err := parse(t, "-repository", "https://github.com/acme/calc", "-runner", "local", "-kubeconfig", kubeconfig(t, api.URL),
		"-sandbox-namespace", "checks", "-lease", "checker")
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	pod, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	// A connection kept open would hold up the server's end.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	status := func(path string) int {
		t.Helper()
		for range 100 {
			if res, err := client.Get("http://" + addr + path); err == nil {
				_ = res.Body.Close()
				return res.StatusCode
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("nothing answers %s", path)
		return 0
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	works, finish, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		ended <- f.Serve(ctx, addr, time.Minute, func(ctx context.Context) {
			close(works)
			<-ctx.Done()
			<-finish
			if h := holder.Load(); h != pod {
				t.Errorf("it finishes its work in the turn of %q, not %q", h, pod)
			}
		})
	}()
	<-asked
	if got := status("/healthz"); got != http.StatusServiceUnavailable {
		t.Errorf("before it knows whose turn it is, /healthz is %d", got)
	}
	if got := status("/metrics"); got != http.StatusOK {
		t.Errorf("/metrics is %d", got)
	}
	close(answer)
	select {
	case <-works:
	case err := <-ended:
		t.Fatalf("it ended by itself: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("it doesn't work, though it is nobody's turn")
	}
	if got := status("/healthz"); got != http.StatusNoContent {
		t.Errorf("in its turn, /healthz is %d", got)
	}
	if got := status("/"); got != http.StatusNotFound {
		t.Errorf("/ is %d", got)
	}
	stop()
	select {
	case err := <-ended:
		t.Fatalf("it ended before its work was done: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if h := holder.Load(); h != "" {
		t.Errorf("it keeps its turn: %q", h)
	}

	// Without -lease it works at once. Even with no grace it has the time to
	// put things away.
	f.Lease = ""
	ctx, stop = context.WithCancel(t.Context())
	put := false
	if err := f.Serve(ctx, addr, 0, func(context.Context) {
		if got := status("/healthz"); got != http.StatusNoContent {
			t.Errorf("with no turns to take, /healthz is %d", got)
		}
		stop()
		time.Sleep(100 * time.Millisecond)
		put = true
	}); err != nil || !put {
		t.Errorf("without -lease: %v, put away %t", err, put)
	}
	if h := holder.Load(); h != "" {
		t.Errorf("without -lease it took a turn: %q", h)
	}
}

func TestList(t *testing.T) {
	for in, want := range map[string][]string{"": nil, " , ": nil, "p1": {"p1"}, "p1, p2,,p3 ,": {"p1", "p2", "p3"}} {
		if got := List(in); !slices.Equal(got, want) {
			t.Errorf("List(%q) = %q, want %q", in, got, want)
		}
	}
}
