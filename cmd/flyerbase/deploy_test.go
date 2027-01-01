package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// deployedSites is a deploy API with one site.
type deployedSites struct {
	sites
	live string // the release's content
	err  error
}

func (s *deployedSites) content(m *hosting.Manifest) string {
	b, _ := json.Marshal(m)
	return string(b)
}

func (s *deployedSites) Compare(_ context.Context, _, _ string, m *hosting.Manifest) (*hosting.Changes, error) {
	c := &hosting.Changes{Release: "r"}
	if s.live != s.content(m) {
		c.New = []string{"/index.html"}
	}
	return c, s.err
}

func (s *deployedSites) Upload(_ context.Context, _ string, m *hosting.Manifest, _ map[string]string) (string, int, error) {
	return s.content(m), 1, nil
}

func (s *deployedSites) Release(_ context.Context, _, _, release string, _ event.Origin) (*hosting.Pointer, error) {
	if s.live == release {
		return nil, nil
	}
	s.live = release
	return &hosting.Pointer{}, nil
}

// anEnvironment has two replicas of the data and the rules service. They read their
// files again a moment after a change, one later than the other.
type anEnvironment struct {
	client  client.Client
	deploy  *appDeploy
	sites   *deployedSites
	writes  atomic.Int32
	order   []string
	badFn   string // a function that never gets ready
	noIndex atomic.Bool
	out     strings.Builder
}

func newEnvironment(t *testing.T) *anEnvironment {
	t.Helper()
	e := &anEnvironment{sites: &deployedSites{}}
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	mounting := func(name, path, cm string, args ...string) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-shop-dev", Name: name}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Args: args, VolumeMounts: []corev1.VolumeMount{{Name: "v", MountPath: path}}}},
			Volumes:    []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: cm}}}}}}}}}
	}
	objects := []client.Object{
		&v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: "shop-dev"}, Spec: v1alpha1.EnvironmentSpec{Project: "shop", Environment: "dev"},
			Status: v1alpha1.EnvironmentStatus{Namespace: "fb-shop-dev"}},
		mounting("flyerbase-data", indexMount, "ix"), mounting("flyerbase-rules", rulesMount, "ru"),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-shop-dev", Name: "ix"}, Data: map[string]string{indexesKey: `{"indexes": []}`}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-shop-dev", Name: "ru"}, Data: map[string]string{"old.cedar": "x"}},
	}
	for _, app := range []string{"flyerbase-data", "flyerbase-rules"} {
		for _, n := range []string{"-a", "-b"} {
			objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-shop-dev", Name: app + n, UID: types.UID(app + n),
				Labels: map[string]string{"app.kubernetes.io/name": app}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}})
		}
	}
	e.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&v1alpha1.Function{}).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			var so client.UpdateOptions
			so.ApplyOptions(opts)
			if len(so.DryRun) == 0 {
				e.writes.Add(1)
				e.order = append(e.order, o.GetName())
			}
			return e.controller(ctx, c, o, c.Update(ctx, o, opts...), len(so.DryRun) > 0)
		},
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			var so client.CreateOptions
			so.ApplyOptions(opts)
			if len(so.DryRun) == 0 {
				e.writes.Add(1)
				e.order = append(e.order, o.GetName())
			}
			return e.controller(ctx, c, o, c.Create(ctx, o, opts...), len(so.DryRun) > 0)
		},
	}).Build()
	e.deploy = &appDeploy{client: e.client, sites: e.sites, out: &e.out, project: "shop", env: "dev", channel: "live", timeout: 5 * time.Second, poll: 5 * time.Millisecond,
		reach: func(_ context.Context, pod string, port int) (string, error) {
			srv := httptest.NewServer(e.pod(pod, port))
			t.Cleanup(srv.Close)
			return srv.URL, nil
		}}
	if err := e.deploy.find(t.Context()); err != nil || e.deploy.namespace != "fb-shop-dev" {
		t.Fatalf("found %q, %v", e.deploy.namespace, err)
	}
	return e
}

