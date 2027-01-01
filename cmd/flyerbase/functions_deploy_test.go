package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// deployCluster is an API server with the Function CRD, and no controller.
func deployCluster(t *testing.T) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "deploy", "crds")}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}); err != nil {
		t.Fatal(err)
	}
	return c
}

// The Functions are what the kit makes of migrate/firebase-bridge/test/codebase.
func TestDeployOfAFirebaseCodebase(t *testing.T) {
	ctx := context.Background()
	c := deployCluster(t)
	golden, err := os.ReadFile("../../migrate/firebase-bridge/test/codebase/functions.yaml")
	if err != nil {
		t.Fatal(err)
	}
	deploy := func(yaml string, change ...func(*deployment)) (string, error) {
		t.Helper()
		file := filepath.Join(t.TempDir(), "functions.yaml")
		if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		d := &deployment{client: c, out: &out, namespace: "shop", codebase: "shop", poll: 10 * time.Millisecond}
		for _, f := range change {
			f(d)
		}
		fns, err := d.read([]string{file})
		if err != nil {
			return "", err
		}
		err = d.run(ctx, fns)
		return out.String(), err
	}
	names := []string{"admin-audit-on-any", "admin-clean-up", "every-morning", "inside-only", "on-gone", "on-order", "place-order", "resize-photo", "say-hello", "send-welcome", "thumbnail", "webhook"}
	all := func(what string, except ...string) string {
		var b strings.Builder
		for _, n := range names {
			if !slices.Contains(except, n) {
				b.WriteString(n + ": " + what + "\n")
			}
		}
		return b.String()
	}
	want := func(got string, err error, expected string) {
		t.Helper()
		if err != nil || got != expected {
			t.Fatalf("got %v and\n%s\nwant\n%s", err, got, expected)
		}
	}
	fails := func(err error, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if err == nil || !strings.Contains(err.Error(), p) {
				t.Fatalf("got %v, want an error with %q", err, p)
			}
		}
	}
	there := func() map[string]v1alpha1.Function {
		t.Helper()
		var l v1alpha1.FunctionList
		if err := c.List(ctx, &l, client.InNamespace("shop")); err != nil {
			t.Fatal(err)
		}
		out := map[string]v1alpha1.Function{}
		for _, f := range l.Items {
			out[f.Name] = f
		}
		return out
	}
	dry := func(d *deployment) { d.dryRun = true }
	prune := func(d *deployment) { d.prune = true }
	takeOver := func(d *deployment) { d.takeOver = true }
	only := func(names ...string) func(*deployment) { return func(d *deployment) { d.only = names } }

	// One that somebody made by hand stands in the way of all.
	byHand := &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "webhook"}, Spec: v1alpha1.FunctionSpec{Image: "mine", ServiceAccountName: "old"}}
	if err := c.Create(ctx, byHand); err != nil {
		t.Fatal(err)
	}
	_, err = deploy(string(golden))
	fails(err, "nothing is changed", "isn't set: flyerbase functions secrets set ", " -namespace shop -codebase shop")
	values := map[string][]byte{}
	for line := range strings.Lines(string(golden)) {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "key: "); ok {
			values[strings.Trim(name, `"`)] = []byte("x")
		}
	}
	if err := c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "shop-secrets"}, Data: values}); err != nil {
		t.Fatal(err)
	}
	_, err = deploy(string(golden))
	fails(err, "nothing is changed", "webhook: it is in the namespace already and isn't of a codebase", "-take-over")
	if n := len(there()); n != 1 {
		t.Fatalf("%d functions are there, want the one made by hand", n)
	}

	out, err := deploy(string(golden), dry, takeOver)
	want(out, err, all("would be created", "webhook")+"webhook: would be changed\n")
	if n := len(there()); n != 1 {
		t.Fatalf("a dry run left %d functions", n)
	}
	out, err = deploy(string(golden), takeOver)
	want(out, err, all("created", "webhook")+"webhook: changed\n")
	now := there()
	if f := now["webhook"]; f.Spec.ServiceAccountName != "" || !f.Spec.HTTP.Public || f.Spec.Args[2] != "webhook" || f.Labels[codebaseLabel] != "shop" {
		t.Errorf("webhook is %+v with the labels %v", f.Spec, f.Labels)
	}
	if f := now["admin-clean-up"]; f.Annotations[exportAnnotation] != "admin.cleanUp" {
		t.Errorf("admin-clean-up has the annotations %v", f.Annotations)
	}

	// The cluster's defaults, and what others put on a Function, are no change.
	f := now["on-order"]
	f.Labels["team"] = "orders"
	if err := c.Update(ctx, &f); err != nil {
		t.Fatal(err)
	}
	out, err = deploy(string(golden))
	want(out, err, all("unchanged"))
	if got := there()["on-order"]; got.Generation != 1 || got.Labels["team"] != "orders" {
		t.Errorf("on-order has the generation %d and the labels %v", got.Generation, got.Labels)
	}

	// Another codebase in the same namespace keeps away from it, also with -prune.
	other := func(d *deployment) { d.codebase = "mail" }
	mail := "apiVersion: flyerbase.dev/v1alpha1\nkind: Function\nmetadata: {name: send}\nspec: {image: mail}\n"
	out, err = deploy(mail, other, prune)
	want(out, err, "send: created\n")
	_, err = deploy(string(golden), other)
	fails(err, `webhook: it is in the namespace already and is of the codebase "shop"`)

	// A new build, for one function by its name in the code.
	next := strings.ReplaceAll(string(golden), strings.Repeat("0", 64), strings.Repeat("1", 64))
	out, err = deploy(next, only("placeOrder", "webhook"))
	want(out, err, "place-order: changed\nwebhook: changed\n")
	_, err = deploy(next, only("placeOrders"))
	fails(err, "-only names functions that the files don't have: placeOrders")
	_, err = deploy(next, only("webhook"), prune)
	fails(err, "-prune")

	// The export admin.cleanUp is gone.
	parts := strings.Split(next, "---\n")
	next = strings.Join(slices.DeleteFunc(parts, func(p string) bool { return strings.Contains(p, "admin-clean-up") }), "---\n")
	rest := strings.NewReplacer("place-order: changed", "place-order: unchanged", "webhook: changed", "webhook: unchanged").Replace(all("changed", "admin-clean-up"))
	out, err = deploy(next)
	want(out, err, rest+"admin-clean-up: not in the files, left as it is (-prune deletes it)\n")
	out, err = deploy(next, prune, dry)
	want(out, err, all("unchanged", "admin-clean-up")+"admin-clean-up: would be deleted\n")
	out, err = deploy(next, prune)
	want(out, err, all("unchanged", "admin-clean-up")+"admin-clean-up: deleted\n")
	now = there()
	if _, ok := now["send"]; !ok || len(now) != len(names) {
		t.Errorf("%d functions are left, send among them: %v", len(now), ok)
	}

	// The cluster refuses one, so none is changed.
	broken := strings.Replace(strings.ReplaceAll(next, strings.Repeat("1", 64), strings.Repeat("2", 64)), "concurrency: 20", "concurrency: -20", 1)
	_, err = deploy(broken)
	fails(err, "nothing is changed", "place-order: ", "concurrency")
	if got := there()["webhook"].Spec.Image; !strings.Contains(got, strings.Repeat("1", 64)) {
		t.Errorf("webhook runs %s", got)
	}

	// Ready counts for the Function as it is now, not for what it was before.
	send := there()["send"]
	setReady := func(status metav1.ConditionStatus, message string) {
		t.Helper()
		send = there()["send"]
		send.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: status, Reason: "Because", Message: message,
			ObservedGeneration: send.Generation, LastTransitionTime: metav1.Now()}}
		if err := c.Status().Update(ctx, &send); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(d *deployment) { d.wait = 300 * time.Millisecond }
	setReady(metav1.ConditionTrue, "")
	out, err = deploy(mail, other, wait)
	want(out, err, "send: unchanged\nsend: ready\n")
	_, err = deploy(strings.Replace(mail, "image: mail", "image: mail2", 1), other, wait)
	fails(err, "deployed, but not ready after 300ms", "send: the function controller has said nothing about it yet")
	setReady(metav1.ConditionFalse, "no such image")
	_, err = deploy(strings.Replace(mail, "image: mail", "image: mail2", 1), other, wait)
	fails(err, "send: Because: no such image")
}

