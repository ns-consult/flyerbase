package desk

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/messaging"
)

// browser is one that takes alerts, as its push service sees it.
type browser struct {
	key      *ecdh.PrivateKey
	auth     []byte
	endpoint string
}

func newBrowser(t *testing.T, endpoint string) browser {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b := browser{key: key, auth: make([]byte, 16), endpoint: endpoint}
	_, _ = rand.Read(b.auth)
	return b
}

func (b browser) subscription() string {
	return fmt.Sprintf(`{"endpoint":%q,"expirationTime":null,"keys":{"p256dh":%q,"auth":%q}}`, b.endpoint,
		base64.RawURLEncoding.EncodeToString(b.key.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(b.auth))
}

// pushes stands in for the push services: it opens what the desk sends to its browsers.
type pushes struct {
	t        *testing.T
	browsers []browser

	mu      sync.Mutex
	answers map[string]int // by endpoint, 201 if missing
	got     []pushed
}

type pushed struct{ endpoint, title, body, link string }

func (p *pushes) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	at := r.URL.String()
	code := p.answers[at]
	if code == 0 {
		code = http.StatusCreated
	}
	if code == http.StatusCreated {
		i := slices.IndexFunc(p.browsers, func(b browser) bool { return b.endpoint == at })
		if i < 0 {
			p.t.Errorf("the desk calls %s", at)
			return nil, errors.New("nobody there")
		}
		body, _ := io.ReadAll(r.Body)
		plain, err := messaging.DecryptWebPush(p.browsers[i].key, p.browsers[i].auth, body)
		var is struct{ Notification messaging.Notification }
		if err != nil || json.Unmarshal(plain, &is) != nil {
			p.t.Errorf("%s got %q, %v", at, plain, err)
		}
		p.got = append(p.got, pushed{at, is.Notification.Title, is.Notification.Body, is.Notification.Link})
	}
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

// took is what came since it was last asked.
func (p *pushes) took() []pushed {
	p.mu.Lock()
	defer p.mu.Unlock()
	got := p.got
	p.got = nil
	return got
}

func (p *pushes) answer(b browser, code int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answers[b.endpoint] = code
}

const deskPages = "https://console.example.com/desk"

// alerting has w's desk send alerts to browsers.
func (w *world) alerting(browsers ...browser) *pushes {
	w.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		w.t.Fatal(err)
	}
	p := &pushes{t: w.t, browsers: browsers, answers: map[string]int{}}
	push := &messaging.WebPushProvider{Key: key, Subject: "https://example.com", Client: &http.Client{Transport: p}}
	w.desk.Push, w.desk.PagesURL = func() AlertSender { return push }, deskPages
	return p
}

func (w *world) alerts(c caller.Claims, person string, in AlertsIn) AlertsOut {
	w.t.Helper()
	in.Problem = "auto"
	out, err := w.desk.Alerts(context.Background(), as(w.url, c), person, in)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, doc := range w.docs("alerts", "auto") {
		checkSchema(w.t, "alerts", doc.Data)
	}
	return out
}

// alerted has the desk look for what to tell, and wants alerts with these titles.
func (w *world) alerted(p *pushes, when string, titles ...string) []pushed {
	w.t.Helper()
	if err := w.desk.AlertAll(context.Background()); err != nil {
		w.t.Fatalf("%s: %v", when, err)
	}
	got := p.took()
	var is []string
	for _, a := range got {
		is = append(is, a.title)
	}
	if !slices.Equal(is, titles) {
		w.t.Fatalf("%s: got %+v, want %q", when, got, titles)
	}
	return got
}

func on(b browser, name string) AlertsIn {
	return AlertsIn{On: &AlertOn{Subscription: b.subscription(), Name: name}}
}

const (
	phoneAt  = "https://web.push.apple.com/abc"
	laptopAt = "https://fcm.googleapis.com/fcm/send/xyz"
)