// controller makes a Function ready at once.
func (e *anEnvironment) controller(ctx context.Context, c client.Client, o client.Object, err error, dry bool) error {
	fn, ok := o.(*v1alpha1.Function)
	if !ok || err != nil || dry || fn.Name == e.badFn {
		return err
	}
	meta.SetStatusCondition(&fn.Status.Conditions, metav1.Condition{Type: "Ready", Status: "True", Reason: "Ready", ObservedGeneration: fn.Generation})
	return c.Status().Update(ctx, fn)
}

func (e *anEnvironment) pod(name string, port int) http.HandlerFunc {
	var asked atomic.Int32
	late := int32(2)
	if strings.HasSuffix(name, "-b") {
		late = 5
	}
	file := func(r *http.Request, cm string) map[string]string {
		var c corev1.ConfigMap
		_ = e.client.Get(r.Context(), client.ObjectKey{Namespace: "fb-shop-dev", Name: cm}, &c)
		return c.Data
	}
	return func(w http.ResponseWriter, r *http.Request) {
		old := asked.Add(1) < late
		switch {
		case port == 8080 && r.URL.Path == "/indexes":
			conf, _ := query.ParseIndexConfig(strings.NewReader(file(r, "ix")[indexesKey]))
			now := projection.IndexesNow{Revision: conf.Revision}
			for _, ix := range conf.Indexes {
				st := projection.IndexState{Index: ix.String(), Name: ix.Name(), State: projection.IndexReady}
				if asked.Load() < late+2 {
					st.State = projection.IndexBuilding
				}
				if e.noIndex.Load() {
					st.State, st.Error = projection.IndexFailed, "a value is too long"
				}
				now.Indexes = append(now.Indexes, st)
			}
			if old {
				now.Revision = "old"
			}
			_ = json.NewEncoder(w).Encode(now)
		case port == 8181 && r.URL.Path == "/healthz":
			src := map[string][]byte{}
			for k, v := range file(r, "ru") {
				src[k] = []byte(v)
			}
			rev := "old"
			if rs, err := rules.LoadFiles("ru", src); err == nil && !old {
				rev = rs.Revision
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"rulesetRevision": rev})
		default:
			http.NotFound(w, r)
		}
	}
}

const shopFunctions = `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata: {name: on-order}
spec:
  image: example.com/shop:1
  trigger: {document: {path: "orders/{id}"}}
---
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata: {name: nightly}
spec:
  image: example.com/shop:1
  trigger: {schedule: {cron: "0 0 3 * * *"}}
`