// A client that limits its own requests refuses one right away that would have to wait for
// its turn past its deadline. What gets said is still that the function isn't ready.
func TestDeployWaitsWithABusyClient(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)
	fn := &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "send"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fn).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if end, ok := ctx.Deadline(); ok && time.Until(end) < 50*time.Millisecond {
				return errors.New("client rate limiter Wait returned an error: rate: Wait(n=1) would exceed context deadline")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	d := &deployment{client: c, out: io.Discard, namespace: "shop", wait: 200 * time.Millisecond, poll: 10 * time.Millisecond}
	err := d.ready(t.Context(), []*v1alpha1.Function{fn})
	if err == nil || !strings.Contains(err.Error(), "deployed, but not ready after 200ms") {
		t.Fatalf("ready: %v", err)
	}
}

func TestDeployRefusesFiles(t *testing.T) {
	const head = "apiVersion: flyerbase.dev/v1alpha1\nkind: Function\n"
	for name, tt := range map[string]struct{ yaml, want string }{
		"no function":   {"kind: ConfigMap\napiVersion: v1\n", "the files have no Function"},
		"twice":         {head + "metadata: {name: a}\nspec: {image: x}\n---\n" + head + "metadata: {name: a}\nspec: {image: y}\n", `function "a": it is in`},
		"namespace":     {head + "metadata: {name: a, namespace: other}\nspec: {image: x}\n", `puts it in the namespace "other"`},
		"codebase":      {head + "metadata: {name: a, labels: {flyerbase.dev/codebase: other}}\nspec: {image: x}\n", `of the codebase "other"`},
		"unknown field": {head + "metadata: {name: a}\nspec: {image: x, imagee: y}\n", "imagee"},
		"cron":          {head + "metadata: {name: a}\nspec: {image: x, trigger: {schedule: {cron: '0 9 * * *'}}}\n", `function "a"`},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "f.yaml")
			if err := os.WriteFile(file, []byte(tt.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := (&deployment{namespace: "shop", codebase: "shop"}).read([]string{file})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
}
