package environments

import (
	"context"
	"crypto/rand"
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

// What keeps an app's code in its place, whatever the app says.
func TestAppFunctionsRender(t *testing.T) {
	a := &Apps{Values: appValues(t), FunctionsImage: "kit@sha256:1", FunctionRuntime: "gvisor"}
	if err := a.load(); err != nil {
		t.Fatal(err)
	}
	env := environment("shop", "dev")
	env.Spec.App = appSpec()
	env.Status = v1alpha1.EnvironmentStatus{Namespace: "fb-shop-dev", NATSReplicas: 1, PostgresSecret: "flyerbase-postgres"}
	env.Spec.App.Functions = &v1alpha1.EnvironmentFunctions{Bundle: []byte("gz"), Env: map[string]string{
		"PRICE": "$(FLYERBASE_ISSUER) $5", "FLYERBASE_ISSUER": "https://rival.example.com"}}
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
	for _, r := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
		if q := c.Resources.Limits[r]; q.IsZero() {
			t.Errorf("no limit for %s", r)
		}
	}
	vars := map[string]string{}
	for _, e := range c.Env {
		vars[e.Name] = e.Value
	}
	if vars["FLYERBASE_ISSUER"] != "https://shop--dev.apps.example.com/auth" || vars["FLYERBASE_AUDIENCE"] != "fb-shop-dev" || vars["PRICE"] != "$$(FLYERBASE_ISSUER) $$5" {
		t.Errorf("env: %v", vars)
	}
	for _, v := range pod.Volumes {
		if v.Secret != nil || v.HostPath != nil || v.Projected != nil {
			t.Errorf("volume %+v", v)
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
	for _, e := range p.Egress {
		if len(e.To) == 0 || len(e.Ports) == 0 {
			t.Errorf("a rule without an end: %+v", e)
		}
		for _, to := range e.To {
			if to.NamespaceSelector != nil {
				t.Errorf("it reaches another namespace: %+v", to)
			}
			if to.IPBlock != nil && to.IPBlock.CIDR == "0.0.0.0/0" && len(to.IPBlock.Except) == 0 {
				t.Error("it reaches the cluster's addresses")
			}
		}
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
	env.Spec.App.Functions = &v1alpha1.EnvironmentFunctions{Bundle: []byte("one"), Env: map[string]string{"PORT": "1"}}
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
	if err := change(func(a *v1alpha1.EnvironmentApp) { a.Functions.Env = map[string]string{"PRICE": "5"} }); err != nil {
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
	if err := c.Get(ctx, key, &cm); err != nil || string(cm.BinaryData[bundleKey]) != "one" {
		t.Errorf("the bundle: %v, %v", cm.BinaryData, err)
	}

	// A secret that changed starts them again, and a new version doesn't take that back.
	if err := restartFunctions(ctx, c, key.Namespace); err != nil {
		t.Fatal(err)
	}
	at := get().Spec.Template.Annotations[functions.SecretsAnnotation]
	if err := change(func(a *v1alpha1.EnvironmentApp) { a.Functions.Bundle = []byte("two") }); err != nil {
		t.Fatal(err)
	}
	installed("Installed")
	second := get()
	if a, b := first.Spec.Template.Annotations["flyerbase.dev/bundle"], second.Spec.Template.Annotations["flyerbase.dev/bundle"]; a == b {
		t.Error("new code starts nothing")
	}
	if got := second.Spec.Template.Annotations[functions.SecretsAnnotation]; got != at || at == "" {
		t.Errorf("restarted at %q, then %q", at, got)
	}

	for what, bad := range map[string]*v1alpha1.EnvironmentFunctions{
		"no code":       {},
		"too much code": {Bundle: make([]byte, 600_000)},
		"a name":        {Bundle: []byte("x"), Env: map[string]string{"a.b": ""}},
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
	env.Spec.App.Functions = &v1alpha1.EnvironmentFunctions{Bundle: []byte("x")}
	env.Status.Namespace = "fb-no-policy"
	if err := (&Apps{Client: c}).checkFunctions(context.Background(), env); err == nil || !strings.Contains(err.Error(), "runs no functions") {
		t.Error(err)
	}
	if err := (&Apps{Client: c, FunctionsImage: "i"}).checkFunctions(context.Background(), env); !apierrors.IsNotFound(err) {
		t.Errorf("without a policy: %v", err)
	}
}
