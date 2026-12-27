package flyerbase_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/importer"
	"go/parser"
	gotoken "go/token"
	"go/types"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// pushMessageTokens takes a bearer token that is a base64url claims payload.
type pushMessageTokens struct{}

func (pushMessageTokens) Verify(_ context.Context, tok string) (json.RawMessage, error) {
	return base64.RawURLEncoding.DecodeString(tok)
}

// pushMessageProvider stands in for a push service: it keeps what it is to deliver, or refuses it.
type pushMessageProvider struct {
	mu   sync.Mutex
	got  []messaging.Delivery
	fail map[string]error
}

func (p *pushMessageProvider) Send(_ context.Context, d messaging.Delivery) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.fail[d.Token.Token]; err != nil {
		return err
	}
	p.got = append(p.got, d)
	return nil
}

// refuse has the push service refuse a device's messages with err.
func (p *pushMessageProvider) refuse(tok string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fail[tok] = err
}

// pushMessageTransport is that of a program's own http.Client. It marks the requests, and counts the answers
// that nobody has closed.
type pushMessageTransport struct {
	mark string
	open atomic.Int64
}

func (p *pushMessageTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Program", p.mark)
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		p.open.Add(1)
		resp.Body = &pushMessageBody{ReadCloser: resp.Body, closed: sync.OnceFunc(func() { p.open.Add(-1) })}
	}
	return resp, err
}

type pushMessageBody struct {
	io.ReadCloser
	closed func()
}

func (b *pushMessageBody) Close() error {
	b.closed()
	return b.ReadCloser.Close()
}

// pushMessageWorld is the real Messaging API with a worker, whose push service is a stand-in. It is at a
// path of its own, as behind a gateway.
type pushMessageWorld struct {
	t        *testing.T
	env      messaging.Env
	push     *pushMessageProvider
	url      string
	program  *pushMessageTransport
	requests atomic.Int64
}

func newPushMessageWorld(t *testing.T) *pushMessageWorld {
	t.Helper()
	_, js := testenv.NATS(t)
	project := fmt.Sprintf("p%04d", rand.IntN(10000))
	w := &pushMessageWorld{
		t:       t,
		env:     messaging.Env{JS: js, Project: project, Env: "dev", Source: "//flyerbase/projects/" + project + "/envs/dev/messaging"},
		push:    &pushMessageProvider{fail: map[string]error{}},
		program: &pushMessageTransport{mark: pushMessageWord("program")},
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := w.env.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir("../../../internal/messaging/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = (&messaging.Worker{Env: w.env, Providers: map[string]messaging.Provider{messaging.FCM: w.push}, Backoff: time.Millisecond}).Run(ctx)
	}()
	mux, prefix := http.NewServeMux(), "/"+pushMessageWord("edge")
	(&messaging.API{Env: w.env, Rules: rules.New(rs), Source: "//test/messaging", Verifier: pushMessageTokens{}}).Register(mux)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.requests.Add(1)
		if r.Header.Get("X-Program") != w.program.mark {
			t.Errorf("%s %s didn't go through the client's own http.Client", r.Method, r.URL.Path)
		}
		http.StripPrefix(prefix, mux).ServeHTTP(rw, r)
	}))
	t.Cleanup(func() {
		if n := w.program.open.Load(); n != 0 {
			t.Errorf("%d answers of the API are still open, and each keeps a connection", n)
		}
		srv.Close()
		cancel()
		<-done
	})
	w.url = srv.URL + prefix + "/"
	return w
}

// as is a client of whoever the claims name.
func (w *pushMessageWorld) as(c caller.Claims) *flyerbase.Client {
	b, err := json.Marshal(c)
	if err != nil {
		w.t.Fatal(err)
	}
	return flyerbase.New(w.url, flyerbase.StaticToken(base64.RawURLEncoding.EncodeToString(b)), flyerbase.WithHTTPClient(&http.Client{Transport: w.program}))
}

// service may send to anyone and read receipts.
func (w *pushMessageWorld) service() *flyerbase.Client {
	return w.as(caller.Claims{Sub: "notifier", Kind: "workload"})
}

// device registers one for uid, which follows topic if there is one, and returns its id and token.
func (w *pushMessageWorld) device(uid, topic string) (id, tok string) {
	w.t.Helper()
	tok = pushMessageWord("phone")
	o := event.Origin{Source: "//test", AuthType: event.AuthWorkload, AuthID: "tester"}
	reg, err := w.env.Register(context.Background(), messaging.FCM, tok, uid, o)
	if err != nil {
		w.t.Fatal(err)
	}
	if topic != "" {
		if err := w.env.Subscribe(context.Background(), topic, reg.ID, o); err != nil {
			w.t.Fatal(err)
		}
	}
	return reg.ID, tok
}

// receipts asks for the receipts of the message until there are n.
func (w *pushMessageWorld) receipts(c *flyerbase.Client, id string, n int) []flyerbase.Receipt {
	w.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		rs, err := c.MessageReceipts(context.Background(), id)
		if err != nil {
			w.t.Fatalf("the receipts of %s: %v", id, err)
		}
		if len(rs) >= n {
			return rs
		}
		if time.Now().After(end) {
			w.t.Fatalf("%d receipts of %s after 20 s, want %d", len(rs), id, n)
		}
	}
}

// delivered is the message as each device got it, by the device's token.
func (w *pushMessageWorld) delivered(id string) map[string]messaging.Message {
	w.push.mu.Lock()
	defer w.push.mu.Unlock()
	out := map[string]messaging.Message{}
	for _, d := range w.push.got {
		if d.MessageID == id {
			out[d.Token.Token] = d.Message
		}
	}
	return out
}

