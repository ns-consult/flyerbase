package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// deployWorld is an environment behind one address, as its edge shows it, and a
// GitHub that gives jobs their identity tokens.
type deployWorld struct {
	edge, github string
	subject      string // of the job
	exchanged    atomic.Int32
	flags        config.Env
	sites        hosting.Env
}

func newDeployWorld(t *testing.T, life time.Duration) *deployWorld {
	t.Helper()
	w := &deployWorld{subject: "repo:acme/app:environment:production"}
	_, js := testenv.NATS(t)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "gh"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	github := http.NewServeMux()
	ci := httptest.NewServer(github)
	t.Cleanup(ci.Close)
	w.github = ci.URL
	github.HandleFunc("/.well-known/openid-configuration", func(rw http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(rw).Encode(map[string]string{"issuer": ci.URL, "jwks_uri": ci.URL + "/certs"})
	})
	github.HandleFunc("/certs", func(rw http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(rw).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "gh", Algorithm: "RS256", Use: "sig"}}})
	})
	github.HandleFunc("/idtoken", func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer runner-secret" || r.URL.Query().Get("api-version") != "2.0" {
			http.Error(rw, "no", http.StatusUnauthorized)
			return
		}
		now := time.Now()
		tok, _ := jwt.Signed(signer).Claims(jwt.Claims{Issuer: ci.URL, Subject: w.subject, Audience: jwt.Audience{r.URL.Query().Get("audience")},
			IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(5 * time.Minute))}).
			Claims(map[string]any{"repository": "acme/app", "run_id": "77", "actor": "kim"}).Serialize()
		_ = json.NewEncoder(rw).Encode(map[string]any{"count": 1, "value": tok})
	})

	keys, err := auth.EphemeralKeys("k1")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &auth.Config{
		Upstreams: []auth.Upstream{{Issuer: ci.URL, Audience: "fb-acme-dev", Kind: auth.KindDeployer}},
		Deployers: []auth.Deployer{
			{Name: "www-production", Issuer: ci.URL, Subject: w.subject, Allow: []string{"hosting:www", "rollout:ruleset/default", "config:web"}},
			{Name: "www-previews", Issuer: ci.URL, Subject: "repo:acme/app:pull_request", Allow: []string{"hosting:www/pr-*"}},
		},
	}
	dir := &auth.Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := dir.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	edge := http.NewServeMux()
	srv := httptest.NewServer(edge)
	t.Cleanup(srv.Close)
	w.edge = srv.URL
	svc := &auth.Service{Project: "acme", Env: "dev", Config: cfg, Dir: dir, Upstream: &auth.Verifier{Upstreams: cfg.Upstreams},
		Issuer: &auth.Issuer{URL: srv.URL + "/auth", Audience: "fb-acme-dev", Keys: keys, TTL: life, RefreshTTL: time.Hour}}
	authAPI := http.StripPrefix("/auth", svc.Handler())
	edge.HandleFunc("/auth/", func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/v1/token" {
			w.exchanged.Add(1)
		}
		authAPI.ServeHTTP(rw, r)
	})

	w.sites = hosting.Env{JS: js, Blobs: &memBlobs{objs: map[string][]byte{}}, Project: "acme", Env: "dev"}
	if err := w.sites.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	edge.Handle("/v1/sites/", (&hosting.DeployAPI{Env: w.sites, TempDir: t.TempDir(),
		Verifier: &authn.Verifier{Issuer: srv.URL + "/auth", Audience: deploytoken.Audience("fb-acme-dev")}}).Handler())

	w.flags = config.Env{JS: js, Project: "acme", Env: "dev"}
	if err := w.flags.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	edge.Handle("/v1/flags/", (&config.DeployAPI{Env: w.flags,
		Verifier: &authn.Verifier{Issuer: srv.URL + "/auth", Audience: deploytoken.Audience("fb-acme-dev")}}).Handler())

	still := rollout.RouterFunc(func(context.Context, rollout.Spec, rollout.Traffic) error { return nil })
	edge.Handle("/v1/rollouts", rollout.DeployHandler(rollout.NewManager(&rollout.Controller{Source: "//test",
		Routers: map[rollout.Kind]rollout.Router{rollout.KindRuleSet: still, rollout.KindFunction: still}}),
		&authn.Verifier{Issuer: srv.URL + "/auth", Audience: deploytoken.Audience("fb-acme-dev")}))

	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", ci.URL+"/idtoken?api-version=2.0")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "runner-secret")
	t.Setenv("FLYERBASE_JOB_TOKEN", "")
	t.Setenv("S3_ACCESS_KEY_ID", "")
	t.Setenv("S3_SECRET_ACCESS_KEY", "")
	return w
}

func (w *deployWorld) run(args ...string) (string, error) {
	var out bytes.Buffer
	err := hostingCmd(append(args, "-url", w.edge, "-project", "acme"), &out, nil)
	return out.String(), err
}

