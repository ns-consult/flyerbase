package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/fnsecrets"
	"github.com/ns-consult/flyerbase/internal/functions"
)

func fromSecret(name, secret string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: name}}}
}

func TestFunctionsSecrets(t *testing.T) {
	ctx := context.Background()
	c := newEnvironment(t).client
	const ns = "fb-shop-dev"
	for name, env := range map[string][]corev1.EnvVar{
		"pay":   {fromSecret("STRIPE", "shop-secrets"), fromSecret("LATER", "shop-secrets")},
		"other": {fromSecret("STRIPE", "blog-secrets")},
		"plain": {{Name: "STRIPE", Value: "x"}},
	} {
		if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: v1alpha1.FunctionSpec{Image: "i", Env: env}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Create(ctx, &v1alpha1.BatchJob{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "report"}, Spec: v1alpha1.BatchJobSpec{Env: []corev1.EnvVar{fromSecret("MAIL", "shop-secrets")}}}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	do := func(in string, f func(*secretsCmd) error) (string, error) {
		t.Helper()
		now = now.Add(time.Minute)
		var out strings.Builder
		s := &secretsCmd{Store: &fnsecrets.Store{Client: c, Namespace: ns, Codebase: "shop", Now: func() time.Time { return now }}, in: strings.NewReader(in), out: &out, err: &out}
		err := f(s)
		if err != nil {
			out.WriteString(err.Error())
		}
		return out.String(), err
	}
	set := func(name, value, file, format string) (string, error) {
		t.Helper()
		return do(value, func(s *secretsCmd) error { return s.set(ctx, name, file, format) })
	}
	secret := func() *corev1.Secret {
		t.Helper()
		var s corev1.Secret
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "shop-secrets"}, &s); err != nil {
			t.Fatal(err)
		}
		return &s
	}
	startedFor := func(name string) string {
		t.Helper()
		var fn v1alpha1.Function
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &fn); err != nil {
			t.Fatal(err)
		}
		return fn.Annotations[functions.SecretsAnnotation]
	}
	has := func(got string, err error, ok bool, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if (err == nil) != ok || !strings.Contains(got, p) {
				t.Fatalf("got %v and %q, want %q", err, got, p)
			}
		}
	}

	for name, why := range map[string]string{"my-key": "can't be the name", "1A": "can't be", "FLYERBASE_ENV": "platform", "PORT": "platform"} {
		got, err := set(name, "v", "", "")
		has(got, err, false, why)
	}
	got, err := set("STRIPE", "\n", "", "")
	has(got, err, false, "empty")
	got, err = set("STRIPE", "{", "", "json")
	has(got, err, false, "isn't JSON")

	got, err = set("STRIPE", "one\n", "", "")
	has(got, err, true, "STRIPE: saved in shop-secrets of fb-shop-dev", "starting again with it: pay\n")
	if strings.Contains(got, "one") {
		t.Fatalf("it prints the value: %q", got)
	}
	first := startedFor("pay")
	if string(secret().Data["STRIPE"]) != "one" || first == "" || startedFor("other") != "" || startedFor("plain") != "" {
		t.Fatalf("%q, %q, %q, %q", secret().Data, first, startedFor("other"), startedFor("plain"))
	}
	got, err = set("STRIPE", "one", "", "")
	has(got, err, true, "has this value already")
	if startedFor("pay") != first || strings.Contains(got, "starting") {
		t.Fatalf("the same value starts it again: %q", got)
	}
	// As after a run that was stopped between the two.
	var pay v1alpha1.Function
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "pay"}, &pay); err != nil {
		t.Fatal(err)
	}
	pay.Annotations = nil
	if err := c.Update(ctx, &pay); err != nil {
		t.Fatal(err)
	}
	got, err = set("STRIPE", "one", "", "")
	has(got, err, true, "starting again with it: pay")
	got, err = set("STRIPE", "two\r\n", "", "")
	has(got, err, true, "saved", "starting again with it: pay")
	if string(secret().Data["STRIPE"]) != "two" || startedFor("pay") <= first {
		t.Fatalf("%q, %q", secret().Data, startedFor("pay"))
	}

	file := filepath.Join(t.TempDir(), "account.json")
	if err := os.WriteFile(file, []byte("{\"a\": 1,}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = set("UNUSED", "", file, "")
	has(got, err, false, "isn't JSON")
	if err := os.WriteFile(file, []byte("{\"a\":\n1}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = set("UNUSED", "", file, "")
	has(got, err, true, "no function uses it yet", "secretKeyRef: {name: shop-secrets, key: UNUSED}")
	got, err = set("MAIL", "m", "", "")
	has(got, err, true, "MAIL: saved")

	access := func(name string) (string, error) {
		return do("", func(s *secretsCmd) error { return s.access(ctx, name) })
	}
	if got, err = access("UNUSED"); err != nil || got != "{\"a\":\n1}" {
		t.Fatalf("%q, %v", got, err)
	}
	got, err = access("NONE")
	has(got, err, false, "has no NONE")

	got, err = do("", func(s *secretsCmd) error { return s.get(ctx, "") })
	has(got, err, true, "LATER   MISSING ", "MAIL    2027-01-01T10:", "job report\n", "pay\n", "nothing\n")
	if strings.Contains(got, "two") {
		t.Fatalf("it prints a value: %q", got)
	}
	got, err = do("", func(s *secretsCmd) error { return s.get(ctx, "MAIL") })
	if has(got, err, true, "MAIL"); strings.Contains(got, "STRIPE") {
		t.Fatal(got)
	}

	prune := func(force bool) (string, error) {
		return do("", func(s *secretsCmd) error { s.force = force; return s.prune(ctx) })
	}
	got, err = prune(false)
	has(got, err, false, "uses UNUSED.", "-force")
	got, err = prune(true)
	has(got, err, true, "UNUSED: deleted\n")
	got, err = prune(true)
	has(got, err, true, "nothing to delete")
	destroy := func(name string, force bool) (string, error) {
		return do("", func(s *secretsCmd) error { s.force = force; return s.destroy(ctx, name) })
	}
	got, err = destroy("STRIPE", false)
	has(got, err, false, "used by pay", "-force")
	got, err = destroy("STRIPE", true)
	has(got, err, true, "STRIPE: deleted")
	if s := secret(); len(s.Data) != 1 || string(s.Data["MAIL"]) != "m" || strings.Contains(s.Annotations[fnsecrets.ChangedAnnotation], "STRIPE") {
		t.Fatalf("%v, %v", s.Data, s.Annotations)
	}

	// Somebody else keeps this one.
	kept := secret()
	kept.OwnerReferences = []metav1.OwnerReference{{APIVersion: "external-secrets.io/v1", Kind: "ExternalSecret", Name: "shop", UID: "1"}}
	if err := c.Update(ctx, kept); err != nil {
		t.Fatal(err)
	}
	got, err = set("STRIPE", "x", "", "")
	has(got, err, false, "ExternalSecret shop owns the Secret")
}

func TestDeployGivesFunctionsTheirEnvironment(t *testing.T) {
	e := newEnvironment(t)
	dir := t.TempDir()
	write(t, "functions: {codebase: shop, files: [fn.yaml], env: .env}\n", dir, "flyerbase.yaml")
	write(t, `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata: {name: pay}
spec:
  image: example.com/shop:1
  env:
    - {name: OWN, value: mine}
    - {name: STRIPE, valueFrom: {secretKeyRef: {name: shop-secrets, key: STRIPE}}}
  trigger: {document: {path: "orders/{id}"}}
`, dir, "fn.yaml")
	if _, r, err := e.run(t, dir); err == nil || !strings.Contains(r.Parts[0].Message, ".env") {
		t.Fatalf("without the files: %v, %+v", err, r.Parts[0])
	}
	write(t, "PLACE=Austin\nOWN=theirs\nBOTH=a\n", dir, ".env")
	write(t, "BOTH=dev\n", dir, ".env.dev")
	write(t, "BOTH=prod\n", dir, ".env.prod")
	_, r, err := e.run(t, dir)
	if err == nil || !strings.Contains(r.Parts[0].Message, "functions secrets set STRIPE -namespace fb-shop-dev -codebase shop") || e.writes.Load() != 0 {
		t.Fatalf("without the secret: %v, %+v, %d writes", err, r.Parts[0], e.writes.Load())
	}
	// Who may deploy need not be allowed to read secrets.
	all := e.deploy.client
	e.deploy.client = interceptor.NewClient(all.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
		if _, ok := o.(*corev1.Secret); ok {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, key.Name, nil)
		}
		return c.Get(ctx, key, o, opts...)
	}})
	e.deploy.dryRun = true
	if _, _, err := e.run(t, dir); err != nil {
		t.Fatal(err)
	}
	e.deploy.client, e.deploy.dryRun = all, false
	if err := all.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-shop-dev", Name: "shop-secrets"}, Data: map[string][]byte{"STRIPE": []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	if _, r, err := e.run(t, dir); err != nil || !r.Live {
		t.Fatal(err)
	}
	var fn v1alpha1.Function
	if err := all.Get(t.Context(), client.ObjectKey{Namespace: "fb-shop-dev", Name: "pay"}, &fn); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range fn.Spec.Env {
		got[v.Name] += v.Value
	}
	if len(fn.Spec.Env) != 4 || got["OWN"] != "mine" || got["PLACE"] != "Austin" || got["BOTH"] != "dev" {
		t.Fatalf("%+v", fn.Spec.Env)
	}
	write(t, "PORT=1\n", dir, ".env")
	if _, r, err := e.run(t, dir); err == nil || !strings.Contains(r.Parts[0].Message, "PORT is set by the platform") {
		t.Fatalf("%v, %+v", err, r.Parts[0])
	}
}
