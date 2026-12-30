package config

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/deploytoken/deploytokentest"
)

func TestDeployTokensChangeOnlyTheirSets(t *testing.T) {
	e := setup(t)
	if _, err := e.Publish(t.Context(), "other", []byte(v1), origin); err != nil {
		t.Fatal(err)
	}
	iss, aud := deploytokentest.NewIssuer(t), deploytoken.Audience("fb-demo-dev")
	srv := httptest.NewServer((&DeployAPI{Env: e, Verifier: &authn.Verifier{Issuer: iss.URL, Audience: aud}}).Handler())
	defer srv.Close()
	ask := func(tok, method, path, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	requests := [][2]string{{"GET", ""}, {"GET", "/history"}, {"GET", "/diff?revision=x"}, {"POST", "/compare"}, {"POST", "/publish"}, {"POST", "/rollback"}}
	refused := func(name, tok, set string, want int) {
		t.Helper()
		var first string
		for _, r := range requests {
			code, body := ask(tok, r[0], "/v1/flags/"+set+r[1], v1)
			if first == "" {
				first = body
			}
			if code != want || body != first {
				t.Errorf("%s, %s %s%s: %d %s", name, r[0], set, r[1], code, body)
			}
		}
	}
	tok := iss.Token(aud, deploytoken.Kind, "config:web", "hosting:other", "rollout:config/other")
	refused("no token", "", "web", http.StatusUnauthorized)
	refused("a user's token", iss.Token("fb-demo-dev", "user", "config:web"), "web", http.StatusUnauthorized)
	refused("another environment's", iss.Token("fb-demo-prod#deploy", deploytoken.Kind, "config:web"), "web", http.StatusUnauthorized)
	refused("not a deployer's", iss.Token(aud, "workload", "config:web"), "web", http.StatusUnauthorized)
	refused("another set", tok, "other", http.StatusForbidden)
	refused("a set that isn't there", tok, "nope", http.StatusForbidden)
	refused("no name of a set", iss.Token(aud, deploytoken.Kind, "config:*"), "a.b", http.StatusForbidden)
	if h, err := e.History(t.Context(), "other"); err != nil || len(h) != 1 {
		t.Fatalf("a refused request published: %d, %v", len(h), err)
	}

	for name, c := range map[string]struct {
		method, path, body string
		want               int
	}{
		"nothing published yet": {"GET", "", "", http.StatusNotFound},
		"no history":            {"GET", "/history", "", http.StatusNotFound},
		"no flag set":           {"POST", "/publish", `{"flags":{"a":{"state":"on"}}}`, http.StatusBadRequest},
		"too large":             {"POST", "/publish", strings.Repeat(" ", maxSet) + v1, http.StatusRequestEntityTooLarge},
		"three revisions":       {"GET", "/diff?revision=a&revision=b&revision=c", "", http.StatusBadRequest},
		"a rollback of nothing": {"POST", "/rollback", `{"revision":"x"}`, http.StatusNotFound},
		"a rollback without":    {"POST", "/rollback", `x`, http.StatusBadRequest},
	} {
		if code, body := ask(tok, c.method, "/v1/flags/web"+c.path, c.body); code != c.want || strings.Contains(body, "internal") {
			t.Errorf("%s: %d %s, want %d", name, code, body, c.want)
		}
	}
	if code, body := ask(tok, "POST", "/v1/flags/web/publish", v1); code != http.StatusOK || !strings.Contains(body, `"by":"shop-ci"`) {
		t.Fatalf("publish: %d %s", code, body)
	}
	if code, body := ask(tok, "POST", "/v1/flags/web/publish", v1); code != http.StatusOK || strings.TrimSpace(body) != `{"revision":null}` {
		t.Errorf("the same again: %d %s", code, body)
	}
	if code, body := ask(tok, "GET", "/v1/flags/web/diff?revision=nope", ""); code != http.StatusNotFound || !strings.Contains(body, "nope") {
		t.Errorf("a revision that isn't kept: %d %s", code, body)
	}
	r, err := e.Current(t.Context(), "web")
	if err != nil || r.Event.AuthID != "shop-ci" || r.Event.Operator != "run 7" {
		t.Errorf("the event names %+v, %v", r.Event, err)
	}
}

// A publish whose answer got lost must not go out twice, and one that a limit turned
// away must.
func TestRemoteSendsAgainOnlyWhatChangesNothing(t *testing.T) {
	e := setup(t)
	iss, aud := deploytokentest.NewIssuer(t), deploytoken.Audience("fb-demo-dev")
	api := (&DeployAPI{Env: e, Verifier: &authn.Verifier{Issuer: iss.URL, Audience: aud}}).Handler()
	var mu sync.Mutex
	fail, seen := http.StatusBadGateway, map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path]++
		n, status := seen[r.URL.Path], fail
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(status)
			return
		}
		api.ServeHTTP(w, r)
	}))
	defer srv.Close()
	r := Remote{Client: deploytoken.Client{URL: srv.URL, HTTP: srv.Client(), Wait: time.Millisecond,
		Token: func(context.Context) (string, error) { return iss.Token(aud, deploytoken.Kind, "config:web"), nil }}}
	if _, err := r.DryRun(t.Context(), "web", []byte(v1)); err != nil {
		t.Errorf("a dry run: %v", err)
	}
	if _, err := r.Publish(t.Context(), "web", []byte(v1), origin); err == nil || seen["/v1/flags/web/publish"] != 1 {
		t.Errorf("a publish whose fate is unknown: %v, sent %d times", err, seen["/v1/flags/web/publish"])
	}
	mu.Lock()
	clear(seen)
	fail = http.StatusTooManyRequests
	mu.Unlock()
	if got, err := r.Publish(t.Context(), "web", []byte(v1), origin); err != nil || got == nil {
		t.Errorf("a publish that a limit held up: %v", err)
	}
}
