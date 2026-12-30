package rollout

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/deploytoken/deploytokentest"
	"github.com/ns-consult/flyerbase/internal/event"
)

func TestDeployTokensMoveOnlyWhatTheyName(t *testing.T) {
	c, rt, m, ev, ck := newRig(t)
	c.Routers[KindRuleSet] = rt
	mgr := NewManager(c)
	iss := deploytokentest.NewIssuer(t)
	aud := deploytoken.Audience("fb-demo-dev")
	srv := httptest.NewServer(DeployHandler(mgr, &authn.Verifier{Issuer: iss.URL, Audience: aud}))
	defer srv.Close()
	operators := httptest.NewServer(Handler(mgr))
	defer operators.Close()
	ask := func(base, tok, method, path, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	spec := func(id, kind, target string) string {
		return fmt.Sprintf(`{"id":%q,"kind":%q,"target":%q,"stable":"p-1","candidate":"p-2",
	  "strategy":{"interval":"10s","steps":[{"weight":5,"pause":true},{"weight":20,"hold":"5m"}],"checks":[{"name":"errors","query":"x","max":0.01}]}}`, id, kind, target)
	}
	release := func(id string, targets ...string) string {
		var ms []string
		for _, x := range targets {
			ms = append(ms, fmt.Sprintf(`{"kind":"function","target":%q,"stable":"a","candidate":"b"}`, x))
		}
		return fmt.Sprintf(`{"id":%q,"kind":"release","strategy":{"steps":[{"weight":50,"hold":"5m"}]},"members":[%s]}`, id, strings.Join(ms, ","))
	}
	tok := iss.Token(aud, deploytoken.Kind, "rollout:function/shop/*", "hosting:www")

	// Nobody without a token for deploying to this environment gets to anything.
	for name, bad := range map[string]string{"none": "", "no token": "x", "a user's": iss.Token("fb-demo-dev", "user", "rollout:function/shop/*"),
		"another environment's": iss.Token("fb-demo-prod#deploy", deploytoken.Kind, "rollout:function/shop/*"),
		"not a deployer's":      iss.Token(aud, "workload", "rollout:function/shop/*")} {
		for _, r := range [][2]string{{"POST", "/v1/rollouts"}, {"GET", "/v1/rollouts"}, {"GET", "/v1/rollouts/x"}, {"POST", "/v1/rollouts/x/abort"}, {"POST", "/v1/rollouts/x/resume"}} {
			if code, body := ask(srv.URL, bad, r[0], r[1], spec("x", "function", "shop/checkout")); code != http.StatusUnauthorized {
				t.Errorf("%s token, %s %s: %d %s", name, r[0], r[1], code, body)
			}
		}
	}
	// Nor does one that names something else.
	for name, body := range map[string]string{
		"another namespace": spec("x", "function", "bank/transfer"), "another kind": spec("x", "ruleset", "shop/checkout"),
		"out of the namespace": spec("x", "function", "shop/../bank/transfer"), "an escape": spec("x", "function", "shop/%2e%2e"),
		"a query": spec("x", "function", "shop/checkout?x"), "the prefix alone": spec("x", "function", "shop/"),
		"a release with one of another": release("x", "shop/a", "bank/b"), "an empty release": release("x"),
	} {
		if code, out := ask(srv.URL, tok, "POST", "/v1/rollouts", body); code != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	if len(rt.calls) != 0 || len(mgr.List()) != 0 {
		t.Fatalf("a refused request moved something: %v", rt.calls)
	}

	if code, out := ask(operators.URL, "", "POST", "/v1/rollouts", spec("rules", "ruleset", "default")); code != http.StatusCreated {
		t.Fatalf("an operator: %d %s", code, out)
	}
	code, out := ask(srv.URL, tok, "POST", "/v1/rollouts", spec("ro-1", "function", "shop/checkout"))
	if code != http.StatusCreated || !strings.Contains(out, `"by":{"name":"shop-ci","operator":"run 7"}`) {
		t.Fatalf("start: %d %s", code, out)
	}
	if code, out := ask(srv.URL, tok, "POST", "/v1/rollouts", release("rel", "shop/a", "shop/b")); code != http.StatusCreated {
		t.Fatalf("a release of its own: %d %s", code, out)
	}
	if _, out := ask(srv.URL, tok, "GET", "/v1/rollouts", ""); !strings.Contains(out, "ro-1") || !strings.Contains(out, `"rel"`) || strings.Contains(out, "rules") {
		t.Errorf("the list: %s", out)
	}
	for _, r := range [][2]string{{"GET", "/v1/rollouts/rules"}, {"POST", "/v1/rollouts/rules/abort"}, {"POST", "/v1/rollouts/rules/resume"}} {
		code, out := ask(srv.URL, tok, r[0], r[1], "")
		if _, none := ask(srv.URL, tok, r[0], strings.Replace(r[1], "rules", "nope", 1), ""); code != http.StatusNotFound || out != none {
			t.Errorf("%s %s: %d %s, and one that isn't there: %s", r[0], r[1], code, out, none)
		}
	}
	if ro, _ := mgr.Get("rules"); ro.Status.Phase.Terminal() || ro.Status.Step != 0 || ro.By != nil {
		t.Errorf("somebody else's rollout moved: %+v", ro)
	}

	// Each step names the credential that let it go on, and what a check does names nobody.
	ck.add(time.Second)
	m.vals["x"] = 0
	if code, out := ask(srv.URL, tok, "POST", "/v1/rollouts/ro-1/resume", ""); code != http.StatusOK {
		t.Fatalf("resume: %d %s", code, out)
	}
	m.vals["x"] = 1
	ck.add(time.Minute)
	mgr.Tick(t.Context())
	if code, out := ask(srv.URL, tok, "POST", "/v1/rollouts/rel/abort", `{"reason":"looks wrong"}`); code != http.StatusOK {
		t.Fatalf("abort: %d %s", code, out)
	}
	var got []string
	for _, e := range *ev {
		if e.Subject != "rules" {
			got = append(got, fmt.Sprintf("%s %s %s/%s/%s", e.Subject, strings.TrimPrefix(e.Type, event.TypePrefix), e.AuthType, e.AuthID, e.Operator))
		} else if e.AuthType != event.AuthSystem || e.AuthID != "" {
			t.Errorf("an operator's rollout names %s %q", e.AuthType, e.AuthID)
		}
	}
	want := `ro-1 rollout.v1.progressed operator/shop-ci/run 7
rel rollout.v1.progressed operator/shop-ci/run 7
ro-1 rollout.v1.progressed operator/shop-ci/run 7
ro-1 revision.v1.rolledBack system//
rel revision.v1.rolledBack operator/shop-ci/run 7`
	if s := strings.Join(got, "\n"); s != want {
		t.Errorf("events:\n%s\nwant\n%s", s, want)
	}
}
