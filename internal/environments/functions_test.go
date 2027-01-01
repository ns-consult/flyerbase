package environments

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/functions"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// packed is a folder of functions with one file.
func packed(t *testing.T, name, text string) *v1alpha1.EnvironmentFunctions {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if err := errors.Join(json.NewEncoder(w).Encode(map[string]string{name: text}), w.Close()); err != nil {
		t.Fatal(err)
	}
	return &v1alpha1.EnvironmentFunctions{Files: b.Bytes()}
}

func TestCheckFiles(t *testing.T) {
	for _, name := range []string{"index.js", ".env.beta", "lib/a.js", "packages/@acme/pay.js"} {
		if err := checkFiles(packed(t, name, "x").Files); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"", ".", "../a", "/a", "a/../b", `a\b`, "a\x00", "node_modules/firebase-functions/index.js", "lib/node_modules/a.js"} {
		if checkFiles(packed(t, name, "x").Files) == nil {
			t.Errorf("%q is taken", name)
		}
	}
	// A few KB that are 9 MB.
	if err := checkFiles(packed(t, "a", strings.Repeat("a", 9<<20)).Files); err == nil || !strings.Contains(err.Error(), "MiB") {
		t.Error(err)
	}
	if checkFiles([]byte("x")) == nil {
		t.Error("what isn't packed is taken")
	}
}

// The image can be pinned in the values, where those of the services are.
func TestFunctionsImage(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tt := range []struct{ values, want string }{
		{"", ""},
		{"images: {digests: {flyerbase-app-functions: \"\"}}", ""},
		{"images: {digests: {flyerbase-app-functions: \"" + digest + "\"}}", "us-east1-docker.pkg.dev/flyer-base/flyerbase/flyerbase-app-functions@" + digest},
		{"images: {repository: reg.example.com/a, digests: {flyerbase-app-functions: \"" + digest + "\"}}", "reg.example.com/a/flyerbase-app-functions@" + digest},
	} {
		a := &Apps{Values: appValues(t) + "\n" + tt.values}
		if err := a.load(); err != nil || a.FunctionsImage != tt.want {
			t.Errorf("%s: %q, %v", tt.values, a.FunctionsImage, err)
		}
	}
	a := &Apps{Values: appValues(t) + "\nimages: {digests: {flyerbase-app-functions: main}}"}
	if err := a.load(); err == nil {
		t.Error("a tag is taken for a digest")
	}
	a = &Apps{Values: appValues(t), FunctionsImage: "kit"}
	if err := a.load(); err != nil || a.FunctionsImage != "kit" {
		t.Error(a.FunctionsImage, err)
	}
}

// What keeps an app's code in its place, whatever the app says.
func TestAppFunctionsRender(t *testing.T) {
	a := &Apps{Values: appValues(t), FunctionsImage: "kit@sha256:1", FunctionRuntime: "gvisor"}
	if err := a.load(); err != nil {
		t.Fatal(err)
	}
	env := environment("shop", "dev")
	env.Spec.App = appSpec()
	env.Status = v1alpha1.EnvironmentStatus{Namespace: "fb-shop-dev", NATSReplicas: 1, PostgresSecret: "flyerbase-postgres"}
	env.Spec.App.Functions = packed(t, "index.js", "")
	objects, err := a.render(env)
	if err != nil {
		t.Fatal(err)
	}
	var d appsv1.Deployment
	found := 0
	for _, o := range objects {
		if o.GetName() != appFunctions {
			continue
		}
		found++
		if o.GetKind() == "Deployment" {
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &d); err != nil {
				t.Fatal(err)
			}
		}
	}
	if found != 3 || len(d.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("%d objects, %+v", found, d)
	}
	pod, c := d.Spec.Template.Spec, d.Spec.Template.Spec.Containers[0]
	if pod.RuntimeClassName == nil || *pod.RuntimeClassName != "gvisor" || *pod.AutomountServiceAccountToken || !*pod.SecurityContext.RunAsNonRoot ||
		!*c.SecurityContext.ReadOnlyRootFilesystem || *c.SecurityContext.AllowPrivilegeEscalation || c.Image != "kit@sha256:1" {
		t.Errorf("the pod: %+v", pod)
	}
	if d.Spec.Template.Annotations["kubernetes.io/egress-bandwidth"] == "" {
		t.Error("no cap on what it sends")
	}
	for _, r := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
		if q := c.Resources.Limits[r]; q.IsZero() {
			t.Errorf("no limit for %s", r)
		}
	}
	vars := map[string]string{}
	for _, e := range c.Env {
		vars[e.Name] = e.Value
	}
	if vars["FLYERBASE_ISSUER"] != "https://shop--dev.apps.example.com/auth" || vars["FLYERBASE_AUDIENCE"] != "fb-shop-dev" {
		t.Errorf("env: %v", vars)
	}
	for _, v := range pod.Volumes {
		if v.Secret != nil || v.HostPath != nil || v.Projected != nil {
			t.Errorf("volume %+v", v)
		}
		if v.EmptyDir != nil && (v.EmptyDir.Medium != corev1.StorageMediumMemory || v.EmptyDir.SizeLimit == nil) {
			t.Errorf("volume %+v can fill the node's disk", v)
		}
	}

	// No policy but its own selects the pod for what goes out.
	for name, p := range networkPolicies(DefaultNetwork()) {
		sel, err := metav1.LabelSelectorAsSelector(&p.PodSelector)
		if err != nil {
			t.Fatal(err)
		}
		if sel.Matches(labels.Set(d.Spec.Template.Labels)) != (name == appFunctionsPolicy || name == "flyerbase-environment") {
			t.Errorf("policy %s", name)
		}
	}
	p := networkPolicies(DefaultNetwork())[appFunctionsPolicy]
	if p.PolicyTypes[0] != networkingv1.PolicyTypeEgress || len(p.Egress) != 3 {
		t.Fatalf("%+v", p)
	}
	names := false
	for _, e := range p.Egress {
		if len(e.To) == 0 || len(e.Ports) == 0 {
			t.Errorf("a rule without an end: %+v", e)
		}
		for _, to := range e.To {
			if to.NamespaceSelector != nil {
				if to.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != metav1.NamespaceSystem || to.PodSelector == nil || e.Ports[0].Port.IntValue() != 53 || e.Ports[1].Port.IntValue() != 53 || len(e.Ports) != 2 {
					t.Errorf("it reaches another namespace: %+v", to)
				}
				names = true
			}
			if to.IPBlock != nil && to.IPBlock.CIDR == "0.0.0.0/0" && len(to.IPBlock.Except) == 0 {
				t.Error("it reaches the cluster's addresses")
			}
		}
	}
	// Where a policy's addresses are never those of pods, as in Cilium.
	if !names {
		t.Error("it can't reach a name server that is a pod")
	}
}