// pushMessageStub is an API that answers everything alike, and keeps what it was asked.
type pushMessageStub struct {
	url    string
	status int
	answer string
	kind   string // the answer's content type, if it says one

	mu    sync.Mutex
	asked []pushMessageAsked
}

type pushMessageAsked struct {
	what   string // the method and the path
	header http.Header
	body   string
}

func newPushMessageStub(t *testing.T, status int, answer string) *pushMessageStub {
	t.Helper()
	s := &pushMessageStub{status: status, answer: answer}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.asked = append(s.asked, pushMessageAsked{r.Method + " " + r.URL.Path, r.Header.Clone(), string(b)})
		if s.kind != "" {
			rw.Header().Set("Content-Type", s.kind)
		}
		rw.WriteHeader(s.status)
		_, _ = fmt.Fprint(rw, s.answer)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

// since returns what it was asked since the last time.
func (s *pushMessageStub) since() []pushMessageAsked {
	s.mu.Lock()
	defer s.mu.Unlock()
	asked := s.asked
	s.asked = nil
	return asked
}

// pushMessageWord is another word in each run.
func pushMessageWord(prefix string) string { return fmt.Sprintf("%s-%08x", prefix, rand.Uint32()) }

// pushMessageText is another text in each run, with what texts have in them.
func pushMessageText() string {
	return pushMessageWord("Jazz") + " \"Nächte\" & <Blues>\n\\o/ 100% 🎷"
}

// TestPushMessageTargets: a message reaches the devices of its target, and nobody else's.
func TestPushMessageTargets(t *testing.T) {
	w := newPushMessageWorld(t)
	ana, ben, topic := pushMessageWord("ana"), pushMessageWord("ben"), pushMessageWord("topic")
	anasPhone, anasPhoneToken := w.device(ana, topic)
	_, anasTablet := w.device(ana, "")
	_, bensPhone := w.device(ben, topic)
	w.device(ben, "")
	for _, c := range []struct {
		name string
		m    flyerbase.Message
		want []string
	}{
		{"one person", flyerbase.Message{User: ana}, []string{anasPhoneToken, anasTablet}},
		{"a topic", flyerbase.Message{Topic: topic}, []string{anasPhoneToken, bensPhone}},
		{"one device", flyerbase.Message{Device: anasPhone}, []string{anasPhoneToken}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.m.Title, c.m.Body = pushMessageText(), pushMessageText()
			id, err := w.service().SendMessage(context.Background(), c.m)
			if err != nil || id == "" {
				t.Fatalf("SendMessage: id %q, %v", id, err)
			}
			w.receipts(w.service(), id, len(c.want))
			var got []string
			for tok, m := range w.delivered(id) {
				got = append(got, tok)
				if m.Notification == nil || m.Notification.Title != c.m.Title || m.Notification.Body != c.m.Body {
					t.Errorf("%s got %+v, want the title %q and the text %q", tok, m.Notification, c.m.Title, c.m.Body)
				}
			}
			slices.Sort(got)
			slices.Sort(c.want)
			if !slices.Equal(got, c.want) {
				t.Errorf("delivered to %v, want %v", got, c.want)
			}
		})
	}
}

// TestPushMessageOptions: data, the priority and how long it is worth delivering arrive as given, whoever the
// message is for, and what wasn't given isn't made up.
func TestPushMessageOptions(t *testing.T) {
	w := newPushMessageWorld(t)
	uid, topic := pushMessageWord("ana"), pushMessageWord("topic")
	dev, tok := w.device(uid, topic)
	seconds := 60 + rand.IntN(3600)
	data := map[string]string{pushMessageWord("flyer"): pushMessageWord("events/abc"), "n": strconv.Itoa(rand.IntN(100)), pushMessageText(): pushMessageText(), "empty": ""}
	given := maps.Clone(data)
	// The longest text that a message can have.
	long := &messaging.Notification{Title: "t", Body: strings.Repeat("x", messaging.MaxPayload)}
	for (&messaging.Message{UID: uid, Notification: long}).Check() != nil {
		long.Body = long.Body[1:]
	}
	title := &messaging.Notification{Title: "t"}
	for _, c := range []struct {
		name string
		m    flyerbase.Message
		want messaging.Message
	}{
		{"all of them", flyerbase.Message{Title: "t", Data: data, Priority: "high", TTL: time.Duration(seconds) * time.Second},
			messaging.Message{Notification: title, Data: given, Priority: "high", TTLSeconds: seconds}},
		{"normal priority", flyerbase.Message{Body: "b", Priority: "normal"},
			messaging.Message{Notification: &messaging.Notification{Body: "b"}, Priority: "normal"}},
		{"none", flyerbase.Message{Title: "t", Body: "b"}, messaging.Message{Notification: &messaging.Notification{Title: "t", Body: "b"}}},
		{"data alone", flyerbase.Message{Data: data}, messaging.Message{Data: given}},
		{"no data in it", flyerbase.Message{Title: "t", Data: map[string]string{}}, messaging.Message{Notification: title}},
		{"a time that isn't whole seconds", flyerbase.Message{Title: "t", TTL: time.Duration(seconds)*time.Second + time.Millisecond},
			messaging.Message{Notification: title, TTLSeconds: seconds + 1}},
		{"a little more than a second", flyerbase.Message{Title: "t", TTL: time.Second + 1}, messaging.Message{Notification: title, TTLSeconds: 2}},
		{"a little less than a second", flyerbase.Message{Title: "t", TTL: time.Second - 1}, messaging.Message{Notification: title, TTLSeconds: 1}},
		{"less than a second", flyerbase.Message{Title: "t", TTL: 300 * time.Millisecond}, messaging.Message{Notification: title, TTLSeconds: 1}},
		{"next to no time", flyerbase.Message{Title: "t", TTL: 1}, messaging.Message{Notification: title, TTLSeconds: 1}},
		{"the longest time", flyerbase.Message{Title: "t", TTL: 28 * 24 * time.Hour}, messaging.Message{Notification: title, TTLSeconds: 28 * 24 * 3600}},
		{"the longest text", flyerbase.Message{Title: "t", Body: long.Body}, messaging.Message{Notification: long}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, to := range []messaging.Message{{UID: uid}, {Topic: topic}, {TokenID: dev}} {
				c.m.User, c.m.Topic, c.m.Device = to.UID, to.Topic, to.TokenID
				c.want.UID, c.want.Topic, c.want.TokenID = to.UID, to.Topic, to.TokenID
				before := w.requests.Load()
				id, err := w.service().SendMessage(context.Background(), c.m)
				if err != nil {
					t.Fatalf("to %+v: %v", to, err)
				}
				if n := w.requests.Load() - before; n != 1 {
					t.Errorf("sending one message took %d requests", n)
				}
				w.receipts(w.service(), id, 1)
				got, _ := json.Marshal(w.delivered(id)[tok])
				want, _ := json.Marshal(c.want)
				if string(got) != string(want) {
					t.Errorf("the device got %.500s\nwant %.500s", got, want)
				}
			}
		})
	}
	if !maps.Equal(data, given) {
		t.Errorf("sending changed the program's own data to %v", data)
	}
}