func siteDir(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	for name, b := range map[string]string{"index.html": body, "app.js": "x()"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Every hosting command that changes or shows an environment works for a GitHub job
// that has nothing but the environment's address.
func TestHostingFromAGitHubJob(t *testing.T) {
	w := newDeployWorld(t, 15*time.Minute)
	one, two := siteDir(t, "one"), siteDir(t, "two")
	var r1, r2 hosting.Released
	must := func(want string, args ...string) string {
		t.Helper()
		out, err := w.run(args...)
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("%v: %q, %v; want %q", args, out, err, want)
		}
		return out
	}
	must("new file: /app.js", "deploy", "www", one, "-dry-run")
	if err := json.Unmarshal([]byte(must("", "deploy", "www", one, "-json")), &r1); err != nil || r1.Release == "" {
		t.Fatal(r1, err)
	}
	must("2 files, 0 new", "deploy", "www", one, "-no-release")
	must("www/live already serves release "+r1.Release, "deploy", "www", one)
	must("2 files, 1 new", "deploy", "www", two, "-channel", "pr-1", "-expires", "7d")
	if err := json.Unmarshal([]byte(must("", "deploy", "www", two, "-json")), &r2); err != nil || r2.PreviousRelease != r1.Release {
		t.Fatal(r2, err)
	}
	must("changed file: /index.html", "diff", "www", "live")
	must("now serves release "+r1.Release, "rollback", "www", "live")
	must("now serves release "+r2.Release, "release", "www", "live", r2.Release)
	must("www-production", "history", "www", "live")
	must("pr-1", "channels", "www")
	must("is taken down", "remove", "www", "pr-1")
	cur, err := w.sites.Current(t.Context(), "www", "live")
	if err != nil || cur.Release != r2.Release || cur.Event.AuthID != "www-production" || !strings.Contains(cur.Event.Operator, "acme/app") {
		t.Fatalf("the last move: %+v, %+v, %v", cur, cur.Event, err)
	}

	w.subject = "repo:acme/app:pull_request"
	if _, err := w.run("deploy", "www", one); err == nil || !strings.Contains(err.Error(), "doesn't allow that") {
		t.Errorf("a pull request deploys to live: %v", err)
	}
	must("www/pr-2 now serves", "deploy", "www", one, "-channel", "pr-2")
	w.subject = "repo:mallory/app:environment:production"
	if _, err := w.run("deploy", "www", one); err == nil || !strings.Contains(err.Error(), "a deploy token from the Auth API") {
		t.Errorf("somebody else's repository: %v", err)
	}
}

func TestRolloutFromAGitHubJob(t *testing.T) {
	w := newDeployWorld(t, 15*time.Minute)
	start := func(kind, target string, flags ...string) error {
		t.Helper()
		file := filepath.Join(t.TempDir(), "spec.json")
		spec := fmt.Sprintf(`{"id":"r-%s","kind":%q,"target":%q,"stable":"a","candidate":"b","strategy":{"steps":[{"weight":10,"hold":"10m"}]}}`, kind, kind, target)
		if err := os.WriteFile(file, []byte(spec), 0o600); err != nil {
			t.Fatal(err)
		}
		return rolloutCmd(append(append([]string{"-server", w.edge}, flags...), "start", "-f", file))
	}
	signIn := []string{"-auth-url", w.edge + "/auth", "-project", "acme"}
	if err := start("ruleset", "default"); err == nil || !strings.Contains(err.Error(), "a deploy token is needed") {
		t.Errorf("without a token: %v", err)
	}
	if err := start("function", "shop/checkout", signIn...); err == nil || !strings.Contains(err.Error(), "doesn't allow a rollout of that") {
		t.Errorf("of what it wasn't given: %v", err)
	}
	if err := start("ruleset", "default", signIn...); err != nil {
		t.Error(err)
	}
	w.subject = "repo:mallory/app:environment:production"
	if err := start("ruleset", "default", signIn...); err == nil || !strings.Contains(err.Error(), "a deploy token from the Auth API") {
		t.Errorf("somebody else's repository: %v", err)
	}
	if err := start("ruleset", "default", "-audience", "x"); err == nil || !strings.Contains(err.Error(), "there is no -auth-url") {
		t.Errorf("-audience alone: %v", err)
	}
}

func TestConfigFromAGitHubJob(t *testing.T) {
	w := newDeployWorld(t, 15*time.Minute)
	one := `{"flags":{"banner":{"state":"ENABLED","variants":{"a":1,"b":2},"defaultVariant":"a"}}}`
	two := strings.Replace(one, `"defaultVariant":"a"`, `"defaultVariant":"b"`, 1)
	run := func(stdin string, args ...string) (string, error) {
		var out bytes.Buffer
		err := configCmd(append(args, "-url", w.edge, "-project", "acme"), strings.NewReader(stdin), &out)
		return out.String(), err
	}
	must := func(stdin, want string, args ...string) string {
		t.Helper()
		out, err := run(stdin, args...)
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("%v: %v\n%s\nwant %q", args, err, out, want)
		}
		return out
	}
	must(one, "web has no revision yet", "publish", "web", "-", "-dry-run")
	must(one, "published web revision", "publish", "web", "-")
	must(one, "web is unchanged", "publish", "web", "-")
	must(two, "changed flag: banner", "publish", "web", "-", "-dry-run")
	must(two, "changed: banner", "publish", "web", "-")
	hist, err := w.flags.History(t.Context(), "web")
	if err != nil || len(hist) != 2 {
		t.Fatalf("%d revisions, %v", len(hist), err)
	}
	first := hist[0].Revision
	must("", "banner", "diff", "web", first)
	must("", "rolled back web revision "+first, "rollback", "web", first)
	must("", `"defaultVariant": "a"`, "get", "web")
	must("", "www-production (rollback)", "history", "web")
	last, err := w.flags.Current(t.Context(), "web")
	if err != nil || last.Event.AuthType != event.AuthOperator || last.Event.AuthID != "www-production" || !strings.Contains(last.Event.Operator, "acme/app") {
		t.Errorf("the event names %+v, %v", last.Event, err)
	}

	if _, err := run(one, "publish", "mobile", "-"); err == nil || !strings.Contains(err.Error(), "doesn't allow that") {
		t.Errorf("a set it wasn't given: %v", err)
	}
	if _, err := run("", "rollback", "web", "nope"); !errors.Is(err, config.ErrNotFound) {
		t.Errorf("a revision that isn't there: %v", err)
	}
	if _, err := run("{}", "publish", "web", "-"); !errors.Is(err, config.ErrInvalid) {
		t.Errorf("no flag set: %v", err)
	}
	if _, err := run(one, "publish", "web", "-", "-nats", "nats://x"); err == nil || !strings.Contains(err.Error(), "-url does without") {
		t.Errorf("-nats with -url: %v", err)
	}
	w.subject = "repo:acme/app:pull_request"
	if _, err := run("", "get", "web"); err == nil || !strings.Contains(err.Error(), "doesn't allow that") {
		t.Errorf("the credential for previews reads the flags: %v", err)
	}
}

