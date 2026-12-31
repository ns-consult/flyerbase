package functions

import (
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

var update = flag.Bool("update", false, "write testdata/public/routes.yaml")

// chartEdge is the ConfigMap of the example environment in the chart.
func chartEdge(t *testing.T) *corev1.ConfigMap {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "charts", "flyerbase-env", "edge", "functions.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{}
	if err := yaml.UnmarshalStrict(raw, cm); err != nil {
		t.Fatal(err)
	}
	if cm.Name != EdgeConfigMap {
		t.Fatalf("the chart's ConfigMap is %s", cm.Name)
	}
	return cm
}

// What the controller makes for public functions: one as it comes, one that
// callers know by another name, and one with a timeout and limits of its own. hack/check-edge.sh puts the file through Envoy Gateway,
// and hack/edge-limits.sh sends requests through it.
func TestPublicObjects(t *testing.T) {
	edge, err := parseEdge(chartEdge(t).Data[EdgeKey])
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	got.WriteString("# Made by go test ./internal/functions -run TestPublicObjects -update\n")
	for _, f := range []struct {
		name    string
		timeout time.Duration
		http    v1alpha1.FunctionHTTP
	}{
		{"hello", 0, v1alpha1.FunctionHTTP{Public: true}},
		{"place-order", 0, v1alpha1.FunctionHTTP{Public: true, Name: "placeOrder"}},
		{"export", 9 * time.Minute, v1alpha1.FunctionHTTP{Public: true, Limits: &v1alpha1.RequestLimits{Address: ptr.To[int32](5), Guests: ptr.To[int32](50)}}},
	} {
		fn := &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: f.name, Namespace: "fb-demo-dev"}, Spec: v1alpha1.FunctionSpec{HTTP: &f.http}}
		objs, err := publicObjects(fn, callersName(fn), "http://"+f.name+".fb-demo-dev.svc.cluster.local", edge, f.timeout)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			raw, err := yaml.Marshal(o.Object)
			if err != nil {
				t.Fatal(err)
			}
			got.WriteString("---\n")
			got.Write(raw)
		}
	}
	file := filepath.Join("testdata", "public", "routes.yaml")
	if *update {
		if err := os.WriteFile(file, got.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Errorf("%s is out of date: run this test with -update and look at the difference", file)
	}
}

func TestParseEdge(t *testing.T) {
	const limits = "\nlimits: {caller: 1, address: 1, callers: 1, guests: 1}"
	for raw, want := range map[string]string{
		"url: https://api.example.com\nparentRef: {name: edge}" + limits:                                     "",
		"url: api.example.com\nparentRef: {name: edge}" + limits:                                             "not an address",
		"url: https://api.example.com" + limits:                                                              "parentRef is missing",
		"url: https://api.example.com\nparentRef: {name: edge}":                                              "each at least 1",
		"url: https://api.example.com\nparentRef: {name: edge}\nlimits: {caller: 1, everybody: 1}":           "everybody",
		"url: https://api.example.com\nparentRef: {name: edge}\nlimits: {caller: 1, address: 1, callers: 1}": "each at least 1",
	} {
		_, err := parseEdge(raw)
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", raw, err, want)
		}
	}
}