// TestPushMessageManyAtOnce: a program can use one client for many messages at the same time.
func TestPushMessageManyAtOnce(t *testing.T) {
	w := newPushMessageWorld(t)
	db := w.service()
	var wg sync.WaitGroup
	for i := range 16 {
		dev, tok := w.device(fmt.Sprintf("u%d", i), "")
		wg.Go(func() {
			title := pushMessageText()
			id, err := db.SendMessage(context.Background(), flyerbase.Message{Device: dev, Title: title, TTL: time.Duration(i+1) * time.Minute})
			if err != nil {
				t.Errorf("message %d: %v", i, err)
				return
			}
			rs := w.receipts(db, id, 1)
			got := w.delivered(id)
			if m := got[tok]; len(rs) != 1 || rs[0].Device != dev || len(got) != 1 || m.Notification == nil || m.Notification.Title != title || m.TTLSeconds != (i+1)*60 {
				t.Errorf("message %d, %q for %s: delivered %+v, receipts %+v", i, title, dev, got, rs)
			}
		})
	}
	wg.Wait()

	// And as fast as it goes, to an API that only says yes: none of them has a part of another.
	api := newPushMessageStub(t, http.StatusAccepted, `{"id": "01ABC"}`)
	db = flyerbase.New(api.url, nil)
	const programs, each = 8, 250
	for i := range programs {
		wg.Go(func() {
			for j := range each {
				word := fmt.Sprintf("%d-%d", i, j)
				if _, err := db.SendMessage(context.Background(), flyerbase.Message{User: word, Title: word, Data: map[string]string{"k": word}}); err != nil {
					t.Errorf("message %s: %v", word, err)
				}
			}
		})
	}
	wg.Wait()
	sent := map[string]bool{}
	for _, a := range api.since() {
		var m messaging.Message
		if err := json.Unmarshal([]byte(a.body), &m); err != nil || m.Notification == nil || m.Notification.Title != m.UID || m.Data["k"] != m.UID || sent[m.UID] {
			t.Fatalf("one of many messages went as %s, or for the second time (%v)", a.body, err)
		}
		sent[m.UID] = true
	}
	if len(sent) != programs*each {
		t.Errorf("%d of %d messages were sent", len(sent), programs*each)
	}
}

