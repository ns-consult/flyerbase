package environments

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// setup runs the controller against an API server (envtest) and a real NATS
// server. It needs KUBEBUILDER_ASSETS (make envtest).
func setup(t *testing.T, shared ...*Databases) (client.Client, string) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "deploy", "environments", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	uncached := client.Options{Scheme: scheme, Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}, &corev1.ConfigMap{}, &appsv1.Deployment{}, &corev1.Pod{}}}}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Client: uncached, Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	create(t, c, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "nats"}})

	addr := testenv.FreeAddr(t)
	url := "nats://" + addr
	_, p, _ := net.SplitHostPort(addr)
	port, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	var databases *Databases
	if len(shared) > 0 {
		databases = shared[0]
	}
	accounts := &Accounts{Client: mgr.GetClient(), Namespace: "nats", URL: url, Replicas: 1, Servers: 1, Capacity: 3 << 30, Overlap: 3 * time.Second}
	if err := mgr.Add(manager.RunnableFunc(accounts.Init)); err != nil {
		t.Fatal(err)
	}
	if err := (&Reconciler{Client: mgr.GetClient(), NATS: accounts, Databases: databases, NATSReplicas: 1, Defaults: DefaultLimits(), Network: DefaultNetwork(), FunctionRuntime: "gvisor",
		Retry: 100 * time.Millisecond}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	if err := (&Apps{Client: mgr.GetClient(), Values: appValues(t), FunctionsImage: "kit", FunctionRuntime: "gvisor"}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	if err := (&Sleeper{Client: mgr.GetClient(), MaxAwake: 1, Retry: 100 * time.Millisecond}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = mgr.Start(ctx) })
	t.Cleanup(func() { cancel(); wg.Wait() })
	runNATS(t, c, port)
	return c, url
}

// runNATS plays the NATS pod: the server starts once the accounts file
// exists, and reloads when it changes.
func runNATS(t *testing.T, c client.Client, port int) {
	t.Helper()
	dir := t.TempDir()
	include := filepath.Join(dir, "accounts.conf")
	conf := filepath.Join(dir, "nats.conf")
	if err := os.WriteFile(conf, fmt.Appendf(nil, "listen: 127.0.0.1:%d\njetstream { store_dir: %q, max_file_store: 3Gi, max_memory_store: 1Gi }\ninclude accounts.conf\n",
		port, filepath.Join(dir, "js")), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		var cm corev1.ConfigMap
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: "nats", Name: AccountsConfigMap}, &cm); err != nil {
			return ""
		}
		return cm.Data[AccountsKey]
	}
	eventually(t, "the accounts file", func() bool { return read() != "" })
	last := read()
	if err := os.WriteFile(include, []byte(last), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := server.ProcessConfigFile(conf)
	if err != nil {
		t.Fatalf("NATS refuses the accounts file: %v\n%s", err, last)
	}
	opts.NoSigs, opts.NoLog = true, true
	s, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("NATS did not start")
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	// It ends before dir goes, which the test removes next.
	t.Cleanup(func() { cancel(); wg.Wait(); s.Shutdown(); s.WaitForShutdown() })
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			now := read()
			if now == "" || now == last {
				continue
			}
			if err := os.WriteFile(include, []byte(now), 0o600); err != nil {
				t.Error(err)
			}
			if err := s.Reload(); err != nil {
				t.Errorf("reload: %v\n%s", err, now)
			}
			last = now
		}
	})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func create(t *testing.T, c client.Client, o client.Object) {
	t.Helper()
	if err := c.Create(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

// settled calls the JetStream API again while nothing answers it: for a few
// milliseconds of each reload NATS has no API in any account.
func settled[T any](call func() (T, error)) (T, error) {
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		v, err := call()
		if !errors.Is(err, nats.ErrNoResponders) || time.Now().After(deadline) {
			return v, err
		}
	}
}

func streamInfo(js nats.JetStreamContext) (*nats.StreamInfo, error) {
	return settled(func() (*nats.StreamInfo, error) { return js.StreamInfo("LOG") })
}

// update changes an object that the controller may be writing too.
func update[T client.Object](c client.Client, o T, change func(T)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(o), o); err != nil {
			return err
		}
		change(o)
		return c.Update(context.Background(), o)
	})
}

func project(name string) *v1alpha1.Project {
	return &v1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func environment(project, env string) *v1alpha1.Environment {
	return &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: project + "-" + env},
		Spec: v1alpha1.EnvironmentSpec{Project: project, Environment: env}}
}