func TestPublicFunction(t *testing.T) {
	c := setupWith(t, []string{filepath.Join("testdata", "edge")})
	ctx := context.Background()
	const ns = "fb-demo-dev"
	namespace(t, c, ns, map[string]string{ProjectLabel: "demo", EnvLabel: "dev"})
	get := func(kind schema.GroupVersionKind, name string) (*unstructured.Unstructured, error) {
		o := &unstructured.Unstructured{}
		o.SetGroupVersionKind(kind)
		return o, c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, o)
	}
	function := func(name string) *v1alpha1.Function {
		t.Helper()
		var fn v1alpha1.Function
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &fn); err != nil {
			t.Fatal(err)
		}
		return &fn
	}
	// public waits until the condition has the reason.
	public := func(name, reason string) *metav1.Condition {
		t.Helper()
		var cond *metav1.Condition
		eventually(t, "Public "+reason+" of "+name, func() bool {
			cond = meta.FindStatusCondition(function(name).Status.Conditions, "Public")
			return cond != nil && cond.Reason == reason
		})
		return cond
	}
	change := func(name string, f func(*v1alpha1.FunctionSpec)) {
		t.Helper()
		eventually(t, "a change of "+name, func() bool {
			fn := function(name)
			f(&fn.Spec)
			err := c.Update(ctx, fn)
			if err != nil && !apierrors.IsConflict(err) {
				t.Fatal(err)
			}
			return err == nil
		})
	}
	// gateway plays Envoy Gateway: it takes what is there, or doesn't.
	gateway := func(kind schema.GroupVersionKind, name, field, status, reason string) {
		t.Helper()
		eventually(t, kind.Kind+" "+name, func() bool {
			o, err := get(kind, name)
			if err != nil {
				return false
			}
			o.Object["status"] = map[string]any{field: []any{map[string]any{"conditions": []any{map[string]any{
				"type": "Accepted", "status": status, "reason": reason, "message": "says the gateway",
				"observedGeneration": o.GetGeneration(), "lastTransitionTime": "2026-12-30T00:00:00Z"}}}}}
			return c.Status().Update(ctx, o) == nil
		})
	}
	create := func(name string, spec v1alpha1.FunctionSpec) error {
		spec.Image = "img"
		return c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec})
	}
	open := &v1alpha1.FunctionHTTP{Public: true}
	for name, spec := range map[string]v1alpha1.FunctionSpec{
		"hello":   {HTTP: open, Timeout: dur(2 * time.Minute)},
		"private": {},
		"closed":  {HTTP: &v1alpha1.FunctionHTTP{}},
	} {
		if err := create(name, spec); err != nil {
			t.Fatal(err)
		}
	}

	// Anyone could send a public function made-up events.
	if err := create("both", v1alpha1.FunctionSpec{HTTP: open, Trigger: &v1alpha1.FunctionTrigger{Task: &v1alpha1.TaskTrigger{}}}); err == nil ||
		!strings.Contains(err.Error(), "can't be public") {
		t.Errorf("a public function with a trigger: %v", err)
	}
	if err := create("limits", v1alpha1.FunctionSpec{HTTP: &v1alpha1.FunctionHTTP{Limits: &v1alpha1.RequestLimits{Caller: ptr.To[int32](1)}}}); err == nil ||
		!strings.Contains(err.Error(), "set public too") {
		t.Errorf("limits of a function that isn't public: %v", err)
	}

	for _, name := range []string{"hello", "private", "closed"} {
		knativeIsReady(t, c, ns, name)
	}
	if cond := public("hello", "NoEdge"); !strings.Contains(cond.Message, "edge.enabled") {
		t.Errorf("without the edge: %+v", cond)
	}

	// The environment gets its edge.
	cm := chartEdge(t)
	cm.Namespace = ns
	if err := c.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	public("hello", "Pending")
	gateway(trafficPolicy, "function-hello", "ancestors", "True", "Accepted")
	gateway(httpRoute, "function-hello", "parents", "False", "NoMatchingParent")
	if cond := public("hello", "NoMatchingParent"); cond.Message != "says the gateway" {
		t.Errorf("a route that was refused: %+v", cond)
	}
	gateway(httpRoute, "function-hello", "parents", "True", "Accepted")
	public("hello", "Public")
	if u := function("hello").Status.PublicURL; u != "http://demo-dev.flyerbase.localhost/functions/hello" {
		t.Errorf("public URL %q", u)
	}
	timeout := func() string {
		o, err := get(trafficPolicy, "function-hello")
		if err != nil {
			t.Fatal(err)
		}
		s, _, _ := unstructured.NestedString(o.Object, "spec", "timeout", "http", "requestTimeout")
		return s
	}
	if s := timeout(); s != "2m5s" {
		t.Errorf("the route's timeout is %s", s)
	}
	for _, name := range []string{"private", "closed"} {
		if _, err := get(httpRoute, "function-"+name); !apierrors.IsNotFound(err) {
			t.Errorf("%s has a route: %v", name, err)
		}
		if meta.FindStatusCondition(function(name).Status.Conditions, "Public") != nil {
			t.Errorf("%s says something about being public", name)
		}
	}
	// Even a public function can't be reached around the edge.
	ksvc, err := get(KnativeService, "hello")
	if err != nil || ksvc.GetLabels()["networking.knative.dev/visibility"] != "cluster-local" {
		t.Errorf("Knative Service: %v %v", ksvc.GetLabels(), err)
	}

	change("hello", func(s *v1alpha1.FunctionSpec) { s.Timeout = dur(9 * time.Minute) })
	eventually(t, "the new timeout", func() bool { return timeout() == "9m5s" })

	// A function that is closed loses its route, also when something else in
	// it is wrong.
	change("hello", func(s *v1alpha1.FunctionSpec) { s.HTTP.Public, s.Timeout = false, dur(time.Hour) })
	for _, kind := range []schema.GroupVersionKind{httpRoute, trafficPolicy, edgeBackend} {
		eventually(t, "no "+kind.Kind, func() bool { _, err := get(kind, "function-hello"); return apierrors.IsNotFound(err) })
	}
	eventually(t, "no public URL", func() bool {
		st := function("hello").Status
		return st.PublicURL == "" && meta.FindStatusCondition(st.Conditions, "Public") == nil
	})

	// Callers know a function by a name that no resource can have. The older
	// one of two has it, until it goes.
	taken := func(name string) string {
		return public(name, "NameTaken").Message
	}
	paths := func(name string) []string {
		o, err := get(httpRoute, "function-"+name)
		if err != nil {
			t.Fatal(err)
		}
		rules, _, _ := unstructured.NestedSlice(o.Object, "spec", "rules")
		var out []string
		for _, r := range rules {
			matches, _, _ := unstructured.NestedSlice(r.(map[string]any), "matches")
			v, _, _ := unstructured.NestedString(matches[0].(map[string]any), "path", "value")
			out = append(out, v)
		}
		return out
	}
	serve := func(name, callers string) {
		t.Helper()
		if err := create(name, v1alpha1.FunctionSpec{HTTP: &v1alpha1.FunctionHTTP{Public: true, Name: callers}}); err != nil {
			t.Fatal(err)
		}
		knativeIsReady(t, c, ns, name)
		gateway(trafficPolicy, "function-"+name, "ancestors", "True", "Accepted")
		gateway(httpRoute, "function-"+name, "parents", "True", "Accepted")
	}
	serve("place-order", "placeOrder")
	public("place-order", "Public")
	if u := function("place-order").Status.PublicURL; u != "http://demo-dev.flyerbase.localhost/functions/placeOrder" {
		t.Errorf("public URL %q", u)
	}
	if got := paths("place-order"); !slices.Equal(got, []string{"/functions/placeOrder", "/functions/place-order"}) {
		t.Errorf("paths %q", got)
	}
	// Both may be of the same second: then the names decide, and this one's is later.
	serve("z-order", "placeOrder")
	if msg := taken("z-order"); !strings.Contains(msg, "the function place-order has the name placeOrder") {
		t.Errorf("a name that is taken: %s", msg)
	}
	if got := paths("z-order"); !slices.Equal(got, []string{"/functions/z-order"}) {
		t.Errorf("paths %q", got)
	}
	// A function's own name comes before one that another asks for.
	serve("claims", "own")
	public("claims", "Public")
	serve("own", "")
	public("own", "Public")
	eventually(t, "another's own name", func() bool { return len(paths("claims")) == 1 })
	gateway(httpRoute, "function-claims", "parents", "True", "Accepted")
	if msg := taken("claims"); !strings.Contains(msg, "the function own has") {
		t.Errorf("another's own name: %s", msg)
	}
	if err := c.Delete(ctx, function("place-order")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the name of the function that went", func() bool { return len(paths("z-order")) == 2 })
	gateway(httpRoute, "function-z-order", "parents", "True", "Accepted")
	public("z-order", "Public")
	for _, h := range []v1alpha1.FunctionHTTP{{Name: "placeOrder"}, {Public: true, Name: "a/b"}, {Public: true, Name: "1st"}} {
		if err := create("refused", v1alpha1.FunctionSpec{HTTP: &h}); err == nil {
			t.Errorf("%+v was accepted", h)
		}
	}

	// One whose environment leaves the edge loses its route too.
	change("private", func(s *v1alpha1.FunctionSpec) { s.HTTP = open })
	eventually(t, "a route", func() bool { _, err := get(httpRoute, "function-private"); return err == nil })
	if err := c.Delete(ctx, cm); err != nil {
		t.Fatal(err)
	}
	eventually(t, "no route", func() bool { _, err := get(httpRoute, "function-private"); return apierrors.IsNotFound(err) })
	public("private", "NoEdge")
}

// A cluster without Envoy Gateway runs functions as before.
func TestPublicFunctionWithoutGateway(t *testing.T) {
	c := setup(t)
	const ns = "fb-demo-dev"
	namespace(t, c, ns, map[string]string{ProjectLabel: "demo", EnvLabel: "dev"})
	if err := c.Create(context.Background(), &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "hello", Namespace: ns},
		Spec: v1alpha1.FunctionSpec{Image: "img", HTTP: &v1alpha1.FunctionHTTP{Public: true}}}); err != nil {
		t.Fatal(err)
	}
	knativeIsReady(t, c, ns, "hello")
	eventually(t, "Ready, and not public", func() bool {
		var fn v1alpha1.Function
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "hello"}, &fn); err != nil {
			return false
		}
		cond := meta.FindStatusCondition(fn.Status.Conditions, "Public")
		return meta.IsStatusConditionTrue(fn.Status.Conditions, "Ready") && cond != nil && cond.Reason == "NoEdge"
	})
}
