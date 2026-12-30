package auth_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

const appPage = "https://app.example.com/finish"

// links is an environment with email links whose mails go to a hook.
type links struct {
	*env
	server string // the token of a workload that may make links
	mails  chan auth.LinkMail
}

func withLinks(t *testing.T, change func(*auth.EmailLinkConfig)) *links {
	e := setup(t)
	const sa = "system:serviceaccount:flyers:mailer"
	e.svc.Config.Workloads = append(e.svc.Config.Workloads, auth.Workload{Name: "mailer", Workload: sa, Roles: []string{auth.LinkMinterRole}})
	l := &links{env: e, server: e.workload(sa), mails: make(chan auth.LinkMail, 100)}
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m auth.LinkMail
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Error(err)
		}
		l.mails <- m
	}))
	t.Cleanup(hook.Close)
	c := auth.EmailLinkConfig{ReturnURLs: []string{appPage}, Mail: &auth.MailConfig{Hook: hook.URL}}
	if change != nil {
		change(&c)
	}
	var err error
	if e.svc.EmailLinks, err = auth.NewEmailLinks(t.Context(), e.svc.Dir, c, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.svc.EmailLinks.Close(5 * time.Second) })
	return l
}

func body(kv ...string) string {
	m := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// post is a request whose answer isn't a token.
func (e *env) post(path, bearer, body string, header ...string) (int, map[string]any, http.Header) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.api.URL+path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, resp.Header
}

func (l *links) link(email string) string {
	l.t.Helper()
	status, out, _ := l.post("/v1/accounts:createSignInLink", l.server, body("email", email, "returnUrl", appPage))
	if status != 200 {
		l.t.Fatalf("a link for %s: %d %v", email, status, out)
	}
	return code(l.t, out["link"].(string))
}

func code(t *testing.T, link string) string {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil || u.Query().Get("mode") != "signIn" || u.Query().Get("oobCode") == "" {
		t.Fatalf("link %q: %v", link, err)
	}
	return u.Query().Get("oobCode")
}

func (l *links) open(want int, email, code string) *auth.Token {
	l.t.Helper()
	return l.call("/v1/accounts:signInWithEmailLink", want, nil, "", body("email", email, "code", code))
}

// refused is the error of a link that doesn't work.
func (l *links) refused(email, code string) string {
	l.t.Helper()
	status, out, _ := l.post("/v1/accounts:signInWithEmailLink", "", body("email", email, "code", code))
	if status == 200 {
		l.t.Fatalf("the link of %s works: %v", email, out)
	}
	return fmt.Sprint(status, " ", out["error"])
}

func (e *env) user(u auth.User) *auth.User {
	e.t.Helper()
	u.UID, u.CreatedAt = event.NewID(), time.Now().UTC()
	if err := e.svc.Dir.Create(e.t.Context(), &u, event.Origin{AuthType: event.AuthSystem, AuthID: "test"}); err != nil {
		e.t.Fatal(err)
	}
	return &u
}

func (l *links) stored(uid string) *auth.User {
	l.t.Helper()
	u, err := l.svc.Dir.Get(l.t.Context(), uid)
	if err != nil {
		l.t.Fatal(err)
	}
	return u
}

func TestEmailLinkSignsInOnce(t *testing.T) {
	l := withLinks(t, nil)
	ann := l.user(auth.User{Email: "Ann@example.com", Roles: []string{"editor"}})
	l.user(auth.User{Email: "bob@example.com"})
	c := l.link("ann@example.com")
	if got := l.refused("bob@example.com", c); got != "400 link_invalid" {
		t.Errorf("with somebody else's address: %s", got)
	}
	tok := l.open(200, "ANN@example.com", c)
	if tok.UID != ann.UID || tok.RefreshToken == "" {
		t.Errorf("signed in as %+v, want %s", tok, ann.UID)
	}
	if p := principal(t, tok.AccessToken); p.ID != ann.UID || len(p.Roles) != 1 {
		t.Errorf("principal %+v", p)
	}
	if u := l.stored(ann.UID); !u.EmailVerified {
		t.Errorf("the address isn't verified: %+v", u)
	}
	if got := l.refused("ann@example.com", c); got != "400 link_used" {
		t.Errorf("a second time: %s", got)
	}
	if got := l.refused("ann@example.com", "made-up"); got != "400 link_invalid" {
		t.Errorf("a made-up code: %s", got)
	}

	// Of many at once, one gets in.
	c = l.link("ann@example.com")
	var wg sync.WaitGroup
	answers := make(chan int, 8)
	for range 8 {
		wg.Go(func() {
			status, _, _ := l.post("/v1/accounts:signInWithEmailLink", "", body("email", "ann@example.com", "code", c))
			answers <- status
		})
	}
	wg.Wait()
	close(answers)
	in := 0
	for s := range answers {
		if s == 200 {
			in++
		}
	}
	if in != 1 {
		t.Errorf("%d of 8 got in with one link", in)
	}
}