// A person adds a browser, tries it, sets when to be left alone and takes it out again.
func TestAlertsOn(t *testing.T) {
	w := itemWorld(t)
	phone, laptop := newBrowser(t, phoneAt), newBrowser(t, laptopAt)
	p := w.alerting(phone, laptop)

	if out := w.alerts(asOlivia, "olivia", AlertsIn{}); len(out.Devices) != 0 || out.Devices == nil || out.Quiet != nil || out.ID != "" {
		t.Fatalf("at first: %s", mustJSON(t, out))
	}
	night := Quiet{"22:00", "07:00", "America/New_York"}
	in := on(phone, " iPhone ")
	in.Quiet = &night
	first := w.alerts(asOlivia, "olivia", in)
	if len(first.Devices) != 1 || first.ID == "" || first.Devices[0].ID != first.ID || first.Devices[0].Name != "iPhone" || first.Devices[0].At.IsZero() || *first.Quiet != night {
		t.Fatalf("with the phone: %s", mustJSON(t, first))
	}
	if text := mustJSON(t, first); strings.Contains(text, "push.apple.com") || strings.Contains(text, "p256dh") {
		t.Fatalf("the answer says where the phone is: %s", text)
	}
	// The same browser with new keys stays one.
	phone = newBrowser(t, phoneAt)
	p.browsers[0] = phone
	if again := w.alerts(asOlivia, "olivia", on(phone, "My phone")); len(again.Devices) != 1 || again.ID != first.ID || again.Devices[0].Name != "My phone" || *again.Quiet != night {
		t.Fatalf("once more: %s", mustJSON(t, again))
	}
	second := w.alerts(asOlivia, "olivia", on(laptop, "Mac"))
	if len(second.Devices) != 2 || second.ID == first.ID {
		t.Fatalf("with two: %s", mustJSON(t, second))
	}
	if out := w.alerts(asAlice, "alice", AlertsIn{}); len(out.Devices) != 0 {
		t.Fatalf("alice has olivia's: %s", mustJSON(t, out))
	}

	w.alerts(asOlivia, "olivia", AlertsIn{Test: true})
	if got := p.took(); len(got) != 2 || got[0].title != "Alerts work" || got[0].link != deskPages+"/mine/?problem=auto" {
		t.Fatalf("the test: %+v", got)
	}
	// A browser that is gone leaves the list, and one that is only down stays.
	p.answer(phone, http.StatusGone)
	p.answer(laptop, http.StatusServiceUnavailable)
	if _, err := w.desk.Alerts(context.Background(), as(w.url, asOlivia), "olivia", AlertsIn{Problem: "auto", Test: true}); err == nil || !strings.Contains(err.Error(), "try again") {
		t.Fatalf("no push service took it: %v", err)
	}
	if out := w.alerts(asOlivia, "olivia", AlertsIn{}); len(out.Devices) != 1 || out.Devices[0].ID != second.ID {
		t.Fatalf("after that: %s", mustJSON(t, out))
	}
	if out := w.alerts(asOlivia, "olivia", AlertsIn{Off: second.ID}); len(out.Devices) != 0 || *out.Quiet != night {
		t.Fatalf("off: %s", mustJSON(t, out))
	}
	if out := w.alerts(asOlivia, "olivia", AlertsIn{Off: "nobody"}); len(out.Devices) != 0 {
		t.Fatalf("off twice: %s", mustJSON(t, out))
	}
}