// TestPushMessageReceipts: with the message's id a program can ask which devices got it and which didn't, and why.
func TestPushMessageReceipts(t *testing.T) {
	w := newPushMessageWorld(t)
	topic, why := pushMessageWord("topic"), pushMessageWord("the push service says no")
	good, _ := w.device("ana", topic)
	refused, refusedToken := w.device("ben", topic)
	gone, goneToken := w.device("cy", topic)
	w.push.refuse(refusedToken, messaging.Permanent{Err: errors.New(why)})
	w.push.refuse(goneToken, messaging.ErrUnregistered)
	id, err := w.service().SendMessage(context.Background(), flyerbase.Message{Topic: topic, Title: "Jazz night"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]flyerbase.Receipt{}
	for _, r := range w.receipts(w.service(), id, 3) {
		got[r.Device] = r
	}
	if len(got) != 3 {
		t.Fatalf("receipts of %d devices, want 3: %+v", len(got), got)
	}
	if r := got[good]; !r.Delivered || r.Error != "" {
		t.Errorf("the device that got it: %+v", r)
	}
	if r := got[refused]; r.Delivered || !strings.Contains(r.Error, why) {
		t.Errorf("the device that was refused: %+v, want the reason %q", r, why)
	}
	if r := got[gone]; r.Delivered || r.Error == "" {
		t.Errorf("the device that is gone: %+v, want a reason", r)
	}

	other, err := w.service().SendMessage(context.Background(), flyerbase.Message{Device: good, Title: "Another one"})
	if err != nil || other == id {
		t.Fatalf("a second message: id %q, %v", other, err)
	}
	if rs := w.receipts(w.service(), other, 1); len(rs) != 1 || rs[0].Device != good || !rs[0].Delivered {
		t.Errorf("the second message's receipts: %+v", rs)
	}
	nobody, err := w.service().SendMessage(context.Background(), flyerbase.Message{Topic: pushMessageWord("quiet"), Title: "Is anyone there?"})
	if err != nil {
		t.Fatal(err)
	}
	if rs, err := w.service().MessageReceipts(context.Background(), nobody); err != nil || len(rs) != 0 {
		t.Errorf("a message that nobody gets: %+v, %v, want no receipts and no error", rs, err)
	}
}

// TestPushMessageReceiptsOfAnyID: the API is asked for the id that the program gives, whatever is in it, and all
// that it says of the devices comes back.
func TestPushMessageReceiptsOfAnyID(t *testing.T) {
	var asked atomic.Value
	var answer string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/messaging/messages/{id}/receipts", func(rw http.ResponseWriter, r *http.Request) {
		asked.Store(r.PathValue("id"))
		_, _ = fmt.Fprint(rw, answer)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	why := pushMessageText()
	quoted, _ := json.Marshal(why)
	// A topic can have many followers.
	var many []flyerbase.Receipt
	var each []string
	for i := range 2500 {
		many = append(many, flyerbase.Receipt{Device: fmt.Sprintf("%032x", i), Delivered: true})
		each = append(each, fmt.Sprintf(`{"messageId": "m", "tokenId": "%032x", "provider": "fcm", "attempts": 1}`, i))
	}
	for _, id := range []string{"01ABCxyz", "a/b", "../devices", "a?b=c", "a#b", "a b+c", "100%", "%2F", "ä", "a;b,c", `a"b\c`, "a//b/"} {
		for _, c := range []struct {
			answer string
			want   []flyerbase.Receipt
		}{
			{`{"receipts": []}`, nil},
			{`{"receipts": null}`, nil},
			{`{"receipts": [
				{"messageId": "m", "tokenId": "c", "provider": "fcm", "uid": "ana", "attempts": 1},
				{"messageId": "m", "tokenId": "b", "provider": "apns", "attempts": 3, "error": ` + string(quoted) + `},
				{"messageId": "m", "tokenId": "a", "provider": "webpush", "attempts": 1, "error": "gone", "unregistered": true}]}`,
				[]flyerbase.Receipt{{Device: "a", Error: "gone"}, {Device: "b", Error: why}, {Device: "c", Delivered: true}}},
			{`{"receipts": [` + strings.Join(each, ",") + `]}`, many},
		} {
			asked.Store("")
			answer = c.answer
			rs, err := flyerbase.New(srv.URL, nil).MessageReceipts(context.Background(), id)
			if got := asked.Load(); got != id {
				t.Errorf("asked for the receipts of %q, the API was asked for those of %q", id, got)
			}
			slices.SortFunc(rs, func(a, b flyerbase.Receipt) int { return cmp.Compare(a.Device, b.Device) })
			if err != nil || !slices.Equal(rs, c.want) {
				t.Errorf("the receipts of %q are %.500s, %v, want %.500s from %.500s", id, fmt.Sprintf("%+v", rs), err, fmt.Sprintf("%+v", c.want), c.answer)
			}
		}
	}
	if rs, err := flyerbase.New(srv.URL, nil).MessageReceipts(context.Background(), ""); err == nil || len(rs) != 0 {
		t.Errorf("the receipts of a message without an id are %+v, %v, want an error", rs, err)
	}
}

// pushMessageRefusal looks whether err is what the SDK's other calls say when the API answers with that status.
func pushMessageRefusal(t *testing.T, what string, err error, status int, says string) {
	t.Helper()
	var e *flyerbase.Error
	if !errors.As(err, &e) || e.Status != status || !strings.Contains(e.Message, says) || e.Message == "" || strings.ContainsAny(e.Message, "{}") {
		t.Errorf("%s: %v, want an *Error with the status %d that says %q", what, err, status, says)
	}
	for is, of := range map[error]int{flyerbase.ErrNotFound: http.StatusNotFound, flyerbase.ErrPermissionDenied: http.StatusForbidden, flyerbase.ErrUnauthenticated: http.StatusUnauthorized} {
		if errors.Is(err, is) != (status == of) {
			t.Errorf("%s: errors.Is(%v, %v) is %v, and the status is %d", what, err, is, status != of, status)
		}
	}
}

// TestPushMessageErrors: whatever the API answers but a yes is an *Error with its status and what it says, and
// nothing is asked again, since a person would get the message twice.
func TestPushMessageErrors(t *testing.T) {
	for _, c := range []struct {
		status              int
		contentType, answer string
		says                string
	}{
		{http.StatusMultipleChoices, "application/json", `{"error": "one of these"}`, "one of these"},
		{http.StatusFound, "", "", ""},
		{http.StatusNotModified, "", "", ""},
		{http.StatusBadRequest, "application/json", `{"error": "no such thing"}`, "no such thing"},
		{http.StatusUnauthorized, "application/json", `{"error": "invalid token"}`, "invalid token"},
		{http.StatusForbidden, "application/json", `{"error": "not for you"}`, "not for you"},
		{http.StatusNotFound, "application/json", `{"error": "gone since"}`, "gone since"},
		{http.StatusTooManyRequests, "application/json", `{"error": "too many"}`, "too many"},
		{http.StatusInternalServerError, "application/json", `{"error": "internal error"}`, "internal error"},
		{http.StatusBadGateway, "text/html", "<html><h1>502</h1></html>", ""},
		{http.StatusServiceUnavailable, "", "", ""},
	} {
		api := newPushMessageStub(t, c.status, c.answer)
		api.kind = c.contentType
		program := &pushMessageTransport{mark: "p"}
		db := flyerbase.New(api.url, nil, flyerbase.WithHTTPClient(&http.Client{Transport: program}))
		for _, m := range []flyerbase.Message{{User: "ana", Title: "t"}, {Topic: "jazz", Title: "t"}, {Device: "d", Title: "t"}} {
			id, err := db.SendMessage(context.Background(), m)
			pushMessageRefusal(t, fmt.Sprintf("SendMessage, and the API says %d %s", c.status, c.answer), err, c.status, c.says)
			if e := new(flyerbase.Error); errors.As(err, &e) && c.says != "" && e.Message != c.says {
				t.Errorf("the API says %q, and the error's message is %q", c.says, e.Message)
			}
			if id != "" {
				t.Errorf("a message that the API refuses with %d has the id %q", c.status, id)
			}
			if asked := api.since(); len(asked) != 1 {
				t.Errorf("a message that the API refuses with %d is sent %d times", c.status, len(asked))
			}
		}
		rs, err := db.MessageReceipts(context.Background(), "01ABC")
		pushMessageRefusal(t, fmt.Sprintf("MessageReceipts, and the API says %d %s", c.status, c.answer), err, c.status, c.says)
		if e := new(flyerbase.Error); errors.As(err, &e) && c.says != "" && e.Message != c.says {
			t.Errorf("the API says %q of the receipts, and the error's message is %q", c.says, e.Message)
		}
		if len(rs) != 0 {
			t.Errorf("the API refuses the receipts with %d, and they are %+v", c.status, rs)
		}
		if asked := api.since(); len(asked) != 1 {
			t.Errorf("the API refuses the receipts with %d and is asked for them %d times", c.status, len(asked))
		}
		if n := program.open.Load(); n != 0 {
			t.Errorf("the API answers %d: %d answers are still open, and each keeps a connection", c.status, n)
		}
	}
	// An answer that isn't one of the API is no message and no list either, and one without an id is no message.
	for _, answer := range []string{"<html>Sign in to the Wi-Fi</html>", "", "{}"} {
		api, program := newPushMessageStub(t, http.StatusOK, answer), &pushMessageTransport{mark: "p"}
		db := flyerbase.New(api.url, nil, flyerbase.WithHTTPClient(&http.Client{Transport: program}))
		if id, err := db.SendMessage(context.Background(), flyerbase.Message{User: "ana", Title: "t"}); err == nil || id != "" {
			t.Errorf("SendMessage, and %q comes back: id %q, %v, want an error", answer, id, err)
		}
		if rs, err := db.MessageReceipts(context.Background(), "01ABC"); len(rs) != 0 || strings.HasPrefix(answer, "<") && err == nil {
			t.Errorf("MessageReceipts, and %q comes back: %+v, %v, want an error", answer, rs, err)
		}
		if asked, open := api.since(), program.open.Load(); len(asked) != 2 || open != 0 {
			t.Errorf("%q comes back: each call asked %d times, and %d answers are still open", answer, len(asked)/2, open)
		}
	}
	// A connection can break off before the answer comes. Nobody knows then whether the message has arrived.
	var came atomic.Int64
	broken := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		came.Add(1)
		panic(http.ErrAbortHandler)
	}))
	defer broken.Close()
	db := flyerbase.New(broken.URL, nil, flyerbase.WithHTTPClient(&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}))
	if id, err := db.SendMessage(context.Background(), flyerbase.Message{Topic: "jazz", Title: "t"}); err == nil || id != "" || came.Swap(0) != 1 {
		t.Errorf("SendMessage, and the connection breaks off: id %q, %v, want an error after one request", id, err)
	}
	if rs, err := db.MessageReceipts(context.Background(), "01ABC"); err == nil || len(rs) != 0 || came.Load() != 1 {
		t.Errorf("MessageReceipts, and the connection breaks off: %+v, %v, want an error after one request", rs, err)
	}
}