func TestDeployersAreListed(t *testing.T) {
	cfg := `{"agents":[{"name":"x"}],"deployers":[
	  {"name":"www-production","issuer":"https://ci.example","subject":"repo:acme/app:environment:production","claims":{"ref":"main"},"allow":["hosting:www","config:web"]},
	  {"name":"odd","issuer":"https://ci.example","subject":"s","allow":["data:*"]}]}`
	var out bytes.Buffer
	if err := deployersCmd([]string{"-"}, strings.NewReader(cfg), &out); err != nil {
		t.Fatal(err)
	}
	want := `NAME            MAY                 HELD BY                                         ISSUER
www-production  hosting:www         repo:acme/app:environment:production, ref=main  https://ci.example
                config:web
odd             data:* (not valid)  s                                               https://ci.example
`
	got := regexp.MustCompile(`(?m) +$`).ReplaceAllString(out.String(), "")
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	out.Reset()
	if err := deployersCmd([]string{"-json", "-"}, strings.NewReader(`{}`), &out); err != nil || out.String() != "[]\n" {
		t.Errorf("none: %q, %v", out.String(), err)
	}
}

func TestHostingRenewsItsDeployToken(t *testing.T) {
	w := newDeployWorld(t, 2*time.Second)
	fs := &deploySignIn{auth: w.edge + "/auth", http: http.DefaultClient}
	var err error
	if fs.job, err = jobToken(http.DefaultClient, "", "fb-acme-dev"); err != nil {
		t.Fatal(err)
	}
	first, err := fs.token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if again, err := fs.token(t.Context()); err != nil || again != first || w.exchanged.Load() != 1 {
		t.Errorf("a token that is good is exchanged again: %d times, %v", w.exchanged.Load(), err)
	}
	time.Sleep(1100 * time.Millisecond)
	if again, err := fs.token(t.Context()); err != nil || again == first {
		t.Errorf("a token that runs out stays in use: %v", err)
	}
}

func TestHostingOverTheAPINeedsAJobsToken(t *testing.T) {
	w := newDeployWorld(t, time.Minute)
	dir := siteDir(t, "one")
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("eyJ.secret.token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := w.run("deploy", "www", dir, "-job-token-file", file)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("a token that is none: %v", err)
	}
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	t.Setenv("GITHUB_ACTIONS", "true")
	if _, err := w.run("channels", "www"); err == nil || !strings.Contains(err.Error(), "id-token: write") {
		t.Errorf("a job without the permission: %v", err)
	}
	t.Setenv("GITHUB_ACTIONS", "")
	if _, err := w.run("channels", "www"); err == nil || !strings.Contains(err.Error(), "FLYERBASE_JOB_TOKEN") {
		t.Errorf("no job: %v", err)
	}
	for _, args := range [][]string{{"-nats", "nats://x"}, {"-s3-bucket", "b"}} {
		if _, err := w.run(append([]string{"channels", "www"}, args...)...); err == nil || !strings.Contains(err.Error(), "-url does without") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if err := hostingCmd([]string{"channels", "www", "-audience", "x"}, &bytes.Buffer{}, nil); err == nil || !strings.Contains(err.Error(), "there is no -url") {
		t.Errorf("-audience alone: %v", err)
	}
	if w.exchanged.Load() != 1 {
		t.Error(fmt.Sprint("exchanges: ", w.exchanged.Load()))
	}
}
