package environments

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/fnsecrets"
	"github.com/ns-consult/flyerbase/internal/functions"
)

func TestAppSecrets(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set")
	}
	ctx := t.Context()
	env := &envtest.Environment{ErrorIfCRDPathMissing: true,
		CRDDirectoryPaths: []string{filepath.Join("..", "..", "deploy", "environments", "crds"), filepath.Join("..", "..", "deploy", "crds")}}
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
	var logged bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	app := func(name string, a *v1alpha1.EnvironmentApp) {
		t.Helper()
		create(t, c, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fb-" + name + "-prod"}})
		e := &v1alpha1.Environment{ObjectMeta: metav1.ObjectMeta{Name: name + "-prod"}, Spec: v1alpha1.EnvironmentSpec{Project: name, Environment: "prod", App: a}}
		create(t, c, e)
		e.Status.Namespace = "fb-" + name + "-prod"
		if err := c.Status().Update(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	rules := &v1alpha1.EnvironmentApp{Rules: map[string]string{"a.cedar": "permit (principal, action, resource);"}}
	app("shop", rules)
	app("blog", rules)
	app("own", nil)
	create(t, c, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-shop-prod", Name: "pay"}, Spec: v1alpha1.FunctionSpec{Image: "i", Env: []corev1.EnvVar{{Name: "STRIPE",
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "app-secrets"}, Key: "STRIPE"}}}}}})

	token := func(sa, audience string, verbs ...string) string {
		t.Helper()
		create(t, c, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: sa}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"flyerbase.dev"}, Resources: []string{"environments/secrets"}, Verbs: verbs}}})
		a := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: sa}}
		create(t, c, a)
		create(t, c, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: sa}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: sa},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "default", Name: sa}}})
		r := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{Audiences: []string{audience}}}
		if err := c.SubResource("token").Create(ctx, a, r); err != nil {
			t.Fatal(err)
		}
		return r.Status.Token
	}
	srv := httptest.NewServer((&Exporter{Mover: Mover{Client: c}, Kube: kubernetes.NewForConfigOrDie(cfg)}).handler())
	defer srv.Close()
	const value = "sk_live_hunter2"
	do := func(tok, method, path, body string, want int) string {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+"/v1/environments/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Errorf("%s %s: %d %s, want %d", method, path, res.StatusCode, b, want)
		}
		if strings.Contains(string(b), "hunter2") {
			t.Errorf("%s %s answers with the value: %s", method, path, b)
		}
		return string(b)
	}
	good, reader := token("dashboard", ExportAudience, "get", "update", "delete"), token("reader", ExportAudience, "get")
	for _, tok := range []string{"", "x.y.z", reader, token("elsewhere", "other", "get", "update", "delete")} {
		do(tok, "PUT", "shop-prod/secrets/STRIPE", value, 403)
		do(tok, "DELETE", "shop-prod/secrets/STRIPE", "", 403)
		if tok != reader {
			do(tok, "GET", "shop-prod/secrets", "", 403)
		}
	}
	do(good, "GET", "shop-prod/export", "", 403) // another right

	do(good, "PUT", "shop-prod/secrets/STRIPE", value, 204)
	if got := do(reader, "GET", "shop-prod/secrets", "", 200); !strings.Contains(got, `"name":"STRIPE"`) {
		t.Error(got)
	}
	if got := do(good, "GET", "blog-prod/secrets", "", 200); got != `{"secrets":[]}`+"\n" {
		t.Errorf("another app's: %s", got)
	}
	var s corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "fb-shop-prod", Name: "app-secrets"}, &s); err != nil || string(s.Data["STRIPE"]) != value {
		t.Fatalf("%v, %v", s.Data, err)
	}
	var fn v1alpha1.Function
	if err := c.Get(ctx, client.ObjectKey{Namespace: "fb-shop-prod", Name: "pay"}, &fn); err != nil || fn.Annotations[functions.SecretsAnnotation] == "" {
		t.Errorf("pay goes on without it: %v, %v", fn.Annotations, err)
	}

	// The right to secrets is none to the logs. envtest runs no pods, so there are none.
	do(good, "GET", "shop-prod/logs", "", 403)
	create(t, c, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "logs"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"flyerbase.dev"}, Resources: []string{"environments/logs"}, Verbs: []string{"get"}}}})
	create(t, c, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "logs"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "logs"},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "default", Name: "reader"}}})
	if got := do(reader, "GET", "shop-prod/logs", "", 200); got != `{"deployed":false,"running":false,"functions":null,"notes":[],"lines":[]}`+"\n" {
		t.Error(got)
	}
	do(reader, "GET", "none/logs", "", 404)
	do(reader, "GET", "own-prod/logs", "", 409)

	// Whoever has the cluster's own rights needs no such address.
	app("cafe", rules)
	m := &Mover{Client: c}
	if err := m.SetSecret(ctx, "cafe-prod", "MAIL", []byte(value)); err != nil {
		t.Error(err)
	}
	if got, err := m.Secrets(ctx, "cafe-prod"); err != nil || len(got) != 1 || got[0].Name != "MAIL" || got[0].Set == "" {
		t.Errorf("%v, %v", got, err)
	}
	if err := m.DeleteSecret(ctx, "cafe-prod", "MAIL"); err != nil {
		t.Error(err)
	}
	var refused Refused
	for name, v := range map[string]string{"PORT": "x", "a.b": "x", "EMPTY": "", "LARGE": strings.Repeat("x", appSecrets.Value+1)} {
		if err := m.SetSecret(ctx, "cafe-prod", name, []byte(v)); !errors.As(err, &refused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got, err := m.Secrets(ctx, "cafe-prod"); err != nil || len(got) != 0 {
		t.Errorf("%v, %v", got, err)
	}

	do(good, "PUT", "none/secrets/A", "x", 404)
	do(good, "PUT", "own-prod/secrets/A", "x", 409)
	do(good, "PUT", "shop-prod/secrets/PORT", "hunter2", 400)
	do(good, "PUT", "shop-prod/secrets/a.b", "hunter2", 400)
	do(good, "PUT", "shop-prod/secrets/A", "", 400)
	big := strings.Repeat("x", appSecrets.Value)
	do(good, "PUT", "shop-prod/secrets/A", big+"x", 413)
	for _, name := range []string{"B1", "B2", "B3", "B4", "B5", "B6", "B7"} {
		do(good, "PUT", "shop-prod/secrets/"+name, big, 204)
	}
	do(good, "PUT", "shop-prod/secrets/B8", big, 413) // all together
	do(good, "DELETE", "shop-prod/secrets/STRIPE", "", 204)
	if got := do(good, "GET", "shop-prod/secrets", "", 200); strings.Contains(got, "STRIPE") || !strings.Contains(got, "B7") {
		t.Error(got)
	}
	// Somebody else's Secret under the name is a failure of ours, without details.
	create(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "fb-blog-prod", Name: fnsecrets.SecretOf(AppCodebase), Labels: map[string]string{"app.kubernetes.io/managed-by": "Helm"}}})
	do(good, "PUT", "blog-prod/secrets/A", value, 500)
	if strings.Contains(logged.String(), "hunter2") || !strings.Contains(logged.String(), "STRIPE") {
		t.Errorf("logged: %s", logged.String())
	}
}
