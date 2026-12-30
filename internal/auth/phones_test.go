package auth_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

const annsPhone = "+4915112345678"

// phones is an environment with phone sign-in whose messages go to a hook.
type phones struct {
	*env
	texts chan auth.PhoneMessage
}

func withPhones(t *testing.T, change func(*auth.PhoneConfig)) *phones {
	p := &phones{env: setup(t), texts: make(chan auth.PhoneMessage, 100)}
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m auth.PhoneMessage
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Error(err)
		}
		p.texts <- m
	}))
	t.Cleanup(hook.Close)
	c := auth.PhoneConfig{Countries: []string{"+49", "+1"}, Hook: hook.URL}
	if change != nil {
		change(&c)
	}
	var err error
	if p.svc.Phones, err = auth.NewPhones(t.Context(), p.svc.Dir, c, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.svc.Phones.Close(5 * time.Second) })
	return p
}

// ask asks for a code and returns its session.
func (p *phones) ask(phone string) string {
	p.t.Helper()
	status, out, _ := p.post("/v1/accounts:sendPhoneCode", "", body("phone", phone))
	session, _ := out["session"].(string)
	if status != 202 || session == "" || out["expiresAt"] == nil || len(out) != 2 {
		p.t.Fatalf("a code for %s: %d %v", phone, status, out)
	}
	return session
}

func (p *phones) text() auth.PhoneMessage {
	p.t.Helper()
	select {
	case m := <-p.texts:
		return m
	case <-time.After(5 * time.Second):
		p.t.Fatal("no message")
		return auth.PhoneMessage{}
	}
}

// quiet sees that no message is on its way.
func (p *phones) quiet(what string) {
	p.t.Helper()
	p.svc.Phones.Close(5 * time.Second)
	if n := len(p.texts); n != 0 {
		p.t.Errorf("%s: %d messages, such as %+v", what, n, <-p.texts)
	}
}

func (p *phones) enter(want int, session, code string) *auth.Token {
	p.t.Helper()
	return p.call("/v1/accounts:signInWithPhone", want, nil, "", body("session", session, "code", code))
}

func (p *phones) refused(session, code string) string {
	p.t.Helper()
	status, out, _ := p.post("/v1/accounts:signInWithPhone", "", body("session", session, "code", code))
	return fmt.Sprint(status, " ", out["error"])
}

// wrong is another code.
func wrong(code string) string { return string('0'+(code[0]-'0'+1)%10) + code[1:] }

// Somebody from Firebase who has nothing but a number keeps their uid.
func TestPhoneSignsInImportedUser(t *testing.T) {
	p := withPhones(t, nil)
	users, rep, err := auth.ParseFirebaseExport(strings.NewReader(`{"users": [
		{"localId": "ann", "phoneNumber": "`+annsPhone+`", "providerUserInfo": [{"providerId": "phone", "rawId": "`+annsPhone+`", "phoneNumber": "`+annsPhone+`"}]},
		{"localId": "bob", "email": "bob@example.com", "providerUserInfo": [{"providerId": "phone", "rawId": "+15550100"}, {"providerId": "password", "rawId": "bob@example.com"}]},
		{"localId": "cat", "phoneNumber": "+15550102", "providerUserInfo": []},
		{"localId": "off", "disabled": true, "providerUserInfo": [{"providerId": "phone", "rawId": "+15550101"}]}]}`), "acme-prod")
	if err != nil || rep.ProvidersSkipped["phone"] != 0 {
		t.Fatal(rep, err)
	}
	if rep, err := p.svc.Dir.Import(t.Context(), users, false, rep, importer); err != nil || len(rep.Created) != 4 {
		t.Fatal(rep, err)
	}
	session := p.ask("+49 (151) 1234-5678")
	m := p.text()
	if m.Phone != annsPhone || len(m.Code) != 6 || !strings.Contains(m.Text, m.Code) || time.Until(m.ExpiresAt) > 5*time.Minute || time.Until(m.ExpiresAt) < 4*time.Minute {
		t.Fatalf("message %+v", m)
	}
	if got := p.refused(session, wrong(m.Code)); got != "400 code_invalid" {
		t.Errorf("a wrong code: %s", got)
	}
	if got := p.refused("another", m.Code); got != "400 code_invalid" {
		t.Errorf("another session: %s", got)
	}
	var provider *auth.ProviderLink
	p.hook = func(_ http.ResponseWriter, r auth.HookRequest) { provider = r.Provider }
	if tok := p.enter(200, session, m.Code); tok.UID != "ann" || provider == nil || provider.Subject != annsPhone {
		t.Errorf("signed in as %s through %+v", tok.UID, provider)
	}
	if got := p.refused(session, m.Code); got != "400 code_invalid" {
		t.Errorf("a second time: %s", got)
	}
	for phone, uid := range map[string]string{"+15550100": "bob", "+15550102": "cat"} { // cat as the Firebase CLI has them
		session = p.ask(phone)
		if tok := p.enter(200, session, p.text().Code); tok.UID != uid {
			t.Errorf("%s signed in as %s", uid, tok.UID)
		}
	}

	// Nobody has the first number, and the second one's user is disabled. The
	// answers are like any other, and no message goes out.
	for _, phone := range []string{"+15550199", "+15550101"} {
		if got := p.refused(p.ask(phone), "000000"); got != "400 code_invalid" {
			t.Errorf("%s: %s", phone, got)
		}
	}
	p.quiet("numbers that let nobody in")
}