// waitReason waits for the Ready condition's reason.
func waitReason(t *testing.T, c client.Client, name, reason string) *v1alpha1.Environment {
	t.Helper()
	var env v1alpha1.Environment
	var last *metav1.Condition
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &env); err != nil {
			t.Fatal(err)
		}
		if last = meta.FindStatusCondition(env.Status.Conditions, "Ready"); last != nil && last.Reason == reason {
			return &env
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: want reason %s, got %+v", name, reason, last)
	return nil
}

func jetStream(t *testing.T, c client.Client, url, ns string) nats.JetStreamContext {
	t.Helper()
	var s corev1.Secret
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: SeedSecret}, &s); err != nil {
		t.Fatal(err)
	}
	opt, err := natsconn.Seed(string(s.Data[SeedKey]))
	if err != nil {
		t.Fatal(err)
	}
	nc, err := nats.Connect(url, opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := nc.JetStream()
	if err != nil {
		t.Fatal(err)
	}
	return js
}

func TestEnvironments(t *testing.T) {
	ctx := context.Background()
	c, url := setup(t)
	create(t, c, project("shop"))
	create(t, c, project("rival"))
	create(t, c, environment("shop", "dev"))
	create(t, c, environment("rival", "dev"))
	shop := waitReason(t, c, "shop-dev", "Ready")
	waitReason(t, c, "rival-dev", "Ready")
	if shop.Status.Namespace != "fb-shop-dev" || shop.Status.NATSAccount != "fb-shop-dev" {
		t.Errorf("status = %+v", shop.Status)
	}

	// Nobody gets in without a key.
	if nc, err := nats.Connect(url); err == nil {
		nc.Close()
		t.Fatal("NATS accepted an anonymous connection")
	}

	// The same stream name in both holds only its own env's messages.
	a, b := jetStream(t, c, url, "fb-shop-dev"), jetStream(t, c, url, "fb-rival-dev")
	for _, js := range []nats.JetStreamContext{a, b} {
		if _, err := settled(func() (*nats.StreamInfo, error) {
			return js.AddStream(&nats.StreamConfig{Name: "LOG", Subjects: []string{"fb.>"}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.Publish("fb.secret", []byte("shop's")); err != nil {
		t.Fatal(err)
	}
	if info, err := streamInfo(b); err != nil || info.State.Msgs != 0 {
		t.Errorf("rival's stream = %+v, %v; want no messages", info, err)
	}
	if info, err := settled(func() (*nats.AccountInfo, error) { return a.AccountInfo() }); err != nil || info.Limits.MaxStore != 1<<30 {
		t.Errorf("shop's account = %+v, %v; want 1 GiB", info, err)
	}

	// The namespace's boundary.
	var ns corev1.Namespace
	if err := c.Get(ctx, client.ObjectKey{Name: "fb-shop-dev"}, &ns); err != nil {
		t.Fatal(err)
	}
	if ns.Labels["flyerbase.dev/project"] != "shop" || ns.Labels["flyerbase.dev/env"] != "dev" || ns.Labels["flyerbase.dev/function-runtime"] != "gvisor" {
		t.Errorf("labels = %v", ns.Labels)
	}
	var policies networkingv1.NetworkPolicyList
	if err := c.List(ctx, &policies, client.InNamespace("fb-shop-dev")); err != nil {
		t.Fatal(err)
	}
	if len(policies.Items) != 5 {
		t.Errorf("%d network policies, want 5", len(policies.Items))
	}
	var quota corev1.ResourceQuota
	if err := c.Get(ctx, client.ObjectKey{Namespace: "fb-shop-dev", Name: "flyerbase-environment"}, &quota); err != nil {
		t.Fatal(err)
	}

	// A project's limit is its environments' default, and a deleted policy
	// comes back.
	if err := update(c, project("shop"), func(p *v1alpha1.Project) { p.Spec.Limits.Pods = ptr.To(resource.MustParse("7")) }); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, &policies.Items[0]); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the project's limit", func() bool {
		_ = c.Get(ctx, client.ObjectKeyFromObject(&quota), &quota)
		return quota.Spec.Hard.Pods().Value() == 7
	})
	eventually(t, "the policy to come back", func() bool {
		return c.Get(ctx, client.ObjectKeyFromObject(&policies.Items[0]), &networkingv1.NetworkPolicy{}) == nil
	})

	// Deleting: envtest has no namespace controller, so finish that by hand.
	if err := c.Delete(ctx, environment("shop", "dev")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the namespace to be deleted", func() bool {
		_ = c.Get(ctx, client.ObjectKey{Name: "fb-shop-dev"}, &ns)
		return !ns.DeletionTimestamp.IsZero()
	})
	if _, err := streamInfo(a); err != nil {
		t.Errorf("the log went before the namespace: %v", err)
	}
	// That controller also empties the namespace. A key left behind would be
	// the next environment's too, and NATS takes it until its next reload.
	if err := c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: SeedSecret}}); err != nil {
		t.Fatal(err)
	}
	ns.Spec.Finalizers = nil
	if err := c.SubResource("finalize").Update(ctx, &ns); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the environment to go", func() bool {
		return apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Name: "shop-dev"}, &v1alpha1.Environment{}))
	})
	var cm corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: "nats", Name: AccountsConfigMap}, &cm); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cm.Data[AccountsKey], "fb-shop-dev") {
		t.Error("the deleted environment still has a NATS account")
	}
	if _, err := streamInfo(b); err != nil {
		t.Errorf("rival's stream is gone too: %v", err)
	}

	// The same name again starts empty: the old log was deleted, not hidden.
	create(t, c, environment("shop", "dev"))
	waitReason(t, c, "shop-dev", "Ready")
	if _, err := streamInfo(jetStream(t, c, url, "fb-shop-dev")); !errors.Is(err, nats.ErrStreamNotFound) {
		t.Errorf("the deleted environment's log in a new one: %v, want not found", err)
	}
}