func TestEmailLinkExpires(t *testing.T) {
	l := withLinks(t, func(c *auth.EmailLinkConfig) { c.LifetimeMinutes = 10 })
	l.user(auth.User{Email: "ann@example.com"})
	status, out, _ := l.post("/v1/accounts:createSignInLink", l.server, body("email", "ann@example.com", "returnUrl", appPage))
	exp, err := time.Parse(time.RFC3339, fmt.Sprint(out["expiresAt"]))
	if status != 200 || err != nil || time.Until(exp) < 9*time.Minute || time.Until(exp) > 10*time.Minute {
		t.Fatalf("%d %v, %v", status, out, err)
	}
	c := code(t, out["link"].(string))
	l.svc.Issuer.Now = func() time.Time { return exp }
	if got := l.refused("ann@example.com", c); got != "400 link_expired" {
		t.Errorf("after its time: %s", got)
	}
	l.svc.Issuer.Now = func() time.Time { return exp.Add(-time.Second) }
	l.open(200, "ann@example.com", c)
}

func TestEmailLinkSignUp(t *testing.T) {
	l := withLinks(t, func(c *auth.EmailLinkConfig) { c.SignUp = true })
	var mu sync.Mutex
	var hooks []string
	l.hook = func(w http.ResponseWriter, req auth.HookRequest) {
		mu.Lock()
		hooks = append(hooks, req.Hook)
		mu.Unlock()
		if req.User.Email == "eve@example.com" {
			w.WriteHeader(http.StatusForbidden)
		} else if req.Hook == auth.BeforeUserCreated {
			_, _ = io.WriteString(w, `{"roles": ["reader"]}`)
		}
	}
	c1, c2 := l.link("new@example.com"), l.link("New@example.com")
	uids := make([]string, 2)
	var wg sync.WaitGroup
	for i, c := range []string{c1, c2} {
		wg.Go(func() { uids[i] = l.open(200, "new@example.com", c).UID })
	}
	wg.Wait()
	if uids[0] == "" || uids[0] != uids[1] {
		t.Errorf("two links opened at once made users %q", uids)
	}
	if u := l.stored(uids[0]); !u.EmailVerified || !strings.EqualFold(u.Email, "new@example.com") || len(u.Roles) != 1 {
		t.Errorf("the new user is %+v", u)
	}
	if len(hooks) < 3 {
		t.Errorf("hooks that ran: %q", hooks)
	}
	if got := l.open(200, "new@example.com", l.link("new@example.com")); got.UID != uids[0] {
		t.Errorf("later signed in as %s, want %s", got.UID, uids[0])
	}
	if got := l.refused("eve@example.com", l.link("eve@example.com")); got != "403 access_denied" {
		t.Errorf("whom a hook refuses: %s", got)
	}
}

