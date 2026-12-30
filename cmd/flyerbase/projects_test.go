package main

import (
	"context"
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

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/environments"
)

// fakeProjects answers as a cluster whose controller gives each new
// Environment this condition at once, and records helm's arguments.
func fakeProjects(t *testing.T, cond metav1.Condition, status ...func(*v1alpha1.EnvironmentStatus)) (*projects, *strings.Builder, *[][]string) {
	t.Helper()
	bin := t.TempDir() // create looks for helm on the PATH
	if err := os.WriteFile(filepath.Join(bin, "helm"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if e, ok := o.(*v1alpha1.Environment); ok {
				e.Status = v1alpha1.EnvironmentStatus{Namespace: "fb-" + e.Name, NATSReplicas: 3, Conditions: []metav1.Condition{cond}}
				for _, f := range status {
					f(&e.Status)
				}
			}
			return c.Create(ctx, o, opts...)
		},
	}).Build()
	var out strings.Builder
	var helm [][]string
	return &projects{client: c, out: &out, timeout: 200 * time.Millisecond, poll: 10 * time.Millisecond,
		helm: func(_ context.Context, args ...string) error {
			for _, f := range []string{"Chart.yaml", "templates/_helpers.tpl", "values-minimal.yaml"} {
				if _, err := os.Stat(filepath.Join(args[3], f)); err != nil {
					t.Errorf("the chart given to helm: %v", err)
				}
			}
			helm = append(helm, args)
			return nil
		}}, &out, &helm
}

var isReady = metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready"}

func TestProjectsCreate(t *testing.T) {
	ctx := context.Background()
	p, _, helm := fakeProjects(t, isReady)
	o := createOptions{project: "shop", env: "dev", install: true, sets: repeated{"project=rival"}}
	if err := p.create(ctx, o); err != nil {
		t.Fatal(err)
	}
	if len(*helm) != 1 {
		t.Fatalf("helm ran %d times", len(*helm))
	}
	args := (*helm)[0]
	for _, want := range []string{"nats.nkeySecret=flyerbase-nats", "nats.replicas=3", "project=shop", "env=dev", "fb-shop-dev", "data.types.notes=Note"} {
		if !slices.Contains(args, want) {
			t.Errorf("helm arguments lack %s: %v", want, args)
		}
	}
	if slices.Index(args, "project=rival") > slices.Index(args, "project=shop") {
		t.Error("-set can change the project")
	}
	var key corev1.Secret
	if err := p.client.Get(ctx, client.ObjectKey{Namespace: "fb-shop-dev", Name: environments.SigningKeySecret}, &key); err != nil {
		t.Fatal(err)
	}
	rules := func() map[string]string {
		var cm corev1.ConfigMap
		if err := p.client.Get(ctx, client.ObjectKey{Namespace: "fb-shop-dev", Name: environments.RulesConfigMap}, &cm); err != nil {
			t.Fatal(err)
		}
		return cm.Data
	}
	if rules()["notes.cedar"] == "" || rules()["schema.cedarschema"] == "" {
		t.Errorf("starter rules = %v", rules())
	}

	// Again, with rules: the rules change, the signing key doesn't, and the
	// minimal profile doesn't overwrite the release's own values.
	if err := p.client.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-shop-dev", Name: "sh.helm.release.v1.shop-dev.v1",
		Labels: map[string]string{"owner": "helm", "name": "shop-dev"}}}); err != nil {
		t.Fatal(err)
	}
	o.rules = t.TempDir()
	if err := p.create(ctx, o); err == nil {
		t.Error("an empty rules directory was accepted")
	}
	if err := os.WriteFile(filepath.Join(o.rules, "mine.cedar"), []byte("permit(principal, action, resource);"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.create(ctx, o); err != nil {
		t.Fatal(err)
	}
	if again := (*helm)[len(*helm)-1]; !slices.Contains(again, "--reset-then-reuse-values") || slices.Contains(again, "--values") {
		t.Errorf("second run: helm %v", again)
	}
	if len(rules()) != 1 || rules()["mine.cedar"] == "" {
		t.Errorf("rules = %v, want mine", rules())
	}
	var again corev1.Secret
	if err := p.client.Get(ctx, client.ObjectKeyFromObject(&key), &again); err != nil || string(again.Data["key.pem"]) != string(key.Data["key.pem"]) {
		t.Errorf("the signing key changed (%v)", err)
	}
	// And without: they stay.
	o.rules = ""
	if err := p.create(ctx, o); err != nil {
		t.Fatal(err)
	}
	if rules()["mine.cedar"] == "" {
		t.Error("the project's rules were replaced by the starter's")
	}

	// a-b/c is not a/b-c.
	if err := p.create(ctx, createOptions{project: "a-b", env: "c"}); err != nil {
		t.Fatal(err)
	}
	if err := p.create(ctx, createOptions{project: "a", env: "b-c"}); err == nil || !strings.Contains(err.Error(), "project a-b") {
		t.Errorf("a/b-c over a-b/c: %v", err)
	}
}

// With one Postgres server for all, the chart uses the environment's database
// there and starts none, whatever the values say.
func TestProjectsCreateSharedPostgres(t *testing.T) {
	p, _, helm := fakeProjects(t, isReady, func(s *v1alpha1.EnvironmentStatus) { s.PostgresSecret, s.PostgresCASecret = "pg", "pg-ca" })
	if err := p.create(context.Background(), createOptions{project: "shop", env: "dev", install: true, sets: repeated{"postgres.create=true"}}); err != nil {
		t.Fatal(err)
	}
	args := (*helm)[0]
	for _, want := range []string{"postgres.create=false", "postgres.existingSecret=pg", "postgres.tls.caSecret=pg-ca"} {
		if slices.Index(args, want) < slices.Index(args, "postgres.create=true") {
			t.Errorf("helm arguments lack %s, or a value overrides it: %v", want, args)
		}
	}
}

func TestProjectsCreateAsleep(t *testing.T) {
	ready := metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue}
	asleep := func(reason string) func(*v1alpha1.EnvironmentStatus) {
		return func(s *v1alpha1.EnvironmentStatus) {
			s.Conditions = append(s.Conditions, metav1.Condition{Type: v1alpha1.ConditionAwake, Status: metav1.ConditionFalse, Reason: reason, Message: "zzz"})
		}
	}
	// An idle one is woken up, so that helm sees its services start.
	p, _, helm := fakeProjects(t, ready, asleep(v1alpha1.ReasonIdle))
	if err := p.create(context.Background(), createOptions{project: "shop", env: "dev", install: true}); err != nil || len(*helm) != 1 {
		t.Fatalf("%v, helm ran %d times", err, len(*helm))
	}
	var env v1alpha1.Environment
	if err := p.client.Get(context.Background(), client.ObjectKey{Name: "shop-dev"}, &env); err != nil {
		t.Fatal(err)
	}
	if at, err := time.Parse(time.RFC3339, env.Annotations[v1alpha1.LastActiveAnnotation]); err != nil || time.Since(at) > time.Minute {
		t.Errorf("last active %v, %v", at, err)
	}
	p, _, helm = fakeProjects(t, ready, asleep(v1alpha1.ReasonPaused))
	if err := p.create(context.Background(), createOptions{project: "shop", env: "dev", install: true}); err == nil || !strings.Contains(err.Error(), "zzz") || len(*helm) != 0 {
		t.Errorf("a paused one: %v, helm ran %d times", err, len(*helm))
	}
}