type pushMessageKey struct{}

// TestPushMessageToken: each call asks the client's TokenSource for a token, with the program's own context. If
// there is none to be had, nothing is sent.
func TestPushMessageToken(t *testing.T) {
	api := newPushMessageStub(t, http.StatusAccepted, `{"id": "01ABC", "receipts": []}`)
	away := errors.New("away")
	var token string
	var fails error
	ctx := context.WithValue(context.Background(), pushMessageKey{}, "mine")
	source := func(got context.Context) (string, error) {
		if got.Value(pushMessageKey{}) != "mine" {
			t.Error("the TokenSource didn't get the program's own context")
		}
		return token, fails
	}
	with, without := flyerbase.New(api.url, source), flyerbase.New(api.url, nil)
	calls := map[string]func(db *flyerbase.Client) error{
		"POST /v1/messaging/messages": func(db *flyerbase.Client) error {
			id, err := db.SendMessage(ctx, flyerbase.Message{User: "ana", Title: "t"})
			if err == nil && id != "01ABC" {
				t.Errorf("the message's id is %q, want 01ABC", id)
			}
			return err
		},
		"GET /v1/messaging/messages/01ABC/receipts": func(db *flyerbase.Client) error {
			_, err := db.MessageReceipts(ctx, "01ABC")
			return err
		},
	}
	for want, call := range calls {
		for range 2 {
			token, fails = pushMessageWord("token"), nil
			if err := call(with); err != nil {
				t.Errorf("%s: %v", want, err)
			}
			if asked := api.since(); len(asked) != 1 || asked[0].what != want || asked[0].header.Get("Authorization") != "Bearer "+token {
				t.Errorf("the API was asked %+v, want one %s with the token %s", asked, want, token)
			} else if post := strings.HasPrefix(want, "POST"); post && !strings.HasPrefix(asked[0].header.Get("Content-Type"), "application/json") {
				t.Errorf("the message is sent as %q, want application/json", asked[0].header.Get("Content-Type"))
			}
		}
		for name, db := range map[string]*flyerbase.Client{"a client without a TokenSource": without, "a TokenSource that has none": with} {
			token = ""
			if err := call(db); err != nil {
				t.Errorf("%s, %s: %v", want, name, err)
			}
			if asked := api.since(); len(asked) != 1 || asked[0].header["Authorization"] != nil {
				t.Errorf("%s: the API was asked %+v, want one %s without a token", name, asked, want)
			}
		}
		token, fails = pushMessageWord("token"), away
		if err := call(with); !errors.Is(err, away) {
			t.Errorf("%s without a token: %v, want what the TokenSource says", want, err)
		}
		if asked := api.since(); len(asked) != 0 {
			t.Errorf("without a token the API was asked %+v, want nothing", asked)
		}
	}
}

