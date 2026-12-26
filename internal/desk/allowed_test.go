package desk

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

// allowedDesk is a desk's AllowedPath alone, with a clock of its own.
type allowedDesk struct {
	t   *testing.T
	h   http.Handler
	mu  sync.Mutex
	now time.Time
}

func newAllowedDesk(t *testing.T) *allowedDesk {
	d := &allowedDesk{t: t, now: time.Date(2026, 12, 26, 22, 0, 0, 0, time.UTC)}
	h := (&Server{Auth: caller.Authenticator{TrustPayloadHeader: true}}).Allowed()
	h.(*allowed).now = func() time.Time { d.mu.Lock(); defer d.mu.Unlock(); return d.now }
	d.h = h
	return d
}

func (d *allowedDesk) later(by time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.now = d.now.Add(by)
}

// do calls the desk as c, or as nobody, and returns what it says.
func (d *allowedDesk) do(method, id, body string, c *caller.Claims) (int, string) {
	d.t.Helper()
	r := httptest.NewRequest(method, AllowedPath+id, strings.NewReader(body))
	r.Header = asCaller(c)
	rec := httptest.NewRecorder()
	d.h.ServeHTTP(rec, r)
	b, _ := io.ReadAll(rec.Result().Body)
	if got := rec.Result().Header.Get("Cache-Control"); got != "no-store" {
		d.t.Errorf("%s %s: Cache-Control %q", method, id, got)
	}
	return rec.Code, strings.TrimSpace(string(b))
}

func anID(n int) string { return fmt.Sprintf("%032x", n) }

const aBox = `{"key":"k","box":"b"}`

// A signed-in person leaves an agent's sign-in at the desk, and the command that knows
// the request's id picks it up, twice within a minute if the first answer got lost.
func TestAllowed(t *testing.T) {
	d := newAllowedDesk(t)
	ann := &caller.Claims{Sub: "ann"}
	expect := func(what string, code int, body string, wantCode int, want string) {
		t.Helper()
		if code != wantCode || !strings.Contains(body, want) {
			t.Fatalf("%s: %d %q, want %d %q", what, code, body, wantCode, want)
		}
	}
	code, body := d.do("GET", anID(1), "", nil)
	expect("before anyone has allowed it", code, body, 404, "nobody has allowed it yet")
	code, body = d.do("GET", anID(1)+"?state", "", nil)
	expect("its state then", code, body, 404, "nobody")

	code, body = d.do("POST", anID(1), aBox, ann)
	expect("allowing it", code, body, 204, "")
	code, body = d.do("POST", anID(1), `{"key":"other","box":"other"}`, &caller.Claims{Sub: "bob"})
	expect("allowing it again, as somebody else", code, body, 409, "used already")
	code, body = d.do("GET", anID(1)+"?state", "", nil)
	expect("its state while it waits", code, body, 200, `{"collected":false}`)

	d.later(23 * time.Hour)
	for range 2 {
		code, body = d.do("GET", anID(1), "", nil)
		expect("picking it up", code, body, 200, aBox)
		d.later(50 * time.Second)
	}
	code, body = d.do("GET", anID(1)+"?state", "", nil)
	expect("its state after that", code, body, 200, `{"collected":true}`)
	code, body = d.do("GET", anID(1), "", nil)
	expect("picking it up much later", code, body, 410, "picked up already")
	code, body = d.do("POST", anID(1), aBox, ann)
	expect("allowing it once more after that", code, body, 409, "used already")

	// After a day the desk knows nothing of it any more.
	d.later(time.Hour)
	code, body = d.do("GET", anID(1)+"?state", "", nil)
	expect("its state a day later", code, body, 404, "nobody")
	code, body = d.do("POST", anID(2), aBox, ann)
	expect("another one", code, body, 204, "")
	d.later(AllowFor)
	code, body = d.do("GET", anID(2), "", nil)
	expect("one that nobody picked up for a day", code, body, 404, "nobody")
}

// Only a person allows an agent anything: no guest, no agent, not even one that acts
// for them, and no workload.
func TestAllowedByAPersonOnly(t *testing.T) {
	d := newAllowedDesk(t)
	for name, c := range map[string]*caller.Claims{
		"a guest":           nil,
		"an anonymous user": {Sub: "anon", Anonymous: true},
		"ann's own agent":   {Sub: "client:claude-code:ann", Kind: "agent", ActOnBehalf: "ann", Scope: "desk", Hops: 1},
		"a house agent":     {Sub: "agent:roadmap-planner", Kind: "agent", Scope: "problems:plan"},
		"a workload":        {Sub: "flyerbase-desk", Kind: "workload", Roles: []string{"desk"}},
	} {
		if code, body := d.do("POST", anID(1), aBox, c); code != 401 || !strings.Contains(body, "a signed-in person allows it") {
			t.Errorf("%s: %d %q", name, code, body)
		}
	}
	if code, body := d.do("GET", anID(1), "", nil); code != 404 {
		t.Fatalf("after all that: %d %q", code, body)
	}
}

// The desk keeps only what a request can need, and nobody fills its memory.
func TestAllowedLimits(t *testing.T) {
	d := newAllowedDesk(t)
	ann := &caller.Claims{Sub: "ann"}
	for _, id := range []string{"", "x", anID(1)[1:], anID(1) + "0", strings.ToUpper(anID(0xabc)), anID(1) + "/x"} {
		for _, method := range []string{"GET", "POST"} {
			if code, body := d.do(method, id, aBox, ann); code != 404 || body != "no such request" {
				t.Errorf("%s %q: %d %q", method, id, code, body)
			}
		}
	}
	if code, _ := d.do("DELETE", anID(1), "", ann); code != 405 {
		t.Errorf("DELETE: %d", code)
	}
	big, _ := json.Marshal(Sealed{Key: "k", Box: strings.Repeat("b", 8<<10)})
	for _, body := range []string{"", "{}", "[]", `{"key":"k"}`, `{"box":"b"}`, string(big)} {
		if code, says := d.do("POST", anID(1), body, ann); code != 400 {
			t.Errorf("a body of %d bytes that begins with %.12q: %d %q", len(body), body, code, says)
		}
	}
	// What a sign-in takes fits in.
	fits, _ := json.Marshal(Sealed{Key: strings.Repeat("k", 87), Box: strings.Repeat("b", 4<<10)})
	if code, says := d.do("POST", anID(0), string(fits), ann); code != 204 {
		t.Fatalf("a sign-in of %d bytes: %d %q", len(fits), code, says)
	}

	// One person has only so many waiting, and all of them together.
	for i := 1; i < maxAllowedEach; i++ {
		if code, body := d.do("POST", anID(i), aBox, ann); code != 204 {
			t.Fatalf("ann's number %d: %d %q", i+1, code, body)
		}
	}
	if code, body := d.do("POST", anID(9999), aBox, ann); code != 429 || !strings.Contains(body, "try again later") {
		t.Fatalf("one too many for ann: %d %q", code, body)
	}
	for i := maxAllowedEach; i < maxAllowed; i++ {
		if code, body := d.do("POST", anID(i), aBox, &caller.Claims{Sub: fmt.Sprint("p", i/maxAllowedEach)}); code != 204 {
			t.Fatalf("number %d: %d %q", i+1, code, body)
		}
	}
	if code, body := d.do("POST", anID(9999), aBox, &caller.Claims{Sub: "zoe"}); code != 429 {
		t.Fatalf("one too many for the desk: %d %q", code, body)
	}
	d.later(AllowFor)
	if code, body := d.do("POST", anID(9999), aBox, ann); code != 204 {
		t.Fatalf("a day later: %d %q", code, body)
	}
}