// An environment gets a new key while its services run: they stay connected with the old
// one, which works beside the new one for a while, and not after.
func TestChangeTheKey(t *testing.T) {
	ctx := context.Background()
	c, url := setup(t)
	create(t, c, project("shop"))
	create(t, c, environment("shop", "dev"))
	waitReason(t, c, "shop-dev", "Ready")
	key := client.ObjectKey{Namespace: "fb-shop-dev", Name: SeedSecret}
	seed := func() string {
		var s corev1.Secret
		_ = c.Get(ctx, key, &s)
		return string(s.Data[SeedKey])
	}
	connect := func(seed string, opts ...nats.Option) (*nats.Conn, error) {
		opt, err := natsconn.Seed(seed)
		if err != nil {
			return nil, err
		}
		return nats.Connect(url, append(opts, opt)...)
	}
	old := seed()
	var dropped atomic.Bool
	running, err := connect(old, nats.DisconnectErrHandler(func(*nats.Conn, error) { dropped.Store(true) }), nats.NoReconnect())
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()

	if err := c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}); err != nil {
		t.Fatal(err)
	}
	// The controller doesn't watch Secrets. Restarting it does what this does here.
	if err := update(c, project("shop"), func(p *v1alpha1.Project) { p.Spec.Limits.Pods = ptr.To(resource.MustParse("9")) }); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a new key that NATS takes", func() bool {
		if s := seed(); s == "" || s == old {
			return false
		}
		nc, err := connect(seed())
		if err == nil {
			nc.Close()
		}
		return err == nil
	})
	if nc, err := connect(old); err != nil {
		t.Errorf("the old key is refused at once: %v", err)
	} else {
		nc.Close()
	}
	if dropped.Load() {
		t.Error("a service that ran with the old key was cut off when the new one came")
	}
	eventually(t, "the old key to be refused", func() bool {
		nc, err := connect(old)
		if err == nil {
			nc.Close()
		}
		return err != nil
	})
	eventually(t, "the last connection with the old key to end", dropped.Load)
	if nc, err := connect(seed()); err != nil {
		t.Errorf("the new key: %v", err)
	} else {
		nc.Close()
	}
}