func TestAppFunctions(t *testing.T) {
	ctx := context.Background()
	d := &Databases{Admin: testenv.Postgres(t)}
	c, _ := setup(t, d)
	name := "p" + strings.ToLower(rand.Text())[:12]
	t.Cleanup(func() { _ = d.drop(context.Background(), "fb-"+name+"-prod") })
	create(t, c, project(name))
	env := environment(name, "prod")
	env.Spec.App = appSpec()
	env.Spec.App.Functions = packed(t, "../index.js", "")
	create(t, c, env)
	installed := func(reason string) {
		t.Helper()
		eventually(t, "Installed to be "+reason, func() bool {
			var e v1alpha1.Environment
			if err := c.Get(ctx, client.ObjectKeyFromObject(env), &e); err != nil {
				t.Fatal(err)
			}
			cond := meta.FindStatusCondition(e.Status.Conditions, v1alpha1.ConditionInstalled)
			return cond != nil && cond.Reason == reason && cond.ObservedGeneration == e.Generation
		})
	}
	installed("InvalidFunctions")
	change := func(f func(a *v1alpha1.EnvironmentApp)) error {
		return update(c, env, func(e *v1alpha1.Environment) { f(e.Spec.App) })
	}
	if err := change(func(a *v1alpha1.EnvironmentApp) { a.Functions = packed(t, "index.js", "one") }); err != nil {
		t.Fatal(err)
	}
	installed("Installed")
	key := client.ObjectKey{Namespace: "fb-" + env.Name, Name: appFunctions}
	get := func() (out appsv1.Deployment) {
		t.Helper()
		if err := c.Get(ctx, key, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := get()
	var cm corev1.ConfigMap
	if err := c.Get(ctx, key, &cm); err != nil || !bytes.Equal(cm.BinaryData[filesKey], packed(t, "index.js", "one").Files) {
		t.Errorf("the files: %v, %v", cm.BinaryData, err)
	}

	// A secret that changed starts them again, and a new version doesn't take that back.
	if err := restartFunctions(ctx, c, key.Namespace); err != nil {
		t.Fatal(err)
	}
	at := get().Spec.Template.Annotations[functions.SecretsAnnotation]
	if err := change(func(a *v1alpha1.EnvironmentApp) { a.Functions = packed(t, "index.js", "two") }); err != nil {
		t.Fatal(err)
	}
	installed("Installed")
	second := get()
	if a, b := first.Spec.Template.Annotations["flyerbase.dev/files"], second.Spec.Template.Annotations["flyerbase.dev/files"]; a == b {
		t.Error("new code starts nothing")
	}
	if got := second.Spec.Template.Annotations[functions.SecretsAnnotation]; got != at || at == "" {
		t.Errorf("restarted at %q, then %q", at, got)
	}

	for what, bad := range map[string]*v1alpha1.EnvironmentFunctions{
		"no code":       {},
		"too much code": {Files: make([]byte, 600_000)},
	} {
		if err := change(func(a *v1alpha1.EnvironmentApp) { a.Functions = bad }); err == nil {
			t.Errorf("%s: taken", what)
		}
	}
	if err := change(func(a *v1alpha1.EnvironmentApp) { a.Functions = nil }); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the functions to go", func() bool { return apierrors.IsNotFound(c.Get(ctx, key, &appsv1.Deployment{})) })
	if err := restartFunctions(ctx, c, key.Namespace); err != nil {
		t.Errorf("an app without functions: %v", err)
	}
}

// Without an image or without the policy they don't run.
func TestAppFunctionsRefused(t *testing.T) {
	c, _ := setup(t, nil)
	env := environment("shop", "prod")
	env.Spec.App = appSpec()
	env.Spec.App.Functions = packed(t, "index.js", "")
	env.Status.Namespace = "fb-no-policy"
	if err := (&Apps{Client: c}).checkFunctions(context.Background(), env); err == nil || !strings.Contains(err.Error(), "runs no functions") {
		t.Error(err)
	}
	if err := (&Apps{Client: c, FunctionsImage: "i"}).checkFunctions(context.Background(), env); !apierrors.IsNotFound(err) {
		t.Errorf("without a policy: %v", err)
	}
}