// TestPushMessageRefused: what the rules or the limits don't allow comes back as the SDK's other calls say it.
func TestPushMessageRefused(t *testing.T) {
	w := newPushMessageWorld(t)
	ana, ben, news := pushMessageWord("ana"), pushMessageWord("ben"), pushMessageWord("news")
	w.device(ana, "")
	bensPhone, bens := w.device(ben, news)
	ctx := context.Background()

	stranger := flyerbase.New(w.url, flyerbase.StaticToken("no token of ours"), flyerbase.WithHTTPClient(&http.Client{Transport: w.program}))
	for _, m := range []flyerbase.Message{{User: ben, Title: "Hello"}, {Device: bensPhone, Title: "Hello"}, {Topic: news, Title: "Hello"}} {
		id, err := w.as(caller.Claims{Sub: ana}).SendMessage(ctx, m)
		if pushMessageRefusal(t, "a message that the rules don't allow", err, http.StatusForbidden, ""); id != "" {
			t.Errorf("a message that the rules don't allow has the id %q", id)
		}
		id, err = stranger.SendMessage(ctx, m)
		if pushMessageRefusal(t, "a message of nobody that the API knows", err, http.StatusUnauthorized, ""); id != "" {
			t.Errorf("a message of nobody that the API knows has the id %q", id)
		}
	}
	mine, err := w.as(caller.Claims{Sub: ana}).SendMessage(ctx, flyerbase.Message{User: ana, Title: "Hello"})
	if err != nil {
		t.Fatalf("a message that the rules allow: %v", err)
	}
	_, err = w.as(caller.Claims{Sub: ana}).MessageReceipts(ctx, mine)
	pushMessageRefusal(t, "receipts that the rules don't allow", err, http.StatusForbidden, "")
	_, err = stranger.MessageReceipts(ctx, mine)
	pushMessageRefusal(t, "receipts for nobody that the API knows", err, http.StatusUnauthorized, "")
	_, err = w.service().SendMessage(ctx, flyerbase.Message{Device: strings.Repeat("0", 32), Title: "Hello"})
	pushMessageRefusal(t, "a message to a device that nobody registered", err, http.StatusNotFound, "")

	for _, m := range []flyerbase.Message{
		{User: ben, Title: "Hello", Body: strings.Repeat("x", messaging.MaxPayload)},
		{Topic: news, Data: map[string]string{"k": strings.Repeat("y", messaging.MaxPayload)}},
		{User: ben, Body: strings.Repeat("x", 3*messaging.MaxPayload)},
		{Device: bensPhone, Data: map[string]string{"k": strings.Repeat("y", 2*messaging.MaxPayload), "l": strings.Repeat("z", 2*messaging.MaxPayload)}},
	} {
		_, err := w.service().SendMessage(ctx, m)
		pushMessageRefusal(t, "a message that is too large", err, http.StatusBadRequest, "larger")
	}
	yes := newPushMessageStub(t, http.StatusAccepted, `{"id": "01ABC"}`)
	for _, to := range []flyerbase.Message{{User: ben}, {Topic: news}, {Device: bensPhone}} {
		for name, m := range map[string]flyerbase.Message{
			"neither title, text nor data":      {},
			"nothing but a priority and a time": {Data: map[string]string{}, Priority: "high", TTL: time.Hour},
			"a priority that there isn't":       {Title: "Hello", Priority: pushMessageWord("urgent")},
			"a priority in capitals":            {Title: "Hello", Priority: "High"},
			"a time of more than 28 days":       {Title: "Hello", TTL: 28*24*time.Hour + time.Second},
			"a time just over 28 days":          {Title: "Hello", TTL: 28*24*time.Hour + 1},
			"the longest time that there is":    {Title: "Hello", TTL: math.MaxInt64},
			"a time that is over":               {Title: "Hello", TTL: -time.Hour},
			"a time that has just been over":    {Title: "Hello", TTL: -time.Millisecond},
			"a time that is over by a little":   {Title: "Hello", TTL: -1},
			"a time that is over by an age":     {Title: "Hello", TTL: math.MinInt64},
		} {
			m.User, m.Topic, m.Device = to.User, to.Topic, to.Device
			if id, err := w.service().SendMessage(ctx, m); err == nil || id != "" {
				t.Errorf("a message with %s was sent to %+v: id %q, %v", name, to, id, err)
			}
			// The API is asked no other time than the program's: none that is over, and one that is too long as it is.
			_, err := flyerbase.New(yes.url, nil).SendMessage(ctx, m)
			for _, a := range yes.since() {
				var got messaging.Message
				if json.Unmarshal([]byte(a.body), &got) != nil || m.TTL < 0 || got.TTLSeconds != int((m.TTL-1)/time.Second)+1 && m.TTL > 0 {
					t.Errorf("a message with %s went to the API as %s", name, a.body)
				}
				err = errors.New("the API decides")
			}
			if err == nil {
				t.Errorf("a message with %s wasn't sent to the API, and there is no error", name)
			}
		}
	}
	// One that arrives shows that the others would have by now.
	last, err := w.service().SendMessage(ctx, flyerbase.Message{User: ben, Title: "The last one"})
	if err != nil {
		t.Fatal(err)
	}
	w.receipts(w.service(), last, 1)
	w.push.mu.Lock()
	defer w.push.mu.Unlock()
	for _, d := range w.push.got {
		if d.Token.Token == bens && d.MessageID != last {
			t.Errorf("a refused message was delivered: %+v", d.Message)
		}
	}
}