func shopApp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{
		"flyerbase.yaml":           "rules: rules\nindexes: ix.json\nfunctions: {codebase: shop, files: [fn.yaml], prune: true}\nsites: {www: {dir: dist}}\n",
		"rules/schema.cedarschema": "entity User; entity Order; action get appliesTo {principal: User, resource: Order};",
		"rules/orders.cedar":       "permit (principal, action, resource);",
		"ix.json":                  `{"indexes": [{"collectionGroup": "orders", "queryScope": "COLLECTION", "fields": [{"fieldPath": "shop", "order": "ASCENDING"}, {"fieldPath": "due", "order": "DESCENDING"}]}]}`,
		"fn.yaml":                  shopFunctions,
		"dist/index.html":          "hello",
	} {
		file := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte(text), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func (e *anEnvironment) run(t *testing.T, dir string) (string, *deployReport, error) {
	t.Helper()
	app, err := readAppFile(filepath.Join(dir, "flyerbase.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.deploy.run(t.Context(), app, dir)
	if r == nil {
		t.Fatalf("no report: %v", err)
	}
	var states []string
	for _, p := range r.Parts {
		states = append(states, strings.TrimSpace(p.Kind+" "+p.Name)+": "+p.State)
	}
	return strings.Join(states, ", "), r, err
}

func write(t *testing.T, text string, path ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(path...), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDeployAnApp(t *testing.T) {
	e, dir := newEnvironment(t), shopApp(t)
	expect := func(want string, live bool, writes int32) *deployReport {
		t.Helper()
		before := e.writes.Load()
		got, r, err := e.run(t, dir)
		if got != want || r.Live != live || (err == nil) != (live || e.deploy.dryRun) || e.writes.Load()-before != writes {
			t.Fatalf("got %s\nwant %s\nlive %v, %d writes, %v\n%s", got, want, r.Live, e.writes.Load()-before, err, e.out.String())
		}
		return r
	}
	const everything = "indexes: changed, rules: changed, function nightly: changed, function on-order: changed, site www: changed"
	e.deploy.dryRun = true
	expect(everything, false, 0)
	e.deploy.dryRun = false
	e.order = nil
	expect(everything, true, 4)
	if got := strings.Join(e.order, " "); got != "ix ru nightly on-order" {
		t.Errorf("in the order %s", got)
	}
	var out strings.Builder
	r := expect("indexes: unchanged, rules: unchanged, function nightly: unchanged, function on-order: unchanged, site www: unchanged", true, 0)
	if err := r.print(&out, false); err != nil || !strings.Contains(out.String(), "Nothing changed: shop-dev runs all of this already") {
		t.Errorf("%v, %s", err, out.String())
	}

	// Without one function in the files it is deleted, and the rest stays.
	onOrder, _, _ := strings.Cut(shopFunctions, "---")
	write(t, onOrder, dir, "fn.yaml")
	expect("indexes: unchanged, rules: unchanged, function on-order: unchanged, function nightly: changed, site www: unchanged", true, 0)
	if err := e.client.Get(t.Context(), client.ObjectKey{Namespace: "fb-shop-dev", Name: "nightly"}, &v1alpha1.Function{}); err == nil {
		t.Error("the function is still there")
	}
}

// A part that isn't right changes nothing, and says so beside the others.
func TestDeployChecksFirst(t *testing.T) {
	e, dir := newEnvironment(t), shopApp(t)
	fails := func(part int, why string) {
		t.Helper()
		_, r, err := e.run(t, dir)
		if err == nil || r.Live || e.writes.Load() != 0 {
			t.Fatalf("live %v, %d writes, %v", r.Live, e.writes.Load(), err)
		}
		for i, p := range r.Parts {
			if (p.State == partFailed) != (i == part) || i != part && p.State != partNotStarted {
				t.Errorf("%+v", p)
			}
		}
		if !strings.Contains(r.Parts[part].Message, why) {
			t.Errorf("says %q, want %q", r.Parts[part].Message, why)
		}
	}
	good, _ := os.ReadFile(filepath.Join(dir, "rules/orders.cedar"))
	write(t, `permit (principal, action, resource) when { resource.nothing == 1 };`, dir, "rules/orders.cedar")
	fails(1, "nothing")
	write(t, string(good), dir, "rules/orders.cedar")
	write(t, "{}", dir, "rules/paths.json")
	fails(1, "rules.imported=true")
	_ = os.Remove(filepath.Join(dir, "rules/paths.json"))
	e.sites.err = errors.New("may not release www")
	fails(4, "may not release www")
	e.sites.err = nil
	write(t, "kind: Function\n", dir, "fn.yaml")
	fails(2, "")
	write(t, shopFunctions, dir, "fn.yaml")

	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: "fb-shop-dev", Name: "ix"}
	if err := e.client.Get(t.Context(), key, &cm); err != nil {
		t.Fatal(err)
	}
	cm.Labels = map[string]string{"app.kubernetes.io/managed-by": "Helm"}
	if err := e.client.Update(t.Context(), &cm); err != nil {
		t.Fatal(err)
	}
	e.writes.Store(0)
	fails(0, "data.indexesConfigMap")
}

// What comes after a failed part isn't started, and the next run goes on from there.
func TestDeployStopsAtAFailure(t *testing.T) {
	e, dir := newEnvironment(t), shopApp(t)
	e.noIndex.Store(true)
	got, r, err := e.run(t, dir)
	if err == nil || r.Live || got != "indexes: failed, rules: not started, function nightly: not started, function on-order: not started, site www: not started" ||
		!strings.Contains(r.Parts[0].Message, "a value is too long") {
		t.Fatalf("%s, %v, %+v", got, err, r.Parts[0])
	}
	e.noIndex.Store(false)
	e.badFn, e.deploy.timeout = "on-order", 300*time.Millisecond
	got, r, err = e.run(t, dir)
	if err == nil || r.Live || got != "indexes: unchanged, rules: changed, function nightly: changed, function on-order: failed, site www: not started" ||
		!strings.Contains(r.Parts[3].Message, "not ready") || e.sites.live != "" {
		t.Fatalf("%s, %v, %+v", got, err, r.Parts[3])
	}
	e.badFn, e.deploy.timeout = "", 5*time.Second
	var fn v1alpha1.Function
	if err := e.client.Get(t.Context(), client.ObjectKey{Namespace: "fb-shop-dev", Name: "on-order"}, &fn); err != nil {
		t.Fatal(err)
	}
	if err := e.controller(t.Context(), e.client, &fn, nil, false); err != nil {
		t.Fatal(err)
	}
	if got, r, err = e.run(t, dir); err != nil || !r.Live || got != "indexes: unchanged, rules: unchanged, function nightly: unchanged, function on-order: unchanged, site www: changed" {
		t.Fatalf("%s, %v", got, err)
	}
}

func TestReadAppFile(t *testing.T) {
	dir := t.TempDir()
	for text, why := range map[string]string{
		"":                        "names no",
		"rule: x":                 "rule",
		"functions: {files: [a]}": "codebase",
		"sites: {www: {}}":        "dir",
	} {
		write(t, text, dir, "app.yaml")
		if _, err := readAppFile(filepath.Join(dir, "app.yaml")); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%q: %v", text, err)
		}
	}
}

// A rewrite to a function that isn't there only answers 502 once the site is live.
func TestDeployWarnsAboutRewritesToNoFunction(t *testing.T) {
	e, dir := newEnvironment(t), shopApp(t)
	for _, o := range []client.Object{
		&v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-shop-dev", Name: "by-hand"}},
		&v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Namespace: "elsewhere", Name: "far-away"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-shop-dev", Name: "renderer"}},
	} {
		if err := e.client.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	write(t, "functions: {codebase: shop, files: [fn.yaml], prune: true}\nsites: {www: {dir: dist, config: firebase.json}}\n", dir, "flyerbase.yaml")
	write(t, `{"hosting": {"rewrites": [
		{"source": "/night", "function": "nightly"}, {"source": "/order", "function": "onOrder"}, {"source": "/hand", "function": "byHand"},
		{"source": "/page", "function": "renderer"}, {"source": "/pay/**", "function": "placeOrder"}, {"regex": "/far/.*", "function": "farAway"},
		{"source": "**", "destination": "/index.html"}]}}`, dir, "firebase.json")
	expect := func(live bool, want ...string) {
		t.Helper()
		_, r, err := e.run(t, dir)
		if err != nil || r.Live != live || !slices.Equal(r.Warnings, want) {
			t.Fatalf("live %v, %v, warnings:\n%s", r.Live, err, strings.Join(r.Warnings, "\n"))
		}
		var out strings.Builder
		if err := r.print(&out, false); err != nil || strings.Count(out.String(), "warning: ") != len(want) {
			t.Errorf("%v, %s", err, out.String())
		}
	}
	const pay = "site www: /pay/** leads to the function place-order, which fb-shop-dev doesn't have"
	const far = "site www: /far/.* leads to the function far-away, which fb-shop-dev doesn't have"
	e.deploy.dryRun = true
	expect(false, pay, far)
	e.deploy.dryRun = false
	expect(true, pay, far)

	// This deploy takes nightly away.
	onOrder, _, _ := strings.Cut(shopFunctions, "---")
	write(t, onOrder, dir, "fn.yaml")
	expect(true, "site www: /night leads to the function nightly, which fb-shop-dev doesn't have", pay, far)
}
