package console

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/siteauth"
	"github.com/ns-consult/flyerbase/internal/siteauth/siteauthtest"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// publicFixture is the console on the internet: sign-in on, runs on.
func publicFixture(t *testing.T) (*fixture, *siteauthtest.Issuer, string) {
	t.Helper()
	f, _, _ := runsFixture(t)
	f.s.Launch = true
	iss := siteauthtest.New(t, "flyerbase-console")
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	site, err := siteauth.New(siteauth.Config{Issuer: iss.URL, ClientID: iss.ClientID, PublicURL: srv.URL,
		Owners: []string{"owner@example.com"}, Key: bytes.Repeat([]byte("k"), 32)})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Site = site
	h = f.s.Handler()
	return f, iss, srv.URL
}

func getAs(t *testing.T, c *http.Client, url string, v any) {
	t.Helper()
	res, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("GET %s: %d %s", url, res.StatusCode, b)
	}
	if err := json.NewDecoder(res.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

func launchAs(t *testing.T, c *http.Client, url string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/api/swarms/triage/runs", strings.NewReader(`{"goal":"Check the weekend","role":"check"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ConsoleHeader, "1")
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

// Visitors can look but not change anything; only the owner, signed in,
// can launch.
func TestOnlyOwnerChangesThings(t *testing.T) {
	f, iss, url := publicFixture(t)
	visitor := http.DefaultClient

	var o Overview
	getAs(t, visitor, url+"/api/overview", &o)
	if o.Viewer.CanWrite || o.Launch || o.Viewer.Email != "" || o.Viewer.SignInURL == "" {
		t.Fatalf("visitor viewer = %+v launch %v", o.Viewer, o.Launch)
	}
	if code := launchAs(t, visitor, url); code != http.StatusForbidden {
		t.Fatalf("visitor launch: %d", code)
	}
	req, _ := http.NewRequest(http.MethodPost, url+"/api/runs/anything/stop", nil)
	req.Header.Set(ConsoleHeader, "1")
	if res, err := visitor.Do(req); err != nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("visitor stop: %v %v", res.StatusCode, err)
	}

	// Someone else signs in: still a visitor.
	iss.As("someone@example.com", true)
	other, _ := siteauthtest.SignIn(t, url)
	if code := launchAs(t, other, url); code != http.StatusForbidden {
		t.Fatalf("other launch: %d", code)
	}

	iss.As("owner@example.com", true)
	owner, code := siteauthtest.SignIn(t, url)
	if code != http.StatusOK {
		t.Fatalf("owner sign-in: %d", code)
	}
	getAs(t, owner, url+"/api/overview", &o)
	if !o.Viewer.CanWrite || !o.Launch || o.Viewer.Email != "owner@example.com" {
		t.Fatalf("owner viewer = %+v launch %v", o.Viewer, o.Launch)
	}
	if code := launchAs(t, owner, url); code != http.StatusCreated {
		t.Fatalf("owner launch: %d", code)
	}
	runs, _ := f.s.runs(httptest.NewRequest(http.MethodGet, "/", nil), "triage")
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
}

// Visitors see where the work is, not what is in it.
func TestVisitorsView(t *testing.T) {
	f, iss, url := publicFixture(t)
	f.post(t, "flyer-1", 0, map[string]any{"topic": "Extract jazz night", "role": "extract", "status": "claimed", "author": "user-7f3a",
		"attempts": []any{map[string]any{"lapsed": "out_of_time", "result": map[string]any{"text": "half a draft"}}},
		"claim":    map[string]any{"agent": "extractor", "session": "s1"}, "data": map[string]any{"phone": "555-0100"},
		"brief": map[string]any{"text": "secret brief", "area": "intake"}})
	f.post(t, "flyer-2", 0, map[string]any{"topic": "Check overlap", "role": "check", "status": "done", "author": "extractor",
		"result": map[string]any{"conflict": true}, "verification": map[string]any{"verdict": "verified", "findings": "the venue's private notes"},
		"release": map[string]any{"reason": "too_big", "note": "said something"}})
	f.agentEvent(t, "checker", "s2", event.AgentSessionEnded, agent.Ended{Session: "s2", Outcome: "failed", Turns: 1, Tokens: 100, Reason: "tool denied: key sk-123"})

	var o Overview
	getAs(t, http.DefaultClient, url+"/api/overview", &o)
	if o.Namespace != "" {
		t.Fatalf("namespace shown: %q", o.Namespace)
	}
	for _, sv := range o.Services {
		if sv.Detail != "" || sv.URL != "" {
			t.Fatalf("service detail shown: %+v", sv)
		}
	}
	raw := func(c *http.Client) string {
		res, err := c.Get(url + "/api/swarms/triage")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	body := raw(http.DefaultClient)
	for _, leak := range []string{"555-0100", "secret brief", "half a draft", "private notes", "said something", "conflict", "sk-123", "user-7f3a", "no buildpack", "fb-demo-dev"} {
		if strings.Contains(body, leak) {
			t.Errorf("visitor sees %q", leak)
		}
	}
	var d SwarmDetail
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	byID := map[string]Task{}
	for _, task := range d.Board {
		byID[task.ID] = task
	}
	if t1 := byID["flyer-1"]; t1.Topic != "Extract jazz night" || t1.Status != "claimed" || t1.Author != aPerson || t1.Claim["agent"] != "extractor" || t1.Brief["area"] != "intake" || len(t1.Brief) != 1 ||
		t1.Attempts != 1 || t1.Rejected != 0 || t1.LastTry != "lapsed" {
		t.Fatalf("flyer-1 = %+v", t1)
	}
	if t2 := byID["flyer-2"]; t2.Author != "extractor" || t2.Verification["verdict"] != "verified" || t2.Release["reason"] != "too_big" {
		t.Fatalf("flyer-2 = %+v", t2)
	}

	// The owner sees all of it.
	iss.As("owner@example.com", true)
	owner, _ := siteauthtest.SignIn(t, url)
	full := raw(owner)
	for _, want := range []string{"555-0100", "private notes", "sk-123"} {
		if !strings.Contains(full, want) {
			t.Errorf("owner misses %q", want)
		}
	}
}

// The map needs a run's correlation to tell which tasks ended with it.
func TestPublicRun(t *testing.T) {
	r := publicRun(RunView{Name: "r", Spec: v1alpha1.SwarmRunSpec{Goal: v1alpha1.Goal{Text: "secret goal"}},
		Status: v1alpha1.SwarmRunStatus{Phase: v1alpha1.RunBudgetExhausted, Reason: "secret reason", Correlation: "c1"}})
	if r.Spec.Goal.Text != "" || r.Status.Reason != "" || r.Status.Correlation != "c1" || r.Status.Phase != v1alpha1.RunBudgetExhausted {
		t.Fatalf("run = %+v", r)
	}
}

func TestPublicActivity(t *testing.T) {
	agents := members(&v1alpha1.Swarm{Spec: v1alpha1.SwarmSpec{Members: []v1alpha1.SwarmMember{{Agent: "checker"}}}})
	a := publicActivity(Activity{Kind: "ended", Agent: "checker", Text: "session failed after 1 turns, 100 tokens: tool denied"}, agents)
	if a.Text != "session failed after 1 turns, 100 tokens" {
		t.Fatalf("ended = %q", a.Text)
	}
	a = publicActivity(Activity{Kind: "board", Agent: "uid-9", Text: "removed boards/x"}, agents)
	if a.Agent != aPerson || a.Text != "a task was removed" {
		t.Fatalf("board = %+v", a)
	}
}

// Only the owner may add a task by hand; visitors aren't offered the form.
func TestOnlyOwnerAddsTasks(t *testing.T) {
	f, iss, url := publicFixture(t)
	log, err := commitlog.NewSharded(f.js, subject.Scope{Project: "demo", Env: "dev", Database: "default"}, 1, 5*time.Second, 3)
	if err != nil {
		t.Fatal(err)
	}
	f.s.BoardLog = log
	add := func(c *http.Client) int {
		req, _ := http.NewRequest(http.MethodPost, url+"/api/swarms/triage/tasks", strings.NewReader(`{"topic":"Weekend flyers parse","role":"check"}`))
		req.Header.Set(ConsoleHeader, "1")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	var o Overview
	getAs(t, http.DefaultClient, url+"/api/overview", &o)
	if o.AddTasks {
		t.Fatal("visitor is offered adding tasks")
	}
	if code := add(http.DefaultClient); code != http.StatusForbidden {
		t.Fatalf("visitor add: %d", code)
	}
	iss.As("owner@example.com", true)
	owner, _ := siteauthtest.SignIn(t, url)
	getAs(t, owner, url+"/api/overview", &o)
	if !o.AddTasks {
		t.Fatal("owner is not offered adding tasks")
	}
	if code := add(owner); code != http.StatusCreated {
		t.Fatalf("owner add: %d", code)
	}
	var d SwarmDetail
	getAs(t, owner, url+"/api/swarms/triage", &d)
	n := 0
	for _, x := range d.Board {
		if x.Topic == "Weekend flyers parse" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("added task on the board %d times", n)
	}
}

// A page on another subdomain has the owner's cookie sent along, and still
// can't read or change anything.
func TestOtherSubdomainsStayOut(t *testing.T) {
	f, iss, url := publicFixture(t)
	iss.As("owner@example.com", true)
	owner, _ := siteauthtest.SignIn(t, url)
	send := func(method, path, site string) int {
		req, _ := http.NewRequest(method, url+path, strings.NewReader(`{"goal":"Check the weekend","role":"check"}`))
		req.Header.Set(ConsoleHeader, "1")
		req.Header.Set("Sec-Fetch-Site", site)
		res, err := owner.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	for _, site := range []string{"same-site", "cross-site"} {
		for path, method := range map[string]string{"/api/overview": "GET", "/api/swarms/triage/live": "GET", "/api/swarms/triage/runs": "POST"} {
			if code := send(method, path, site); code != http.StatusForbidden {
				t.Errorf("%s %s from %s: %d", method, path, site, code)
			}
		}
		if code := send("GET", "/", site); code != http.StatusOK { // a link to the console
			t.Errorf("the page itself from %s: %d", site, code)
		}
	}
	if runs, _ := f.s.runs(httptest.NewRequest(http.MethodGet, "/", nil), "triage"); len(runs) != 0 {
		t.Fatalf("runs = %d", len(runs))
	}
	if code := send("POST", "/api/swarms/triage/runs", "same-origin"); code != http.StatusCreated {
		t.Fatalf("the owner's own page: %d", code)
	}
}
