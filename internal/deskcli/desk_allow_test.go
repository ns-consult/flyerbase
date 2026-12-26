package deskcli

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// allowPage is a desk where a person allows agents, and what the page at /allow/ does
// for them. The page itself does the same in a browser (internal/deskui/ui/allow).
type allowPage struct {
	*deskWorld
	url string

	mu    sync.Mutex
	boxes map[string]desk.Sealed
	// asked counts how often a command looked, and answer, if set, is what it gets
	// instead of an answer.
	asked  int
	answer func(n int) int
}

func newAllowPage(t *testing.T) *allowPage {
	p := &allowPage{deskWorld: newDeskWorld(t), boxes: map[string]desk.Sealed{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutPrefix(r.URL.Path, desk.AllowedPath)
		if !ok || r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
			t.Errorf("the desk was asked for %s %s", r.Method, r.URL)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.asked++
		if p.answer != nil {
			if code := p.answer(p.asked); code != 0 {
				w.WriteHeader(code)
				return
			}
		}
		s, ok := p.boxes[id]
		if !ok {
			http.Error(w, "nobody has allowed it yet", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(s)
	}))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

func (p *allowPage) args(more ...string) []string {
	return append([]string{"login", "-desk", p.url, "-auth", p.auth.URL, "-link"}, more...)
}

var printedLink = regexp.MustCompile(`(?m)^(http\S+/allow/#\S+)\nCode: (\S+)$`)

// link is what a command printed for its person.
func (p *allowPage) link(out string) (string, string) {
	p.t.Helper()
	m := printedLink.FindStringSubmatch(out)
	if m == nil {
		p.t.Fatalf("no link in\n%s", out)
	}
	return m[1], m[2]
}

// refreshOf is the refresh token that the Auth API gives uid's own agent.
func (p *allowPage) refreshOf(uid, client, model string) string {
	p.t.Helper()
	own := filepath.Join(p.t.TempDir(), "x.json")
	p.must("login", "-desk", p.url, "-auth", p.auth.URL, "-token-file", p.userToken(uid), "-client", client, "-model", model, "-config", own)
	c, err := loadDeskConfig(own)
	if err != nil {
		p.t.Fatal(err)
	}
	return c.RefreshToken
}

// allow presses Allow, as uid, for each agent that the link names.
func (p *allowPage) allow(link, uid string) {
	p.t.Helper()
	rs, err := readAllowLink(p.url, link)
	if err != nil {
		p.t.Fatal(err)
	}
	for _, r := range rs {
		p.leave(r, p.refreshOf(uid, r.client, r.model))
	}
}

// leave seals a text for the command behind r, as the page does, and puts it at the desk.
func (p *allowPage) leave(r allowRequest, text string) {
	p.t.Helper()
	own, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		p.t.Fatal(err)
	}
	pub, err := ecdh.P256().NewPublicKey(r.key)
	if err != nil {
		p.t.Fatal(err)
	}
	shared, err := own.ECDH(pub)
	if err != nil {
		p.t.Fatal(err)
	}
	c, err := allowCipher(shared, own.PublicKey().Bytes(), r.key)
	if err != nil {
		p.t.Fatal(err)
	}
	iv := make([]byte, c.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		p.t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.boxes[r.id()] = desk.Sealed{Key: base64.RawURLEncoding.EncodeToString(own.PublicKey().Bytes()),
		Box: base64.RawURLEncoding.EncodeToString(c.Seal(iv, iv, []byte(text), nil))}
}

// An agent whose person can't get to its machine is signed in with a link: nothing asks
// for the person's token there, and the link says who asks, with a code for them to
// compare.
func TestDeskLoginByLink(t *testing.T) {
	p := newAllowPage(t)
	// While nobody has pressed Allow, the command stays for as long as it was told to.
	start := p.clock()
	p.meanwhile = func() { p.advance(allowEvery) }
	out, _, err := p.run(p.args("-client", "claude-code-3", "-model", "claude-opus-5-6", "-wait", "10m")...)
	if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "Run the same command again to go on waiting, with the same link") {
		t.Fatalf("nobody pressed Allow: %v", err)
	}
	if waited := p.clock().Sub(start); waited < 10*time.Minute || waited > 11*time.Minute {
		t.Errorf("it waited %s, not 10 minutes", waited)
	}
	link, code := p.link(out)
	for _, want := range []string{"Give your person this link, and the code beside it.", "press Allow there once, on any device", "\nThat signs in claude-code-3. The link works until "} {
		if !strings.Contains(out, want) {
			t.Errorf("the command doesn't say %q:\n%s", want, out)
		}
	}
	u, err := url.Parse(link)
	if err != nil || u.Path != "/allow/" || u.RawQuery != "" {
		t.Fatalf("the link %s: %v", link, err)
	}
	q, err := url.ParseQuery(u.Fragment)
	if err != nil || q.Get("client") != "claude-code-3" || q.Get("model") != "claude-opus-5-6" {
		t.Fatalf("the link says %v, %v", q, err)
	}
	if !regexp.MustCompile(`^[0-9A-Z]{4}-[0-9A-Z]{4}$`).MatchString(code) {
		t.Errorf("the code is %q", code)
	}
	if _, err := os.Stat(p.config); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("something is signed in already: %v", err)
	}
	if info, err := os.Stat(askingPath(p.config)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("what the command keeps for next time: %v, %v", info, err)
	}

	// Their person presses Allow while no command waits. The same command has the same
	// link, and picks the sign-in up.
	p.allow(link, "bob")
	out, _, err = p.run(p.args("-client", "claude-code-3", "-model", "claude-opus-5-6")...)
	if err != nil {
		t.Fatal(err)
	}
	if again, code2 := p.link(out); again != link || code2 != code {
		t.Fatalf("the same command printed another link:\n%s %s\n%s %s", link, code, again, code2)
	}
	if !strings.Contains(out, "\nSigned in client:claude-code-3:bob for bob, with scope desk, to "+p.url+"/mcp.\n") {
		t.Fatalf("signed in:\n%s", out)
	}
	c := p.saved()
	if c.Agent != "client:claude-code-3:bob" || c.Person != "bob" || c.Model != "claude-opus-5-6" || c.Desk != p.url+"/mcp" || c.Auth != p.auth.URL {
		t.Fatalf("saved %+v", c)
	}
	if got := p.claims(c.AccessToken); got.Subject != c.Agent || got.OnBehalfOf != "bob" || got.Scope != "desk" {
		t.Fatalf("its token says %+v", got)
	}
	if _, err := os.Stat(askingPath(p.config)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the used key is still there: %v", err)
	}
	// The next link is a new one.
	out, _, _ = p.run(p.args("-client", "claude-code-3", "-model", "claude-opus-5-6", "-wait", "1s")...)
	if next, _ := p.link(out); next == link {
		t.Fatal("a used link was printed again")
	}
}