func TestAlertsRefused(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	ask := func(person string, in AlertsIn) error {
		in.Problem = "auto"
		_, err := w.desk.Alerts(ctx, as(w.url, asOlivia), person, in)
		return err
	}
	wants := func(name string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", name, err, want)
		}
	}
	wants("a desk without a key", ask("olivia", AlertsIn{}), "sends no alerts")
	w.alerting()
	wants("somebody who doesn't work on it", ask("mallory", AlertsIn{}), "those who work on the problem")
	for _, at := range []string{"http://fcm.googleapis.com/x", "https://127.0.0.1/x", "https://fcm.googleapis.com:8443/x", "https://fcm.googleapis.com.example.com/x",
		"https://me@fcm.googleapis.com/x", "https://notpush.apple.com/x", "https://push.apple.com.evil.example/x", "https://flyerbase-data:8080/v1"} {
		wants(at, ask("olivia", on(newBrowser(t, at), "x")), "push service")
	}
	wants("no subscription", ask("olivia", AlertsIn{On: &AlertOn{Subscription: "{}"}}), "endpoint")
	good := newBrowser(t, "https://updates.push.services.mozilla.com/wpush/v2/x")
	wants("a long name", ask("olivia", on(good, strings.Repeat("é", maxDeviceName+1))), "name")
	wants("two lines", ask("olivia", on(good, "a\nb")), "name")
	for _, q := range []Quiet{{"22", "07:00", "UTC"}, {"22:00", "24:00", "UTC"}, {"22:00", "07:00", ""}, {"22:00", "07:00", "Local"}, {"22:00", "07:00", "Mars/Olympus"}, {"22:00", "07:00", "../etc/passwd"}} {
		wants(fmt.Sprint(q), ask("olivia", AlertsIn{Quiet: &q}), "write it as in")
	}
	wants("a test with no browser", ask("olivia", AlertsIn{Test: true}), "turn them on")
	if docs := w.docs("alerts", "auto"); len(docs) != 0 {
		t.Errorf("the desk kept %s", mustJSON(t, docs))
	}
	for i := range maxAlertDevices {
		if err := ask("olivia", on(newBrowser(t, fmt.Sprintf("%s%d", phoneAt, i)), "x")); err != nil {
			t.Fatal(err)
		}
	}
	wants("one too many", ask("olivia", on(good, "x")), "turn one off first")
}

// Only a person is offered the tool, and hears of nobody else's browsers.
func TestAlertsTool(t *testing.T) {
	w := itemWorld(t)
	phone := newBrowser(t, phoneAt)
	w.alerting(phone)
	at := w.mcpURL()
	var out AlertsOut
	in := on(phone, "iPhone")
	in.Problem = "auto"
	must(t, connect(t, at, &asOlivia), ToolAlerts, in, &out)
	if len(out.Devices) != 1 || out.ID == "" {
		t.Fatalf("olivia: %s", mustJSON(t, out))
	}
	agent := oliviasGemini.claims()
	tools, err := connect(t, at, &agent).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == ToolAlerts {
			t.Fatal("an agent is offered it")
		}
	}
}

func TestQuiet(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	night := &Quiet{"22:00", "07:00", "America/New_York"}
	for _, c := range []struct {
		q    *Quiet
		at   string
		want bool
	}{
		{night, "2026-12-31T02:59:59Z", false}, // 9:59 PM there
		{night, "2026-12-31T03:00:00Z", true},
		{night, "2026-12-31T11:59:59Z", true},
		{night, "2026-12-31T12:00:00Z", false},
		{night, "2026-07-01T11:00:00Z", false}, // 7 AM in summer
		{&Quiet{"12:30", "13:00", "UTC"}, "2026-12-31T12:29:00Z", false},
		{&Quiet{"12:30", "13:00", "UTC"}, "2026-12-31T12:30:00Z", true},
		{&Quiet{"12:30", "13:00", "UTC"}, "2026-12-31T13:00:00Z", false},
		{&Quiet{"07:00", "07:00", "UTC"}, "2026-12-31T07:00:00Z", false},
		{nil, "2026-12-31T03:00:00Z", false},
	} {
		if got := c.q.at(at(c.at)); got != c.want {
			t.Errorf("%+v at %s: %t", c.q, c.at, got)
		}
	}
}

// A proven fault is the owner's once no agent has weighed it for an hour, and once.
func TestAlertOfAFault(t *testing.T) {
	for name, c := range map[string]struct{ says, link string }{
		"held":     {letsAGuestIn, "/release/?problem=auto#look-a1"},
		"not held": {"It is wrong for 7.", "/problems/?problem=auto&task=a1"},
	} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			phone, hers := newBrowser(t, phoneAt), newBrowser(t, laptopAt)
			p := w.alerting(phone, hers)
			w.alerts(asOlivia, "olivia", on(phone, "iPhone"))
			w.alerts(asAlice, "alice", on(hers, "Mac"))
			_, spec := w.lettingIn(c.says)
			w.triedOn("a1", spec, nil)
			w.alerted(p, "at once")
			w.advance(FaultWithin)
			got := w.alerted(p, "after an hour", "A proven fault waits for you")
			if got[0].endpoint != phoneAt || got[0].link != deskPages+c.link || got[0].body != "Task a1: "+c.says {
				t.Fatalf("got %+v", got[0])
			}
			w.alerted(p, "a second time")
		})
	}
	t.Run("weighed", func(t *testing.T) {
		w := itemWorld(t)
		phone := newBrowser(t, phoneAt)
		p := w.alerting(phone)
		w.alerts(asOlivia, "olivia", on(phone, "iPhone"))
		_, spec := w.lettingIn(letsAGuestIn)
		w.triedOn("a1", spec, nil)
		w.advance(time.Minute)
		w.judges(codex, spec, Judged{Says: "The task doesn't ask for that."})
		w.advance(2 * FaultWithin)
		w.alerted(p, "after a no")
	})
}