func TestFollow(t *testing.T) {
	now := time.Unix(1000, 0)
	for name, c := range map[string]struct{ old, next, want account }{
		"a new account":            {account{}, account{PublicKey: "A"}, account{PublicKey: "A"}},
		"nothing new":              {account{PublicKey: "A"}, account{PublicKey: "A", EventLog: 5}, account{PublicKey: "A", EventLog: 5}},
		"a new key":                {account{PublicKey: "A"}, account{PublicKey: "B"}, account{PublicKey: "B", Previous: "A", PreviousUntil: 1060}},
		"another change meanwhile": {account{PublicKey: "B", Previous: "A", PreviousUntil: 1001}, account{PublicKey: "B", EventLog: 5}, account{PublicKey: "B", EventLog: 5, Previous: "A", PreviousUntil: 1001}},
		"the time is over":         {account{PublicKey: "B", Previous: "A", PreviousUntil: 1000}, account{PublicKey: "B"}, account{PublicKey: "B"}},
		"a third key":              {account{PublicKey: "B", Previous: "A", PreviousUntil: 1001}, account{PublicKey: "C"}, account{PublicKey: "C", Previous: "B", PreviousUntil: 1060}},
	} {
		if got := c.next.follow(c.old, now, time.Minute); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
	// A leaked key goes at once if the key changes twice.
	b := account{PublicKey: "KEY_B"}.follow(account{PublicKey: "KEY_A"}, now, time.Minute)
	if conf := renderAccounts("KEY_SYS", map[string]account{"x": b}, 1); !strings.Contains(conf, "users: [{ nkey: KEY_B }, { nkey: KEY_A }]") {
		t.Errorf("after one change: %s", conf)
	}
	last := account{PublicKey: "KEY_C"}.follow(b, now, time.Minute)
	if conf := renderAccounts("KEY_SYS", map[string]account{"x": last}, 1); !strings.Contains(conf, "users: [{ nkey: KEY_C }, { nkey: KEY_B }]") || strings.Contains(conf, "KEY_A") {
		t.Errorf("after two changes: %s", conf)
	}
}

func TestEnvironmentNotReady(t *testing.T) {
	ctx := context.Background()
	c, _ := setup(t)

	create(t, c, environment("ghost", "dev"))
	waitReason(t, c, "ghost-dev", "NoProject")
	create(t, c, project("ghost"))
	waitReason(t, c, "ghost-dev", "Ready")

	// Someone else's namespace is neither taken over nor deleted.
	create(t, c, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fb-ghost-prod"}})
	create(t, c, environment("ghost", "prod"))
	waitReason(t, c, "ghost-prod", "NamespaceExists")
	if err := c.Delete(ctx, environment("ghost", "prod")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the environment to go", func() bool {
		return apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Name: "ghost-prod"}, &v1alpha1.Environment{}))
	})
	var ns corev1.Namespace
	if err := c.Get(ctx, client.ObjectKey{Name: "fb-ghost-prod"}, &ns); err != nil || !ns.DeletionTimestamp.IsZero() {
		t.Errorf("someone else's namespace: %v, deleted %v", err, ns.DeletionTimestamp)
	}

	// 1 GiB of 3 is taken.
	big := environment("ghost", "big")
	big.Spec.Limits.EventLog = ptr.To(resource.MustParse("2.5Gi"))
	create(t, c, big)
	waitReason(t, c, "ghost-big", "NoCapacity")
	if err := update(c, big, func(e *v1alpha1.Environment) { e.Spec.Limits.EventLog = ptr.To(resource.MustParse("2Gi")) }); err != nil {
		t.Fatal(err)
	}
	waitReason(t, c, "ghost-big", "Ready")
}

func TestNames(t *testing.T) {
	ctx := context.Background()
	c, _ := setup(t)
	wrongName := environment("a", "b")
	wrongName.Name = "other"
	for what, o := range map[string]client.Object{
		"a name that isn't {project}-{environment}": wrongName,
		"upper case":           environment("Shop", "dev"),
		"a long project":       project(strings.Repeat("a", 31)),
		"a dot in a project":   project("a.b"),
		"a leading digit":      project("1a"),
		"an empty environment": environment("shop", ""),
	} {
		if err := c.Create(ctx, o); !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v, want invalid", what, err)
		}
	}
	// a-b/c and a/b-c would share a namespace; the second can't exist.
	create(t, c, environment("a-b", "c"))
	if err := c.Create(ctx, environment("a", "b-c")); !apierrors.IsAlreadyExists(err) {
		t.Errorf("a/b-c beside a-b/c: %v, want already exists", err)
	}
	if err := update(c, environment("a-b", "c"), func(e *v1alpha1.Environment) { e.Spec.Project, e.Spec.Environment = "a", "b-c" }); !apierrors.IsInvalid(err) {
		t.Errorf("moving an environment to another project: %v, want invalid", err)
	}
}