func TestEmailLinkRefusals(t *testing.T) {
	l := withLinks(t, nil)
	off := l.user(auth.User{Email: "off@example.com"})
	c := l.link("off@example.com")
	if _, err := l.svc.Dir.SetDisabled(t.Context(), off.UID, true, event.Origin{AuthType: event.AuthSystem, AuthID: "test"}); err != nil {
		t.Fatal(err)
	}
	if got := l.refused("off@example.com", c); got != "403 access_denied" {
		t.Errorf("a disabled user: %s", got)
	}
	l.user(auth.User{Email: "two@example.com"})
	l.user(auth.User{Email: "two@example.com"})
	l.user(auth.User{Email: "ann@example.com"})
	person := l.call("/v1/accounts:signInAnonymously", 200, nil, "", "").AccessToken
	publisher := l.workload(sa3)
	for name, tc := range map[string]struct {
		bearer, email, to string
		want              string
	}{
		"nobody has it":          {l.server, "nobody@example.com", appPage, "404 not_found"},
		"two have it":            {l.server, "two@example.com", appPage, "403 access_denied"},
		"disabled":               {l.server, "off@example.com", appPage, "403 access_denied"},
		"no token":               {"", "ann@example.com", appPage, "401 invalid_grant"},
		"a person":               {person, "ann@example.com", appPage, "403 access_denied"},
		"another workload":       {publisher, "ann@example.com", appPage, "403 access_denied"},
		"not an address":         {l.server, "ann", appPage, "400 invalid_request"},
		"two addresses":          {l.server, "ann@example.com, eve@example.com", appPage, "400 invalid_request"},
		"a header in it":         {l.server, "ann@example.com\r\nBcc: eve@example.com", appPage, "400 invalid_request"},
		"another site":           {l.server, "ann@example.com", "https://evil.example.com/finish", "400 invalid_request"},
		"a longer name":          {l.server, "ann@example.com", appPage + "-evil", "400 invalid_request"},
		"a way out of the path":  {l.server, "ann@example.com", appPage + "/../evil", "400 invalid_request"},
		"an encoded way out":     {l.server, "ann@example.com", appPage + "/%2e%2e/evil", "400 invalid_request"},
		"an encoded slash":       {l.server, "ann@example.com", appPage + "/..%2fevil", "400 invalid_request"},
		"without https":          {l.server, "ann@example.com", "http://app.example.com/finish", "400 invalid_request"},
		"a name before the host": {l.server, "ann@example.com", "https://app.example.com@evil.example.com/finish", "400 invalid_request"},
		"another port":           {l.server, "ann@example.com", "https://app.example.com:8443/finish", "400 invalid_request"},
	} {
		status, out, _ := l.post("/v1/accounts:createSignInLink", tc.bearer, body("email", tc.email, "returnUrl", tc.to))
		if got := fmt.Sprint(status, " ", out["error"]); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
	status, out, _ := l.post("/v1/accounts:createSignInLink", l.workload(sa4), body("email", "ann@example.com", "returnUrl", appPage+"/a?x=1&mode=y#z"))
	if u, _ := url.Parse(fmt.Sprint(out["link"])); status != 200 || u.Path != "/finish/a" || u.Query().Get("x") != "1" || u.Query().Get("mode") != "signIn" || u.Fragment != "z" {
		t.Errorf("an admin's link to a page below: %d %v", status, out)
	}
}

// An address that was only claimed so far can be somebody else's trap: they
// make an account with it and wait until its owner comes.
func TestEmailLinkEndsOtherWaysIn(t *testing.T) {
	l := withLinks(t, nil)
	trap := map[string]any{"email": "ann@example.com", "email_verified": false}
	first := l.signIn(200, l.idp.token(t, "eve", "flyerbase-app", trap))
	fb := l.signIn(200, l.fb.token(t, "fb-1", "acme-firebase", map[string]any{"email": "cat@example.com"}))

	tok := l.open(200, "ann@example.com", l.link("ann@example.com"))
	if tok.UID != first.UID {
		t.Fatalf("signed in as %s, want %s", tok.UID, first.UID)
	}
	form := url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {first.RefreshToken}}
	l.call("/v1/token", 401, form, "", "")
	l.signIn(403, l.idp.token(t, "eve", "flyerbase-app", trap))
	l.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {tok.RefreshToken}}, "", "")

	// The owner can have it back, and nobody else.
	other := l.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	idToken, _ := json.Marshal(map[string]string{"idToken": l.idp.token(t, "eve", "flyerbase-app", trap)})
	l.call("/v1/accounts:link", 409, nil, other.AccessToken, string(idToken))
	l.call("/v1/accounts:link", 200, nil, tok.AccessToken, string(idToken))
	if again := l.signIn(200, l.idp.token(t, "eve", "flyerbase-app", trap)); again.UID != tok.UID {
		t.Errorf("after linking again signed in as %s, want %s", again.UID, tok.UID)
	}

	// Services that take Firebase's tokens themselves refuse the identity too.
	r := &auth.LinkResolver{Dir: l.svc.Dir}
	if uid, err := r.Resolve(t.Context(), l.fb.srv.URL, "fb-1"); err != nil || uid != fb.UID {
		t.Fatalf("resolved to %q, %v", uid, err)
	}
	l.open(200, "cat@example.com", l.link("cat@example.com"))
	if uid, err := (&auth.LinkResolver{Dir: l.svc.Dir}).Resolve(t.Context(), l.fb.srv.URL, "fb-1"); err == nil {
		t.Errorf("Firebase's token still counts as %q", uid)
	}

	// Somebody known to own the address keeps their other ways in.
	sure := map[string]any{"email": "dan@example.com", "email_verified": true}
	dan := l.signIn(200, l.idp.token(t, "dan", "flyerbase-app", sure))
	l.user(auth.User{Email: "dan@example.com"}) // a trap that comes too late
	if got := l.open(200, "dan@example.com", l.link("dan@example.com")); got.UID != dan.UID {
		t.Errorf("signed in as %s, want %s", got.UID, dan.UID)
	}
	if got := l.signIn(200, l.idp.token(t, "dan", "flyerbase-app", sure)); got.UID != dan.UID {
		t.Errorf("through the provider signed in as %s, want %s", got.UID, dan.UID)
	}
}