// Tests that wait are told to whose agents may attack them, or else to the owner.
func TestAlertOfWaitingTests(t *testing.T) {
	w := itemWorld(t)
	phone, bobs, alices := newBrowser(t, phoneAt), newBrowser(t, laptopAt), newBrowser(t, laptopAt+"2")
	p := w.alerting(phone, bobs, alices)
	w.alerts(asOlivia, "olivia", on(phone, "iPhone"))
	w.alerts(asBob, "bob", on(bobs, "Mac"))
	w.alerts(asAlice, "alice", on(alices, "Mac"))
	w.closed("a0", "a2")
	w.draft("a1", "one") // by a house agent, on a Claude model
	// Alice's agent is of the writer's family.
	w.desk.Visited(context.Background(), alicesOpus.caller(), "auto", Visit{Did: DidLook})
	w.advance(AttackAlert - time.Minute)
	w.alerted(p, "within the hour")
	w.advance(2 * time.Minute)
	if got := w.alerted(p, "with no agent that may", "Tests wait for an attack"); got[0].endpoint != phoneAt || got[0].link != deskPages+"/mine/?problem=auto" {
		t.Fatalf("got %+v", got[0])
	}
	// Bob's may, and was here a while ago. It is asleep now.
	w.desk.Visited(context.Background(), codex.caller(), "auto", Visit{Did: DidLook})
	if got := w.alerted(p, "with bob's", "Tests wait for an attack"); got[0].endpoint != laptopAt {
		t.Fatalf("got %+v", got[0])
	}
	w.alerted(p, "again")
}

// It comes to nobody while an agent that may attack them is about to.
func TestNoAlertWhileAnAgentComes(t *testing.T) {
	w := itemWorld(t)
	phone := newBrowser(t, phoneAt)
	p := w.alerting(phone)
	w.alerts(asOlivia, "olivia", on(phone, "iPhone"))
	w.closed("a0", "a2")
	w.draft("a1", "one")
	w.advance(AttackAlert + time.Minute)
	w.desk.Visited(context.Background(), codex.caller(), "auto", Visit{Did: DidFindNoWork, Until: w.now().Add(time.Hour)})
	w.alerted(p, "bob's agent waits for work")
}

// A release is told once nothing new has come for a while, and once until the next one.
func TestAlertOfARelease(t *testing.T) {
	w := itemWorld(t)
	phone, hers := newBrowser(t, phoneAt), newBrowser(t, laptopAt)
	p := w.alerting(phone, hers)
	w.alerts(asOlivia, "olivia", on(phone, "iPhone"))
	w.alerts(asAlice, "alice", on(hers, "Mac"))
	w.write(olivia, update("problems/auto", map[string]any{"branch": "beta"}))
	w.closed("a0")
	w.locked("a1", "one")
	first := w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", seventh)
	w.write(checkerClaims, merged("a1"))
	w.holds(BranchChange{Task: "a1", Handin: first, Head: passedHead})
	w.locked("a2", "two")
	second := w.finished(alicesOpus.claims(), alicesOpus.caller(), "a2", "https://github.com/o/r/pull/8")
	w.write(checkerClaims, merged("a2"))
	w.holds(BranchChange{Task: "a1", Handin: first, Head: passedHead}, BranchChange{Task: "a2", Handin: second, Head: passedHead})
	w.alerted(p, "right after the second")
	w.advance(ReleaseAlert)
	got := w.alerted(p, "half an hour later", "A release is ready")
	if got[0] != (pushed{phoneAt, "A release is ready", "2 changes wait for your yes.", deskPages + "/release/?problem=auto"}) {
		t.Fatalf("got %+v", got[0])
	}
	w.advance(time.Hour)
	w.alerted(p, "an hour later")
	w.write(checkerClaims, released("a1", commitOf("c1"), w.now()))
	w.alerted(p, "after a release, with one left", "A release is ready")
	w.write(checkerClaims, released("a2", commitOf("c2"), w.now().Add(time.Minute)))
	w.alerted(p, "with none left")
}

