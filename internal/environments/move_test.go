package environments

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/fnsecrets"
	"github.com/ns-consult/flyerbase/internal/statebackup"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// An app leaves through the controller's address, and runs again from the file.
func TestMove(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d := &Databases{Admin: testenv.Postgres(t)}
	c, url := setup(t, d)
	name := "p" + strings.ToLower(rand.Text())[:12]
	t.Cleanup(func() { _ = d.drop(context.Background(), "fb-"+name+"-prod") })
	p := project(name)
	p.Spec.DisplayName = "The shop"
	create(t, c, p)
	env := environment(name, "prod")
	env.Spec.App = appSpec()
	env.Spec.App.Indexes = `{"indexes": []}`
	env.Spec.App.Functions = &v1alpha1.EnvironmentFunctions{Bundle: []byte("gz"), Env: map[string]string{"PRICE": "5"}}
	create(t, c, env)
	m := &Mover{Client: c, NATSURL: url, Say: t.Logf}
	if err := m.until(ctx, env, v1alpha1.ConditionInstalled); err != nil {
		t.Fatal(err)
	}
	ns, stream, subject := "fb-"+env.Name, "FB_"+strings.ToUpper(name)+"_PROD_AUTH", "fb."+name+".prod.auth.user.ann"
	js, done, err := m.connect(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: stream, Subjects: []string{"fb." + name + ".prod.auth.>"}, MaxBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(ctx, subject, []byte("Ann")); err != nil {
		t.Fatal(err)
	}
	key := func(c client.Client) string {
		var s corev1.Secret
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: SigningKeySecret}, &s); err != nil {
			t.Fatal(err)
		}
		return string(s.Data["key.pem"])
	}
	oldKey := key(c)
	store := fnsecrets.Store{Client: c, Namespace: ns, Codebase: AppCodebase}
	if _, err := store.Set(ctx, "STRIPE", []byte("sk_live_hunter2")); err != nil {
		t.Fatal(err)
	}

	// Who may export, and who may not.
	create(t, c, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "export"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{"flyerbase.dev"}, Resources: []string{"environments/export"}, Verbs: []string{"get"}}}})
	create(t, c, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "read"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{"flyerbase.dev"}, Resources: []string{"environments"}, Verbs: []string{"*"}}}})
	token := func(sa, role, audience string) string {
		t.Helper()
		a := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "nats", Name: sa}}
		create(t, c, a)
		create(t, c, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: sa}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "nats", Name: sa}}})
		r := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{Audiences: []string{audience}}}
		if err := c.SubResource("token").Create(ctx, a, r); err != nil {
			t.Fatal(err)
		}
		return r.Status.Token
	}
	srv := httptest.NewServer((&Exporter{Mover: *m}).handler())
	defer srv.Close()
	get := func(env, token string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/environments/"+env+"/export", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, b
	}
	good := token("mover", "export", ExportAudience)
	for who, tok := range map[string]string{"nobody": "", "a made-up token": "x.y.z", "one who may only write environments": token("reader", "read", ExportAudience),
		"a token for another service": token("elsewhere", "export", "other")} {
		if code, _ := get(env.Name, tok); code != http.StatusForbidden {
			t.Errorf("%s gets %d, want 403", who, code)
		}
	}
	if code, _ := get("none", good); code != http.StatusNotFound {
		t.Errorf("no such environment: %d, want 404", code)
	}
	code, file := get(env.Name, good)
	if code != http.StatusOK {
		t.Fatalf("export: %d %s", code, file)
	}
	f, err := statebackup.OpenFile(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(f.App); !slices.Equal(f.App.Secrets, []string{"STRIPE"}) || bytes.Contains(file, []byte("hunter2")) || bytes.Contains(raw, []byte("hunter2")) {
		t.Errorf("secrets in the file: %v", f.App.Secrets)
	}
	if _, err := m.Import(ctx, f); err == nil || !strings.Contains(err.Error(), "runs here already") {
		t.Errorf("import over a running app: %v", err)
	}

	// Another cluster, with an API server and a NATS server of its own.
	there, url := setup(t, d)
	to := &Mover{Client: there, NATSURL: url, Say: t.Logf}
	moved, err := to.Import(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	if got := key(there); got != oldKey {
		t.Error("the app signs with another key, so nobody's sign-in counts there")
	}
	if moved.Spec.App.Rules["r.cedar"] != appPolicy || moved.Spec.App.Types["items"] != "Item" || moved.Spec.App.Indexes == "" ||
		moved.Spec.App.Functions == nil || string(moved.Spec.App.Functions.Bundle) != "gz" || moved.Spec.App.Functions.Env["PRICE"] != "5" {
		t.Errorf("the app is %+v", moved.Spec.App)
	}
	var theirs v1alpha1.Project
	if err := there.Get(ctx, client.ObjectKey{Name: name}, &theirs); err != nil || theirs.Spec.DisplayName != "The shop" {
		t.Errorf("the project is %+v, %v", theirs.Spec, err)
	}
	js2, done2, err := to.connect(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}
	defer done2()
	s, err := js2.Stream(ctx, stream)
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := s.GetLastMsgForSubject(ctx, subject); err != nil || string(msg.Data) != "Ann" {
		t.Errorf("the account is %v, %v", msg, err)
	}
}