// Neither one by one nor all at once does anybody get more than five tries.
func TestPhoneCodeAllowsFewTries(t *testing.T) {
	p := withPhones(t, func(c *auth.PhoneConfig) { c.SignUp = true })
	session := p.ask(annsPhone)
	m := p.text()
	for range 5 {
		if got := p.refused(session, wrong(m.Code)); got != "400 code_invalid" {
			t.Fatal(got)
		}
	}
	if got := p.refused(session, m.Code); got != "400 code_invalid" {
		t.Errorf("the right code after five wrong ones: %s", got)
	}
	session = p.ask(annsPhone)
	m = p.text()
	for i := range 4 {
		if got := p.refused(session, wrong(m.Code)); got != "400 code_invalid" {
			t.Fatal(i, got)
		}
	}
	// One try is left, and the right code comes eight times at once.
	var wg sync.WaitGroup
	got := make([]string, 8)
	for i := range got {
		wg.Go(func() { got[i] = p.refused(session, m.Code) })
	}
	wg.Wait()
	if all := strings.Join(got, ","); strings.Count(all, "200") != 1 || strings.Count(all, "400 code_invalid") != 7 {
		t.Errorf("eight at once: %v", got)
	}
}

func TestPhoneCodeExpires(t *testing.T) {
	p := withPhones(t, func(c *auth.PhoneConfig) { c.SignUp, c.LifetimeMinutes = true, 2 })
	session := p.ask(annsPhone)
	m := p.text()
	p.svc.Issuer.Now = func() time.Time { return m.ExpiresAt }
	if got := p.refused(session, m.Code); got != "400 code_expired" {
		t.Errorf("after two minutes: %s", got)
	}
	p.svc.Issuer.Now = func() time.Time { return m.ExpiresAt.Add(-time.Second) }
	p.enter(200, session, m.Code)
}

func TestPhoneSignUp(t *testing.T) {
	p := withPhones(t, func(c *auth.PhoneConfig) { c.SignUp, c.Text = true, "Acme: {code}, for {minutes} minutes" })
	first, firstCode := p.ask(annsPhone), p.text()
	second, secondCode := p.ask(annsPhone), p.text()
	if firstCode.Text != "Acme: "+firstCode.Code+", for 5 minutes" {
		t.Errorf("message %+v", firstCode)
	}
	// Two codes for one new number make one user, also at once.
	uids := make([]string, 2)
	var wg sync.WaitGroup
	wg.Go(func() { uids[0] = p.enter(200, first, firstCode.Code).UID })
	wg.Go(func() { uids[1] = p.enter(200, second, secondCode.Code).UID })
	wg.Wait()
	if uids[0] == "" || uids[0] != uids[1] {
		t.Fatalf("users %v", uids)
	}
	u, err := p.svc.Dir.Get(t.Context(), uids[0])
	if err != nil || u.Anonymous || len(u.Providers) != 1 || u.Providers[0] != (auth.ProviderLink{Issuer: "phone", Subject: annsPhone}) {
		t.Errorf("user %+v, %v", u, err)
	}
	p.hook = func(w http.ResponseWriter, _ auth.HookRequest) { w.WriteHeader(http.StatusForbidden) }
	other := p.ask("+15550100")
	if got := p.refused(other, p.text().Code); got != "403 access_denied" {
		t.Errorf("a hook that refuses: %s", got)
	}
	// Whose number was taken off their account isn't somebody new.
	p.hook = nil
	if err := p.svc.Dir.Unlink(t.Context(), u.UID, u.Providers[0], event.Origin{AuthType: event.AuthSystem, AuthID: "test"}); err != nil {
		t.Fatal(err)
	}
	p.ask(annsPhone)
	p.quiet("a number that was taken off")
}