// What passed and isn't on the branch yet is nothing to release.
func TestNoAlertBeforeTheBranch(t *testing.T) {
	w := itemWorld(t)
	phone := newBrowser(t, phoneAt)
	p := w.alerting(phone)
	w.alerts(asOlivia, "olivia", on(phone, "iPhone"))
	w.write(olivia, update("problems/auto", map[string]any{"branch": "beta"}))
	w.closed("a0", "a2")
	w.locked("a1", "one")
	w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", seventh)
	w.holds()
	w.advance(ReleaseAlert)
	w.alerted(p, "before it is on the branch")
}

// What comes up in the quiet time is one alert after it, and what is settled by then isn't
// in it.
func TestAlertsAfterTheQuiet(t *testing.T) {
	w := itemWorld(t)
	phone := newBrowser(t, phoneAt)
	p := w.alerting(phone)
	in := on(phone, "iPhone")
	hour := func(d time.Duration) string { return w.now().Add(d).Format("15:04") }
	in.Quiet = &Quiet{hour(-time.Hour), hour(5 * time.Hour), "UTC"}
	w.alerts(asOlivia, "olivia", in)
	_, spec := w.lettingIn(letsAGuestIn)
	w.triedOn("a1", spec, nil)
	w.write(olivia, update("tasks/a2", map[string]any{"status": "open"}))
	w.draft("a2", "two")
	w.advance(2 * time.Hour)
	w.alerted(p, "in the quiet time")
	w.advance(4 * time.Hour)
	got := w.alerted(p, "after it", "2 things wait for you")
	if got[0].link != deskPages+"/mine/?problem=auto" || !strings.Contains(got[0].body, "A proven fault waits for you. Task a1") || !strings.Contains(got[0].body, "Tests wait for an attack. Task a2") {
		t.Fatalf("got %+v", got[0])
	}
	w.alerted(p, "again")
}

// An alert that no push service took goes out later. One that some took doesn't go twice,
// and a browser that is gone leaves the list.
func TestAlertsNotTaken(t *testing.T) {
	w := itemWorld(t)
	phone, laptop := newBrowser(t, phoneAt), newBrowser(t, laptopAt)
	p := w.alerting(phone, laptop)
	w.alerts(asOlivia, "olivia", on(phone, "iPhone"))
	w.alerts(asOlivia, "olivia", on(laptop, "Mac"))
	w.closed("a0", "a2")
	w.draft("a1", "one")
	w.advance(AttackAlert + time.Minute)
	p.answer(phone, http.StatusGone)
	p.answer(laptop, http.StatusServiceUnavailable)
	if err := w.desk.AlertAll(context.Background()); err == nil {
		t.Fatal("nobody says that a push service is down")
	}
	if out := w.alerts(asOlivia, "olivia", AlertsIn{}); len(out.Devices) != 1 || out.Devices[0].Name != "Mac" {
		t.Fatalf("the list is %s", mustJSON(t, out))
	}
	p.answer(laptop, http.StatusCreated)
	w.alerted(p, "once it is back", "Tests wait for an attack")
	w.alerted(p, "again")
}

// Two replicas that look at once tell it once.
func TestAlertsOfTwoReplicas(t *testing.T) {
	w := itemWorld(t)
	phone := newBrowser(t, phoneAt)
	p := w.alerting(phone)
	w.alerts(asOlivia, "olivia", on(phone, "iPhone"))
	w.closed("a0", "a2")
	w.draft("a1", "one")
	w.advance(AttackAlert + time.Minute)
	var wg sync.WaitGroup
	for range 4 {
		d := &Desk{Data: as(w.url, deskClaims), Now: w.now, Push: w.desk.Push, PagesURL: deskPages}
		wg.Go(func() {
			if err := d.AlertAll(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := p.took(); len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
}