// TestPushMessageOneTarget: a message without a target, or with more than one, never leaves the program, and
// neither does anything that the program has given up already.
func TestPushMessageOneTarget(t *testing.T) {
	w := newPushMessageWorld(t)
	uid, topic := pushMessageWord("ana"), pushMessageWord("topic")
	dev, _ := w.device(uid, topic)
	tokens := 0
	asks := flyerbase.New(w.url, func(context.Context) (string, error) { tokens++; return "", nil }, flyerbase.WithHTTPClient(&http.Client{Transport: w.program}))
	for _, m := range []flyerbase.Message{
		{},
		{User: uid, Topic: topic},
		{User: uid, Device: dev},
		{Topic: topic, Device: dev},
		{User: uid, Topic: topic, Device: dev},
	} {
		m.Title = "Jazz night"
		if id, err := w.service().SendMessage(context.Background(), m); err == nil || id != "" {
			t.Errorf("%+v was sent: id %q, %v", m, id, err)
		}
		if id, err := asks.SendMessage(context.Background(), m); err == nil || id != "" || tokens != 0 {
			t.Errorf("%+v: id %q, %v, and the TokenSource was asked for %d tokens, want none for what isn't sent", m, id, err, tokens)
		}
	}
	over, cancel := context.WithCancel(context.Background())
	cancel()
	if id, err := w.service().SendMessage(over, flyerbase.Message{User: uid, Title: "Jazz night"}); !errors.Is(err, context.Canceled) || id != "" {
		t.Errorf("a program that has given up sent one: id %q, %v, want context.Canceled", id, err)
	}
	if rs, err := w.service().MessageReceipts(over, "01ABC"); !errors.Is(err, context.Canceled) {
		t.Errorf("a program that has given up asked for receipts: %+v, %v, want context.Canceled", rs, err)
	}
	if n := w.requests.Load(); n != 0 {
		t.Errorf("%d requests were sent, want none", n)
	}
	// Nor does a program wait any longer once it has given up.
	came, end := make(chan struct{}, 9), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		came <- struct{}{}
		<-end
	}))
	defer slow.Close()
	defer close(end)
	db := flyerbase.New(slow.URL, nil)
	for name, call := range map[string]func(ctx context.Context) error{
		"SendMessage": func(ctx context.Context) error {
			_, err := db.SendMessage(ctx, flyerbase.Message{User: uid, Title: "t"})
			return err
		},
		"MessageReceipts": func(ctx context.Context) error { _, err := db.MessageReceipts(ctx, "01ABC"); return err },
	} {
		ctx, giveUp := context.WithCancel(context.Background())
		over := make(chan error, 1)
		go func() { over <- call(ctx) }()
		<-came
		giveUp()
		select {
		case err := <-over:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s, and the program gives up: %v, want context.Canceled", name, err)
			}
		case <-time.After(20 * time.Second):
			t.Errorf("%s still waits for the API 20 s after the program gave up", name)
		}
	}
	if _, err := w.service().SendMessage(context.Background(), flyerbase.Message{User: uid, Title: "Jazz night"}); err != nil {
		t.Errorf("a message with one target: %v", err)
	}
}