func TestProjectsCreateNotReady(t *testing.T) {
	p, _, helm := fakeProjects(t, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "NoCapacity", Message: "full"})
	err := p.create(context.Background(), createOptions{project: "shop", env: "dev", install: true})
	if err == nil || !strings.Contains(err.Error(), "NoCapacity: full") {
		t.Errorf("err = %v", err)
	}
	if len(*helm) != 0 {
		t.Error("helm ran before the environment was ready")
	}
}

func TestProjectsDelete(t *testing.T) {
	ctx := context.Background()
	p, out, _ := fakeProjects(t, isReady)
	for _, env := range []string{"dev", "prod"} {
		if err := p.create(ctx, createOptions{project: "shop", env: env}); err != nil {
			t.Fatal(err)
		}
	}
	for _, confirm := range []string{"", "shop"} {
		if err := p.delete(ctx, "shop", "dev", confirm); err == nil || !strings.Contains(err.Error(), "-confirm shop-dev") {
			t.Errorf("deleting shop-dev with -confirm %q: %v", confirm, err)
		}
	}
	if err := p.delete(ctx, "shop", "dev", "shop-dev"); err != nil {
		t.Fatal(err)
	}
	if err := p.delete(ctx, "shop", "", ""); err == nil || !strings.Contains(err.Error(), "shop-prod") || strings.Contains(err.Error(), "shop-dev") {
		t.Errorf("deleting shop should name what is left: %v", err)
	}
	out.Reset()
	if err := p.list(ctx); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "prod") || strings.Contains(got, "dev") {
		t.Errorf("list = %s", got)
	}
}