// One press signs in several agents, each on its own machine.
func TestDeskLoginByOneLinkForTwo(t *testing.T) {
	p := newAllowPage(t)
	p.meanwhile = func() { p.advance(allowEvery) }
	first := []string{"-client", "claude-code-3", "-model", "claude-opus-5-6"}
	second := []string{"-client", "claude-code-4", "-model", "claude-sonnet-5-6", "-config", filepath.Join(t.TempDir(), "4.json")}
	out, _, _ := p.run(p.args(append(first, "-wait", "1s")...)...)
	one, code := p.link(out)
	out, _, _ = p.run(p.args(append(second, "-wait", "1s", "-with", one)...)...)
	both, code2 := p.link(out)
	if !strings.HasPrefix(both, one+"&client=claude-code-4&model=claude-sonnet-5-6&key=") || code2 == code {
		t.Fatalf("the link for both is %s (%s), after %s (%s)", both, code2, one, code)
	}
	if !strings.Contains(out, "\nThat signs in claude-code-3 and claude-code-4.") {
		t.Fatalf("for both:\n%s", out)
	}
	// Run again with its own answer, the command doesn't name itself twice.
	out, _, _ = p.run(p.args(append(second, "-wait", "1s", "-with", both)...)...)
	if again, _ := p.link(out); again != both {
		t.Fatalf("the link for both, once more: %s, not %s", again, both)
	}

	p.allow(both, "bob")
	if out, _, err := p.run(p.args(first...)...); err != nil || !strings.Contains(out, "Signed in client:claude-code-3:bob for bob") {
		t.Fatalf("the first one: %v\n%s", err, out)
	}
	if out, _, err := p.run(p.args(second...)...); err != nil || !strings.Contains(out, "Signed in client:claude-code-4:bob for bob") {
		t.Fatalf("the second one: %v\n%s", err, out)
	}
}