func TestSendSignInLink(t *testing.T) {
	l := withLinks(t, func(c *auth.EmailLinkConfig) { c.PerAddressAnHour, c.PerCallerAnHour = 2, 5 })
	ann := l.user(auth.User{Email: "ann@example.com"})
	send := func(email, from string) (int, map[string]any, http.Header) {
		return l.post("/v1/accounts:sendSignInLink", "", body("email", email, "returnUrl", appPage), "X-Forwarded-For", "9.9.9.9, "+from)
	}
	for _, email := range []string{"nobody@example.com", "ann@example.com"} {
		if status, out, _ := send(email, "192.0.2.1"); status != 202 || len(out) != 0 {
			t.Errorf("%s: %d %v", email, status, out)
		}
	}
	m := <-l.mails
	if m.Email != "ann@example.com" || m.Kind != "signIn" || time.Until(m.ExpiresAt) < 59*time.Minute {
		t.Errorf("mail %+v", m)
	}
	if tok := l.open(200, "ann@example.com", code(t, m.Link)); tok.UID != ann.UID {
		t.Errorf("signed in as %s, want %s", tok.UID, ann.UID)
	}
	// Per address, whoever asks and whether or not anybody has it.
	for _, email := range []string{"Nobody@example.com", "Ann@example.com"} {
		if status, _, _ := send(email, "192.0.2.2"); status != 202 {
			t.Errorf("%s, the second time: %d", email, status)
		}
		status, out, h := send(email, "192.0.2.3")
		if status != 429 || out["error"] != "too_many_requests" || h.Get("Retry-After") == "" {
			t.Errorf("%s, the third time: %d %v", email, status, out)
		}
	}
	// Per caller: 192.0.2.1 has asked twice.
	for i, want := range []int{202, 202, 202, 429} {
		if status, out, _ := send(fmt.Sprintf("p%d@example.com", i), "192.0.2.1"); status != want {
			t.Errorf("request %d: %d %v, want %d", i, status, out, want)
		}
	}
	if status, _, _ := send("q@example.com", "192.0.2.4"); status != 202 {
		t.Errorf("another caller: %d", status)
	}
	l.svc.EmailLinks.Close(5 * time.Second)
	if n := len(l.mails); n != 1 { // Ann's second
		t.Errorf("%d more mails, want 1", n)
	}
	if status, _, _ := send("ann2@example.com", "192.0.2.5"); status != 429 {
		t.Errorf("while the service ends: %d", status)
	}
}

func TestEmailLinksAreOffWithoutConfig(t *testing.T) {
	e := setup(t)
	page := body("email", "ann@example.com", "returnUrl", appPage)
	for path, b := range map[string]string{
		"sendSignInLink": page, "createSignInLink": page, "signInWithEmailLink": body("email", "ann@example.com", "code", "x"),
		"sendPasswordResetLink": page, "createPasswordResetLink": page, "resetPassword": body("code", "x", "newPassword", "long-enough"),
	} {
		if status, out, _ := e.post("/v1/accounts:"+path, e.workload(sa4), b); status != 404 || out["error"] != "not_offered" {
			t.Errorf("%s: %d %v", path, status, out)
		}
	}
}