func TestPhoneLimits(t *testing.T) {
	p := withPhones(t, func(c *auth.PhoneConfig) { c.SignUp, c.PerNumberAnHour, c.PerCallerAnHour, c.PerDay = true, 2, 4, 6 })
	ask := func(phone, from string) string {
		t.Helper()
		status, out, h := p.post("/v1/accounts:sendPhoneCode", "", body("phone", phone), "X-Forwarded-For", "9.9.9.9, "+from)
		if status == 202 {
			p.text()
			return "202"
		}
		if status == 429 && h.Get("Retry-After") == "" {
			t.Error("no Retry-After")
		}
		return fmt.Sprint(status, " ", out["error"])
	}
	for _, c := range []struct{ what, phone, from, want string }{
		{"no number", "ann", "1.1.1.1", "400 invalid_request"},
		{"without a country", "015112345678", "1.1.1.1", "400 invalid_request"},
		{"too long", "+4915112345678901", "1.1.1.1", "400 invalid_request"},
		{"another country", "+88213300", "1.1.1.1", "400 invalid_request"},
		{"a number", annsPhone, "1.1.1.1", "202"},
		{"again", annsPhone, "2.2.2.2", "202"},
		{"a third time", "+49 151 12345678", "3.3.3.3", "429 too_many_requests"},
		{"a caller's second", "+15550001", "1.1.1.1", "202"},
		{"a caller's third", "+15550002", "1.1.1.1", "202"},
		{"a caller's fourth", "+15550003", "1.1.1.1", "202"},
		{"a caller's fifth", "+15550004", "1.1.1.1", "429 too_many_requests"},
		{"the day's sixth", "+15550005", "4.4.4.4", "202"},
		{"the day's seventh", "+15550006", "5.5.5.5", "429 too_many_requests"},
	} {
		if got := ask(c.phone, c.from); got != c.want {
			t.Errorf("%s: %s, want %s", c.what, got, c.want)
		}
	}
	// Another replica knows the day's count too.
	again, err := auth.NewPhones(t.Context(), p.svc.Dir, p.svc.Phones.Config, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { again.Close(time.Second) })
	old := p.svc.Phones
	p.svc.Phones = again
	if got := ask("+15550007", "6.6.6.6"); got != "429 too_many_requests" {
		t.Errorf("on another replica: %s", got)
	}
	p.svc.Issuer.Now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	if got := ask("+15550007", "6.6.6.6"); got != "202" {
		t.Errorf("the next day: %s", got)
	}
	old.Close(time.Second)
}

// The stream has nothing with which its readers could sign in, and forgets
// the number once the code is used.
func TestPhoneCodesAreHashed(t *testing.T) {
	p := withPhones(t, func(c *auth.PhoneConfig) { c.SignUp = true })
	session := p.ask(annsPhone)
	m := p.text()
	stored := func() (all string) {
		s, err := p.js.Stream(t.Context(), "FB_ACME_DEV_AUTHCODES")
		if err != nil {
			t.Fatal(err)
		}
		info, err := s.Info(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
			if m, err := s.GetMsg(t.Context(), seq); err == nil {
				all += m.Subject + " " + string(m.Data) + "\n"
			}
		}
		return all
	}
	// A hash of the code alone could be reversed by trying them all.
	alone := fmt.Sprintf("%x", sha256.Sum256([]byte(m.Code)))
	if all := stored(); strings.Contains(all, alone) || strings.Contains(all, session) || strings.Contains(all, `"`+m.Code) || !strings.Contains(all, annsPhone) {
		t.Errorf("stored: %s", all)
	}
	p.enter(200, session, m.Code)
	if all := stored(); strings.Contains(all, annsPhone) || !strings.Contains(all, `{"sent":1}`) {
		t.Errorf("stored after the sign-in: %s", all)
	}
}

func TestPhoneConfig(t *testing.T) {
	e := setup(t)
	if status, out, _ := e.post("/v1/accounts:sendPhoneCode", "", body("phone", annsPhone)); status != 404 || out["error"] != "not_offered" {
		t.Errorf("without phones: %d %v", status, out)
	}
	if status, out, _ := e.post("/v1/accounts:signInWithPhone", "", body("session", "a", "code", "1")); status != 404 || out["error"] != "not_offered" {
		t.Errorf("without phones: %d %v", status, out)
	}
	for in, ok := range map[string]bool{
		`{"countries": ["+49"], "hook": "https://sms.example.com/send"}`:              true,
		`{"countries": ["+49", "+1"], "log": true}`:                                   true,
		`{"hook": "https://sms.example.com/send"}`:                                    false,
		`{"countries": ["49"], "log": true}`:                                          false,
		`{"countries": ["+"], "log": true}`:                                           false,
		`{"countries": ["+49"]}`:                                                      false,
		`{"countries": ["+49"], "log": true, "hook": "https://sms.example.com/send"}`: false,
		`{"countries": ["+49"], "hook": "sms.example.com"}`:                           false,
		`{"countries": ["+49"], "log": true, "text": "Hello"}`:                        false,
		`{"countries": ["+49"], "log": true, "lifetimeMinutes": 60}`:                  false,
		`{"countries": ["+49"], "log": true, "perDay": -1}`:                           false,
	} {
		f := filepath.Join(t.TempDir(), "auth.json")
		if err := os.WriteFile(f, []byte(`{"phones": `+in+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := auth.LoadConfig(f); (err == nil) != ok {
			t.Errorf("%s: %v", in, err)
		}
	}
}