// TestPushMessageImports: the SDK still brings nothing but the standard library to a program that uses it.
func TestPushMessageImports(t *testing.T) {
	for _, name := range pushMessageFiles(t) {
		f, err := parser.ParseFile(gotoken.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			if path, _ := strconv.Unquote(imp.Path.Value); strings.Contains(strings.Split(path, "/")[0], ".") {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
}

// pushMessageFiles are the SDK's own Go files.
func pushMessageFiles(t *testing.T) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if name := entry.Name(); strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		t.Fatal("there is no Go file here")
	}
	return names
}

// pushMessageImport is what an example on a page imports.
var pushMessageImport = regexp.MustCompile(`(?m)^import (\([^)]*\)|"[^"]*")$`)

// pushMessageSDK finds the standard library's packages, and the SDK's here.
type pushMessageSDK struct {
	types.Importer
	sdk *types.Package
}

func (i pushMessageSDK) Import(path string) (*types.Package, error) {
	if strings.HasSuffix(path, "/sdk/go/flyerbase") {
		return i.sdk, nil
	}
	return i.Importer.Import(path)
}

// TestPushMessageDocs: the SDK's page has an example of both calls, and like the page's others it is Go that
// compiles, with a ctx and a db that are there already. The calls are the SDK's own, and the message can be sent.
func TestPushMessageDocs(t *testing.T) {
	page, err := os.ReadFile("../../../docs/sdk-go.md")
	if err != nil {
		t.Fatal(err)
	}
	build.Default.CgoEnabled = false // no C is needed to know the types
	fset := gotoken.NewFileSet()
	std := importer.ForCompiler(fset, "source", nil)
	var files []*ast.File
	for _, name := range pushMessageFiles(t) {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	sdk, err := (&types.Config{Importer: std}).Check("github.com/ns-consult/flyerbase/sdk/go/flyerbase", fset, files, nil)
	if err != nil {
		t.Fatal(err)
	}
	called := map[string]bool{}
	for i, block := range strings.Split(regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(page), ""), "```") {
		code, ok := strings.CutPrefix(block, "go\n")
		if !ok || i%2 == 0 || !strings.Contains(code, ".SendMessage(") && !strings.Contains(code, ".MessageReceipts(") {
			continue
		}
		if !strings.Contains("\n"+code, "\npackage ") { // a few lines, and not a whole program
			imports := "\"context\"\n\"github.com/ns-consult/flyerbase/sdk/go/flyerbase\"\n"
			for _, name := range []string{"errors", "fmt", "log", "os", "strings", "time"} {
				if regexp.MustCompile(`\b` + name + `\.`).MatchString(code) {
					imports += strconv.Quote(name) + "\n"
				}
			}
			has := ""
			if !strings.Contains(code, ".SendMessage(") { // the id comes from another example
				has = ", id string"
			}
			code = "package p\nimport (\n" + imports + ")\nfunc f(ctx context.Context, db *flyerbase.Client" + has + ") {\n" + pushMessageImport.ReplaceAllString(code, "") + "\n}"
		}
		f, err := parser.ParseFile(fset, "example.go", code, 0)
		if err != nil {
			t.Fatalf("the example isn't Go: %v", err)
		}
		conf := types.Config{Importer: pushMessageSDK{std, sdk}, Error: func(err error) {
			var e types.Error
			if !errors.As(err, &e) || !e.Soft { // an example can leave an err alone
				t.Errorf("the example doesn't compile: %v", err)
			}
		}}
		info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
		_, _ = conf.Check("p", fset, []*ast.File{f}, info)
		ast.Inspect(f, func(n ast.Node) bool { return pushMessageLook(t, sdk, info, n, called) })
	}
	if !called["SendMessage"] || !called["MessageReceipts"] {
		t.Errorf("docs/sdk-go.md has Go examples that call %v, want SendMessage and MessageReceipts", slices.Sorted(maps.Keys(called)))
	}
}

// pushMessageLook looks at a piece of an example: which call of the SDK's two it is, and whether a message would be sent.
func pushMessageLook(t *testing.T, sdk *types.Package, info *types.Info, n ast.Node, called map[string]bool) bool {
	t.Helper()
	switch n := n.(type) {
	case *ast.CallExpr:
		f, ok := n.Fun.(*ast.SelectorExpr)
		if !ok || info.Selections[f] == nil || info.Selections[f].Obj().Pkg() != sdk || f.Sel.Name != "SendMessage" && f.Sel.Name != "MessageReceipts" {
			return true
		}
		called[f.Sel.Name] = true
		if id := info.Types[n.Args[len(n.Args)-1]].Value; id != nil && id.Kind() == constant.String && constant.StringVal(id) == "" {
			t.Error("the example asks for the receipts of a message without an id")
		}
	case *ast.CompositeLit:
		typ, ok := types.Unalias(info.Types[n].Type).(*types.Named)
		if !ok || typ.Obj().Pkg() != sdk || typ.Obj().Name() != "Message" {
			return true
		}
		targets, says := 0, 0
		for _, elt := range n.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			v, field := info.Types[kv.Value].Value, fmt.Sprint(kv.Key) // v is nil if it isn't a constant
			lit, _ := kv.Value.(*ast.CompositeLit)
			given := (v == nil || v.Kind() != constant.String || constant.StringVal(v) != "") && (lit == nil || len(lit.Elts) > 0)
			switch {
			case given && (field == "User" || field == "Topic" || field == "Device"):
				targets++
			case given && (field == "Title" || field == "Body" || field == "Data"):
				says++
			case given && field == "Priority" && v != nil && constant.StringVal(v) != "high" && constant.StringVal(v) != "normal":
				t.Errorf("the example's message has the priority %s, so it would be refused", v)
			case field == "TTL" && v != nil:
				if ttl, _ := constant.Int64Val(v); ttl < 0 || time.Duration(ttl) > 28*24*time.Hour {
					t.Errorf("the example's message has the time %s, so it would be refused", time.Duration(ttl))
				}
			}
		}
		if targets != 1 || says == 0 {
			t.Errorf("the example's message names %d targets and has %d of title, text and data, so it would be refused", targets, says)
		}
	}
	return true
}

// TestPushMessageDemo shows what a program sees.
func TestPushMessageDemo(t *testing.T) {
	w := newPushMessageWorld(t)
	phone, _ := w.device("ana", "jazz")
	old, oldToken := w.device("ben", "jazz")
	w.push.refuse(oldToken, messaging.ErrUnregistered)
	names := map[string]string{phone: "Ana's phone", old: "Ben's old phone"}
	db := w.service()
	fmt.Println(`db.SendMessage(ctx, flyerbase.Message{Topic: "jazz", Title: "Jazz night", Body: "Friday 8 pm"})`)
	id, err := db.SendMessage(context.Background(), flyerbase.Message{Topic: "jazz", Title: "Jazz night", Body: "Friday 8 pm"})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("  sent")
	fmt.Println("db.MessageReceipts(ctx, id)")
	var lines []string
	for _, r := range w.receipts(db, id, 2) {
		if r.Delivered {
			lines = append(lines, "  "+names[r.Device]+": delivered")
		} else {
			lines = append(lines, "  "+names[r.Device]+": not delivered, "+r.Error)
		}
	}
	slices.Sort(lines)
	fmt.Println(strings.Join(lines, "\n"))
	if len(lines) != 2 || lines[0] != "  Ana's phone: delivered" || !strings.HasPrefix(lines[1], "  Ben's old phone: not delivered, ") {
		t.Errorf("not what happened:\n%s", strings.Join(lines, "\n"))
	}
}