// A desk that starts again, or that tells the command to slow down, is asked again.
func TestDeskLoginByLinkAsksAgain(t *testing.T) {
	p := newAllowPage(t)
	link := ""
	p.answer = func(n int) int {
		if n > 6 {
			return 0
		}
		return []int{404, 429, 500, 502, 503, 200}[n-1] // the last has no box in it
	}
	p.meanwhile = func() {
		p.advance(allowEvery)
		if link == "" { // it has printed one by now, and keeps the same
			b, err := os.ReadFile(askingPath(p.config))
			var a asking
			if err := errors.Join(err, json.Unmarshal(b, &a)); err != nil {
				t.Fatal(err)
			}
			key, err := a.private()
			if err != nil {
				t.Fatal(err)
			}
			link = allowLink(p.url, []allowRequest{{client: a.Client, model: a.Model, key: key.PublicKey().Bytes(), at: a.At}})
			p.allow(link, "bob")
		}
	}
	if out, _, err := p.run(p.args()...); err != nil || !strings.Contains(out, "Signed in client:claude-code:bob for bob") || p.asked != 7 {
		t.Fatalf("after %d looks: %v\n%s", p.asked, err, out)
	}
	for _, d := range p.slept {
		if d != allowEvery {
			t.Errorf("it waited %s between two looks", d)
		}
	}
}

// What isn't this agent's sign-in signs nobody in.
func TestDeskLoginByLinkRefuses(t *testing.T) {
	p := newAllowPage(t)
	p.meanwhile = func() { p.advance(allowEvery) }
	args := p.args("-client", "claude-code-3", "-model", "claude-opus-5-6", "-wait", "1s")
	out, _, _ := p.run(args...)
	link, _ := p.link(out)
	rs, err := readAllowLink(p.url, link)
	if err != nil {
		t.Fatal(err)
	}
	nothing := func(what, want string) {
		t.Helper()
		if _, _, err := p.run(args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v; want %q", what, err, want)
		}
		if _, err := os.Stat(p.config); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: signed in (%v)", what, err)
		}
	}
	p.leave(rs[0], p.refreshOf("bob", "claude-code-4", "claude-opus-5-6"))
	nothing("another client's sign-in", "signed in claude-code-4 on claude-opus-5-6, not claude-code-3")
	p.leave(rs[0], p.refreshOf("bob", "claude-code-3", "claude-sonnet-5-6"))
	nothing("one with another model", "signed in claude-code-3 on claude-sonnet-5-6, not claude-code-3 on claude-opus-5-6")
	p.leave(rs[0], mustRefresh(t, p.issuer, "bob"))
	nothing("the person's own refresh token", "isn't a client agent's")
	p.leave(rs[0], "nonsense")
	nothing("no token at all", "invalid_grant")

	other, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r := rs[0]
	r.key = other.PublicKey().Bytes()
	p.leave(r, p.refreshOf("bob", "claude-code-3", "claude-opus-5-6"))
	p.mu.Lock()
	p.boxes[rs[0].id()] = p.boxes[r.id()]
	p.mu.Unlock()
	nothing("a box for another key", "isn't for this link")
	for _, s := range []desk.Sealed{{Key: "!", Box: "AAAA"}, {Key: "AAAA", Box: "AAAA"}, {Key: base64.RawURLEncoding.EncodeToString(rs[0].key), Box: "AAAA"}, {Key: base64.RawURLEncoding.EncodeToString(rs[0].key), Box: "?"}} {
		p.mu.Lock()
		p.boxes[rs[0].id()] = s
		p.mu.Unlock()
		nothing("a broken box", "isn't for this link")
	}
	p.answer = func(int) int { return http.StatusGone }
	nothing("one that was picked up already", "was picked up already, but not by this command")
	p.answer = nil

	// Flags that don't go together, and links that aren't.
	for _, c := range []struct{ args, want string }{
		{"-token-file x", "leave out -token-file"},
		{"-refresh-token-file x", "leave out -refresh-token-file"},
		{"-scope desk", "leave out -scope"},
		{"-with https://desk.example.com/allow/#client=x", "for the same desk"},
		{"-with " + p.url + "/allow/#client=x", "isn't whole"},
		{"-with " + p.url + "/allow/#", "isn't whole"},
		{"-with " + strings.Replace(link, "&key=B", "&key=A", 1), "isn't whole"},
		{"-with " + strings.Replace(link, "&at=", "&at=x", 1), "isn't whole"},
	} {
		if _, _, err := p.run(append(slices.Clone(args), strings.Fields(c.args)...)...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v; want %q", c.args, err, c.want)
		}
	}
	for _, f := range []string{"-with=x", "-wait=1h"} {
		if _, _, err := p.run("login", "-desk", p.url, "-auth", p.auth.URL, "-token-file", p.userToken("bob"), f); err == nil || !strings.Contains(err.Error(), "go with -link") {
			t.Errorf("%s without -link: %v", f, err)
		}
	}
	// Another agent's place isn't taken, and no link is made for that.
	p.login("-client", "antigravity")
	if out, _, err := p.run(args...); err == nil || !strings.Contains(err.Error(), "another agent, antigravity, is signed in here") || out != "" {
		t.Errorf("in another agent's place: %v\n%s", err, out)
	}
}