func TestEmailLinkConfig(t *testing.T) {
	smtp := `"mail": {"smtp": {"addr": "mail.example.com:587", "from": "App <app@example.com>"%s}%s}`
	for name, tc := range map[string]struct{ conf, want string }{
		"fine":                  {`"returnUrls": ["https://app.example.com", "http://localhost:5173/"], ` + fmt.Sprintf(smtp, "", ""), ""},
		"for servers only":      {`"returnUrls": ["https://app.example.com"]`, ""},
		"no page":               {`"signUp": true`, "returnUrls is empty"},
		"a page without https":  {`"returnUrls": ["http://app.example.com"]`, "return URL"},
		"a page with a query":   {`"returnUrls": ["https://app.example.com/?a=b"]`, "return URL"},
		"too long":              {`"returnUrls": ["https://app.example.com"], "lifetimeMinutes": 1441`, "lifetimeMinutes"},
		"no way to send":        {`"returnUrls": ["https://app.example.com"], "mail": {}`, "either smtp or hook"},
		"a text without a link": {`"returnUrls": ["https://app.example.com"], ` + fmt.Sprintf(smtp, "", `, "text": "hi"`), "no {link}"},
		"a password in the clear": {`"returnUrls": ["https://app.example.com"], ` +
			fmt.Sprintf(smtp, `, "tls": "none", "username": "u", "passwordFile": "/p"`, ""), "in the clear"},
		"half a sign-in": {`"returnUrls": ["https://app.example.com"], ` + fmt.Sprintf(smtp, `, "username": "u"`, ""), "go together"},
	} {
		p := filepath.Join(t.TempDir(), "c.json")
		if err := os.WriteFile(p, []byte(`{"emailLinks": {`+tc.conf+`}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := auth.LoadConfig(p)
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// mailServer is an SMTP server that offers STARTTLS and wants a sign-in.
type mailServer struct {
	addr  string
	roots *x509.CertPool
	got   chan string // the commands of each mail, then the mail
}

func newMailServer(t *testing.T, starttls bool) *mailServer {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "mail"}, NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	s := &mailServer{roots: x509.NewCertPool(), got: make(chan string, 10)}
	s.roots.AddCert(cert)
	conf := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	s.addr = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c, conf, starttls)
		}
	}()
	return s
}

func (s *mailServer) serve(c net.Conn, conf *tls.Config, starttls bool) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	say := func(line string) { _, _ = io.WriteString(c, line+"\r\n") }
	say("220 mail ESMTP")
	var log strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		verb := strings.ToUpper(strings.Fields(line + " x")[0])
		if verb != "EHLO" && verb != "QUIT" {
			log.WriteString(line)
		}
		switch {
		case verb == "EHLO" && starttls:
			say("250-mail\r\n250-AUTH PLAIN\r\n250 STARTTLS")
		case verb == "EHLO":
			say("250-mail\r\n250 AUTH PLAIN")
		case verb == "STARTTLS":
			say("220 go")
			c = tls.Server(c, conf)
			r = bufio.NewReader(c)
		case verb == "AUTH":
			say("235 in")
		case verb == "DATA":
			say("354 go")
			b, _ := textproto.NewReader(r).ReadDotBytes()
			s.got <- log.String() + "\n" + string(b)
			say("250 taken")
		case verb == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func TestMailOverSMTP(t *testing.T) {
	srv := newMailServer(t, true)
	pw := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pw, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := auth.NewMailer(auth.MailConfig{
		SMTP:    &auth.SMTPConfig{Addr: srv.addr, Username: "app", PasswordFile: pw, From: "Müller's App <noreply@app.example.com>"},
		Subject: "Anmelden bei Müller", Text: "Hallo,\n{link}\ngut für {minutes} Minuten",
	})
	if err != nil {
		t.Fatal(err)
	}
	link := appPage + "?mode=signIn&oobCode=" + strings.Repeat("x", 100)
	send := func() error {
		return m.Send(context.Background(), auth.LinkMail{Kind: "signIn", Email: "ann@example.com", Link: link, ExpiresAt: time.Now().Add(time.Hour)})
	}
	if err := send(); err == nil {
		t.Error("sent to a server whose certificate nobody vouches for")
	}
	m.TLS = &tls.Config{RootCAs: srv.roots}
	if err := send(); err != nil {
		t.Fatal(err)
	}
	commands, raw, _ := strings.Cut(<-srv.got, "\n\n")
	for _, want := range []string{"STARTTLS", "AUTH PLAIN AGFwcABzM2NyZXQ=", "MAIL FROM:<noreply@app.example.com>", "RCPT TO:<ann@example.com>"} {
		if !strings.Contains(commands, want) {
			t.Errorf("no %q in %q", want, commands)
		}
	}
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("%v in %q", err, raw)
	}
	text, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil || !strings.Contains(string(text), link) || !strings.Contains(string(text), "gut für 60 Minuten") {
		t.Errorf("text %q, %v", text, err)
	}
	subj, _ := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	from, _ := msg.Header.AddressList("From")
	if subj != "Anmelden bei Müller" || len(from) != 1 || from[0].Name != "Müller's App" || msg.Header.Get("To") != "<ann@example.com>" {
		t.Errorf("header %v", msg.Header)
	}

	// Never in the clear because the server says that it has no TLS.
	plain := newMailServer(t, false)
	m, err = auth.NewMailer(auth.MailConfig{SMTP: &auth.SMTPConfig{Addr: plain.addr, From: "a@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := send(); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Errorf("without STARTTLS: %v", err)
	}
}

// withPasswordsAndLinks has a mail hook too.
func withPasswordsAndLinks(t *testing.T) (*env, *keycloak, chan auth.LinkMail) {
	e, k := withPasswords(t, 100)
	mails := make(chan auth.LinkMail, 10)
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m auth.LinkMail
		_ = json.NewDecoder(r.Body).Decode(&m)
		mails <- m
	}))
	t.Cleanup(hook.Close)
	var err error
	if e.svc.EmailLinks, err = auth.NewEmailLinks(t.Context(), e.svc.Dir, auth.EmailLinkConfig{
		ReturnURLs: []string{appPage}, Mail: &auth.MailConfig{Hook: hook.URL}}, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.svc.EmailLinks.Close(time.Second) })
	return e, k, mails
}

// trap is an account that somebody made in the realm with an address of
// somebody else.
func (e *env) trap(k *keycloak, email, password string) *auth.User {
	e.t.Helper()
	u := e.user(auth.User{Email: email})
	k.call("POST", "/"+k.realm+"/users", map[string]any{"username": email, "email": email, "enabled": true,
		"credentials": []map[string]any{{"type": "password", "value": password}}}, nil)
	if _, err := e.svc.Dir.Link(e.t.Context(), u.UID, auth.ProviderLink{Issuer: k.issuer(), Subject: k.user(email)["id"].(string)},
		"", event.Origin{AuthType: event.AuthSystem, AuthID: "test"}); err != nil {
		e.t.Fatal(err)
	}
	return u
}

func TestKeycloakResetPassword(t *testing.T) {
	e, k, mails := withPasswordsAndLinks(t)
	old := e.password(200, "ann@example.com", knownPassword)
	send := func(email string) {
		t.Helper()
		if status, out, _ := e.post("/v1/accounts:sendPasswordResetLink", "", body("email", email, "returnUrl", appPage)); status != 202 {
			t.Fatalf("%s: %d %v", email, status, out)
		}
	}
	reset := func(code, password string) string {
		t.Helper()
		status, out, _ := e.post("/v1/accounts:resetPassword", "", body("code", code, "newPassword", password))
		if status == 200 {
			return fmt.Sprint(status, " ", out["email"])
		}
		return fmt.Sprint(status, " ", out["error"])
	}
	e.user(auth.User{Email: "google-only@example.com", EmailVerified: true})
	send("nobody@example.com")
	send("google-only@example.com")
	send("ann@example.com")
	m := <-mails
	u, _ := url.Parse(m.Link)
	c := u.Query().Get("oobCode")
	if m.Email != "ann@example.com" || m.Kind != "resetPassword" || u.Query().Get("mode") != "resetPassword" || c == "" {
		t.Fatalf("mail %+v", m)
	}
	if got, _, _ := e.post("/v1/accounts:signInWithEmailLink", "", body("email", "ann@example.com", "code", c)); got != 400 {
		t.Errorf("signing in with a link for a new password: %d", got)
	}
	// Refused here, and by the realm's own rules: the link stays good.
	k.call("PUT", "/"+k.realm, map[string]any{"passwordPolicy": "length(10)"}, nil)
	for _, short := range []string{"short", "8letters"} {
		if got := reset(c, short); got != "400 weak_password" {
			t.Errorf("%s: %s", short, got)
		}
	}
	if got := reset(c, "a-long-new-one"); got != "200 ann@example.com" {
		t.Fatalf("reset: %s", got)
	}
	if got := reset(c, "another-new-one"); got != "400 link_used" {
		t.Errorf("a second time: %s", got)
	}
	e.password(401, "ann@example.com", knownPassword)
	e.call("/v1/token", 401, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {old.RefreshToken}}, "", "")
	if tok := e.password(200, "ann@example.com", "a-long-new-one"); tok.UID != old.UID {
		t.Errorf("signed in as %s, want %s", tok.UID, old.UID)
	}

	// A server's link, and an account that wasn't verified.
	eve := e.trap(k, "eve@example.com", "the-long-trap")
	other := auth.ProviderLink{Issuer: "https://other.example.com", Subject: "trap"}
	if _, err := e.svc.Dir.Link(t.Context(), eve.UID, other, "", event.Origin{AuthType: event.AuthSystem, AuthID: "test"}); err != nil {
		t.Fatal(err)
	}
	first := e.password(200, "eve@example.com", "the-long-trap")
	status, out, _ := e.post("/v1/accounts:createPasswordResetLink", e.workload(sa4), body("email", "eve@example.com", "returnUrl", appPage))
	u, _ = url.Parse(fmt.Sprint(out["link"]))
	if got := reset(u.Query().Get("oobCode"), "a-long-new-one"); status != 200 || got != "200 eve@example.com" {
		t.Fatalf("%d %v: %s", status, out, got)
	}
	e.password(401, "eve@example.com", "the-long-trap")
	e.call("/v1/token", 401, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {first.RefreshToken}}, "", "")
	if tok := e.password(200, "eve@example.com", "a-long-new-one"); tok.UID != eve.UID {
		t.Errorf("signed in as %s, want %s", tok.UID, eve.UID)
	}
	if got, err := e.svc.Dir.Get(t.Context(), eve.UID); err != nil || !got.EmailVerified || slices.Contains(got.Providers, other) {
		t.Errorf("the address isn't verified, or the other way in still works: %+v, %v", got, err)
	}
	for email, want := range map[string]string{"nobody@example.com": "404 not_found", "google-only@example.com": "400 invalid_request"} {
		status, out, _ := e.post("/v1/accounts:createPasswordResetLink", e.workload(sa4), body("email", email, "returnUrl", appPage))
		if got := fmt.Sprint(status, " ", out["error"]); got != want {
			t.Errorf("a server's link for %s: %s, want %s", email, got, want)
		}
	}
	e.svc.EmailLinks.Close(time.Second)
	if len(mails) != 0 {
		t.Errorf("a mail to somebody without a password: %+v", <-mails)
	}
}

// Whoever made an account in the realm with somebody else's address loses the
// password once the address's owner opens a link. The account stays, for a new
// password.
func TestKeycloakEmailLinkEndsPassword(t *testing.T) {
	e, k, _ := withPasswordsAndLinks(t)
	eve := e.trap(k, "eve@example.com", "the-trap")
	if tok := e.password(200, "eve@example.com", "the-trap"); tok.UID != eve.UID {
		t.Fatalf("signed in as %s", tok.UID)
	}
	open := func(email string) *auth.Token {
		t.Helper()
		_, out, _ := e.post("/v1/accounts:createSignInLink", e.workload(sa4), body("email", email, "returnUrl", appPage))
		return e.call("/v1/accounts:signInWithEmailLink", 200, nil, "", body("email", email, "code", code(t, out["link"].(string))))
	}
	open("eve@example.com")
	e.password(401, "eve@example.com", "the-trap")
	e.call("/v1/accounts:setPassword", 200, nil, e.workload(sa4), body("uid", eve.UID, "password", "a-new-one"))
	if tok := e.password(200, "eve@example.com", "a-new-one"); tok.UID != eve.UID {
		t.Errorf("signed in as %s, want %s", tok.UID, eve.UID)
	}
	// Ann's address is verified, so her password stays.
	open("ann@example.com")
	if tok := e.password(200, "ann@example.com", knownPassword); tok.UID != "Uid1" {
		t.Errorf("signed in as %s", tok.UID)
	}
}
