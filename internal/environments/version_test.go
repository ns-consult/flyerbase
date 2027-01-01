package environments

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestVersion puts versions of an app on a beta beside it, and then online.
func TestVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d := &Databases{Admin: testenv.Postgres(t)}
	c, url := setup(t, d)
	name := "v" + strings.ToLower(rand.Text())[:12]
	t.Cleanup(func() {
		_ = d.drop(context.Background(), "fb-"+name+"-prod")
		_ = d.drop(context.Background(), "fb-"+name+"-beta")
	})
	create(t, c, project(name))
	env := environment(name, "prod")
	env.Spec.App = appSpec()
	env.Spec.App.Indexes = `{"indexes": []}`
	create(t, c, env)
	m := &Mover{Client: c, NATSURL: url, Say: t.Logf}
	if err := m.until(ctx, env, v1alpha1.ConditionInstalled); err != nil {
		t.Fatal(err)
	}
	for range 2 { // it may be there already
		if err := m.Beside(ctx, name, "beta", "prod"); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Console(ctx, name+"-beta"); err != nil {
		t.Fatal(err)
	}
	if has, err := m.Published(ctx, name, "beta"); err != nil || has {
		t.Fatalf("a new beta has a page: %v, %v", has, err)
	}
	by := event.Origin{Source: "test", AuthType: event.AuthUser, AuthID: "ann"}
	none := func(string) bool { return false }
	if err := m.Publish(ctx, name, "beta", "prod", map[string][]byte{"index.html": []byte("new")}, none, by); !errors.Is(err, hosting.ErrNotFound) {
		t.Fatalf("like an app without a page: %v, want ErrNotFound", err)
	}

	// What its host added to the page stays, and the repository's old files go.
	prod, done, err := m.site(ctx, name, "prod")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	page := func(e hosting.Env) map[string]string {
		t.Helper()
		now, err := e.Current(ctx, Site, hosting.Live)
		if err != nil {
			t.Fatal(err)
		}
		man, err := e.Manifest(ctx, Site, now.Release)
		if err != nil {
			t.Fatal(err)
		}
		config, _ := json.Marshal(man.Config)
		out := map[string]string{"config": string(config)}
		for at, f := range man.Files {
			b, err := e.Blobs.Get(ctx, e.BlobKey(Site, f.Hash))
			if err != nil {
				t.Fatal(err)
			}
			out[at] = string(b)
		}
		return out
	}
	first := &hosting.Manifest{Files: map[string]hosting.File{}, Config: &hosting.Config{TrailingSlash: new(true)}}
	local, err := lay(t.TempDir(), first, map[string][]byte{"index.html": []byte("old"), "old.js": []byte("o"), "sdk/index.js": []byte("sdk")})
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := prod.Upload(ctx, Site, first, local)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prod.Release(ctx, Site, hosting.Live, id, by); err != nil {
		t.Fatal(err)
	}
	sdk := func(n string) bool { return strings.HasPrefix(n, "sdk/") }
	if err := m.Publish(ctx, name, "beta", "prod", map[string][]byte{"index.html": []byte("new"), "js/a.js": []byte("a")}, sdk, by); err != nil {
		t.Fatal(err)
	}
	beta, doneBeta, err := m.site(ctx, name, "beta")
	if err != nil {
		t.Fatal(err)
	}
	defer doneBeta()
	got := page(beta)
	if len(got) != 4 || got["/index.html"] != "new" || got["/js/a.js"] != "a" || got["/sdk/index.js"] != "sdk" || !strings.Contains(got["config"], "trailingSlash") {
		t.Errorf("beta has %q", got)
	}
	if got := page(prod); got["/index.html"] != "old" || got["/old.js"] != "o" {
		t.Errorf("the app has %q, and only beta was to change", got)
	}

	// Rules that can't be are refused, and the ones before count again with the next.
	bad := *appSpec()
	bad.Rules = map[string]string{"app.cedar": "permit (", "schema.cedarschema": bad.Rules["schema.cedarschema"]}
	var no Refused
	if err := m.Run(ctx, name+"-beta", bad); !errors.As(err, &no) {
		t.Errorf("rules with a mistake: %v, want Refused", err)
	}
	good := *appSpec()
	if err := m.Run(ctx, name+"-beta", good); err != nil {
		t.Error(err)
	}
}