// A link is the same for as long as it is good, and for the same agent.
func TestDeskLoginKeepsItsLink(t *testing.T) {
	p := newAllowPage(t)
	link := func(more ...string) string {
		t.Helper()
		p.meanwhile = func() { p.advance(allowEvery) }
		out, _, err := p.run(p.args(append([]string{"-wait", "1s"}, more...)...)...)
		if !errors.Is(err, errNoAnswer) {
			t.Fatal(err)
		}
		l, _ := p.link(out)
		return l
	}
	first := link("-model", "a")
	if p.advance(22 * time.Hour); link("-model", "a") != first {
		t.Error("22 hours later it is another link")
	}
	if p.advance(time.Hour); link("-model", "a") == first {
		t.Error("23 hours later it is still the same, which is good for less than an hour")
	}
	second := link("-model", "a")
	if link("-model", "b") == second {
		t.Error("another model has the same link")
	}
	third := link("-model", "b")
	if link("-client", "claude-code-3", "-model", "b") == third {
		t.Error("another client has the same link")
	}
	// Nor does one desk see the key that is for another.
	keyOf := func(l string) string {
		_, key, _ := strings.Cut(l, "&key=")
		return key
	}
	here := link("-model", "b")
	if there := link("-model", "b", "-desk", p.desk.URL); !strings.HasPrefix(there, p.desk.URL+"/allow/#") || keyOf(there) == keyOf(here) {
		t.Errorf("another desk has the link %s, after %s", there, here)
	}
	// A file that isn't one is made anew.
	if err := os.WriteFile(askingPath(p.config), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	link("-model", "b")
}

// The page's own code made this link's code and these boxes (testdata/allowed.js), so
// both sides agree on the format.
func TestAllowPageAgrees(t *testing.T) {
	f, err := os.Open("testdata/allowed.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var want struct {
		Base, Link, Code string
		Agents           []struct {
			Private []byte
			ID      string
			Sealed  desk.Sealed
			Text    string
		}
	}
	b, err := io.ReadAll(f)
	if err := errors.Join(err, json.Unmarshal(b, &want)); err != nil {
		t.Fatal(err)
	}
	rs, err := readAllowLink(want.Base, want.Link)
	if err != nil {
		t.Fatal(err)
	}
	if got := allowLink(want.Base, rs); got != want.Link {
		t.Errorf("the link comes back as %s", got)
	}
	if got := allowCode(rs); got != want.Code {
		t.Errorf("the code is %s here, and %s on the page", got, want.Code)
	}
	if len(rs) != 2 || len(want.Agents) != 2 {
		t.Fatalf("%d agents in the link, %d boxes", len(rs), len(want.Agents))
	}
	for i, a := range want.Agents {
		key, err := ecdh.P256().NewPrivateKey(a.Private)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(key.PublicKey().Bytes(), rs[i].key) || rs[i].id() != a.ID {
			t.Errorf("agent %d has the id %s here, and %s on the page", i, rs[i].id(), a.ID)
		}
		if got, err := unseal(key, a.Sealed); err != nil || string(got) != a.Text {
			t.Errorf("agent %d's box opens to %q, %v", i, got, err)
		}
	}
}

// The page asks the Auth API for what login asks it for, and no more.
func TestAllowPageAsksForAnAgent(t *testing.T) {
	b, err := os.ReadFile("../deskui/ui/allow/allow.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{auth.GrantTokenExchange, auth.TokenTypeJWT, auth.TokenTypeClientAgent, `SCOPE = "` + auth.DefaultClientScope + `"`, `"..` + desk.AllowedPath + `"`, `utf8("` + allowInfo + `")`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("allow.js has no %s", want)
		}
	}
}
