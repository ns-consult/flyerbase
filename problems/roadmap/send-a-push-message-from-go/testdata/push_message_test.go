package flyerbase_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"maps"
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

// pushMessageTransport marks the requests of a program's own http.Client.
type pushMessageTransport string

func (m pushMessageTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Program", string(m))
	return http.DefaultTransport.RoundTrip(r)
}

// pushMessageWorld is the real Messaging API with a worker, whose push service is a stand-in. It is at a
// path of its own, as behind a gateway.
type pushMessageWorld struct {
	t        *testing.T
	env      messaging.Env
	push     *pushMessageProvider
	url      string
	program  pushMessageTransport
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
		program: pushMessageTransport(pushMessageWord("program")),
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
		if r.Header.Get("X-Program") != string(w.program) {
			t.Errorf("%s %s didn't go through the client's own http.Client", r.Method, r.URL.Path)
		}
		http.StripPrefix(prefix, mux).ServeHTTP(rw, r)
	}))
	t.Cleanup(func() { srv.Close(); cancel(); <-done })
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

// TestPushMessageOptions: data, the priority and how long it is worth delivering arrive as given, and what
// wasn't given isn't made up.
func TestPushMessageOptions(t *testing.T) {
	w := newPushMessageWorld(t)
	uid := pushMessageWord("ana")
	_, tok := w.device(uid, "")
	seconds := 60 + rand.IntN(3600)
	data := map[string]string{pushMessageWord("flyer"): pushMessageWord("events/abc"), "n": strconv.Itoa(rand.IntN(100)), pushMessageText(): pushMessageText(), "empty": ""}
	given := maps.Clone(data)
	for _, c := range []struct {
		name string
		m    flyerbase.Message
		want messaging.Message
	}{
		{"all of them", flyerbase.Message{Title: "t", Data: data, Priority: "high", TTL: time.Duration(seconds) * time.Second},
			messaging.Message{Notification: &messaging.Notification{Title: "t"}, Data: given, Priority: "high", TTLSeconds: seconds}},
		{"normal priority", flyerbase.Message{Body: "b", Priority: "normal"},
			messaging.Message{Notification: &messaging.Notification{Body: "b"}, Priority: "normal"}},
		{"none", flyerbase.Message{Title: "t", Body: "b"},
			messaging.Message{Notification: &messaging.Notification{Title: "t", Body: "b"}}},
		{"data alone", flyerbase.Message{Data: data}, messaging.Message{Data: given}},
		{"a time that isn't whole seconds", flyerbase.Message{Title: "t", TTL: time.Duration(seconds)*time.Second + time.Millisecond},
			messaging.Message{Notification: &messaging.Notification{Title: "t"}, TTLSeconds: seconds + 1}},
		{"less than a second", flyerbase.Message{Title: "t", TTL: 300 * time.Millisecond},
			messaging.Message{Notification: &messaging.Notification{Title: "t"}, TTLSeconds: 1}},
		{"the longest time", flyerbase.Message{Title: "t", TTL: 28 * 24 * time.Hour},
			messaging.Message{Notification: &messaging.Notification{Title: "t"}, TTLSeconds: 28 * 24 * 3600}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.m.User, c.want.UID = uid, uid
			id, err := w.service().SendMessage(context.Background(), c.m)
			if err != nil {
				t.Fatal(err)
			}
			w.receipts(w.service(), id, 1)
			got, _ := json.Marshal(w.delivered(id)[tok])
			want, _ := json.Marshal(c.want)
			if string(got) != string(want) {
				t.Errorf("the device got %s\nwant %s", got, want)
			}
		})
	}
	if !maps.Equal(data, given) {
		t.Errorf("sending changed the program's own data to %v", data)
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

// TestPushMessageReceiptsOfAnyID: the API gets the id that the program gives, whatever is in it, and what it
// answers comes back as the SDK's other calls say it.
func TestPushMessageReceiptsOfAnyID(t *testing.T) {
	var asked atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/messaging/messages/{id}/receipts", func(rw http.ResponseWriter, r *http.Request) {
		asked.Store(r.PathValue("id"))
		rw.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(rw, `{"error": "not found"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, id := range []string{"01ABCxyz", "a/b", "../devices", "a?b=c", "a#b", "a b+c", "100%", "%2F", "ä"} {
		asked.Store("")
		rs, err := flyerbase.New(srv.URL, nil).MessageReceipts(context.Background(), id)
		if got := asked.Load(); got != id {
			t.Errorf("asked for the receipts of %q, the API was asked for those of %q", id, got)
		}
		if !errors.Is(err, flyerbase.ErrNotFound) || len(rs) != 0 {
			t.Errorf("the receipts of %q, which there isn't: %+v, %v, want ErrNotFound", id, rs, err)
		}
	}
}

// TestPushMessageRefused: what the rules or the limits don't allow comes back as the SDK's other calls say it.
func TestPushMessageRefused(t *testing.T) {
	w := newPushMessageWorld(t)
	ana, ben := pushMessageWord("ana"), pushMessageWord("ben")
	w.device(ana, "")
	bensPhone, bens := w.device(ben, "")
	ctx := context.Background()

	var e *flyerbase.Error
	for _, m := range []flyerbase.Message{{User: ben, Title: "Hello"}, {Device: bensPhone, Title: "Hello"}, {Topic: "news", Title: "Hello"}} {
		e = nil
		id, err := w.as(caller.Claims{Sub: ana}).SendMessage(ctx, m)
		if !errors.Is(err, flyerbase.ErrPermissionDenied) || !errors.As(err, &e) || e.Status != http.StatusForbidden || id != "" {
			t.Errorf("a message that the rules don't allow: id %q, %v, want ErrPermissionDenied", id, err)
		}
	}
	mine, err := w.as(caller.Claims{Sub: ana}).SendMessage(ctx, flyerbase.Message{User: ana, Title: "Hello"})
	if err != nil {
		t.Fatalf("a message that the rules allow: %v", err)
	}
	if rs, err := w.as(caller.Claims{Sub: ana}).MessageReceipts(ctx, mine); !errors.Is(err, flyerbase.ErrPermissionDenied) {
		t.Errorf("receipts that the rules don't allow: %+v, %v, want ErrPermissionDenied", rs, err)
	}
	stranger := flyerbase.New(w.url, flyerbase.StaticToken("no token of ours"), flyerbase.WithHTTPClient(&http.Client{Transport: w.program}))
	if _, err := stranger.SendMessage(ctx, flyerbase.Message{User: ben, Title: "Hello"}); !errors.Is(err, flyerbase.ErrUnauthenticated) {
		t.Errorf("a message of nobody that the API knows: %v, want ErrUnauthenticated", err)
	}

	for _, m := range []flyerbase.Message{
		{User: ben, Title: "Hello", Body: strings.Repeat("x", messaging.MaxPayload)},
		{User: ben, Data: map[string]string{"k": strings.Repeat("y", messaging.MaxPayload)}},
	} {
		e = nil
		_, err := w.service().SendMessage(ctx, m)
		if !errors.As(err, &e) || e.Status != http.StatusBadRequest || !strings.Contains(e.Message, "larger") {
			t.Errorf("a message that is too large: %v, want an *Error that says so", err)
		}
	}
	for name, m := range map[string]flyerbase.Message{
		"neither title, text nor data":    {User: ben},
		"a priority that there isn't":     {User: ben, Title: "Hello", Priority: pushMessageWord("urgent")},
		"a time of more than 28 days":     {User: ben, Title: "Hello", TTL: 28*24*time.Hour + time.Second},
		"a time that is over":             {User: ben, Title: "Hello", TTL: -time.Hour},
		"a time that has just been over":  {User: ben, Title: "Hello", TTL: -time.Millisecond},
		"a device that nobody registered": {Device: strings.Repeat("0", 32), Title: "Hello"},
	} {
		if id, err := w.service().SendMessage(ctx, m); err == nil || id != "" {
			t.Errorf("a message with %s was sent: id %q, %v", name, id, err)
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
	if _, err := w.service().SendMessage(context.Background(), flyerbase.Message{User: uid, Title: "Jazz night"}); err != nil {
		t.Errorf("a message with one target: %v", err)
	}
}

// TestPushMessageImports: the SDK still brings nothing but the standard library to a program that uses it.
func TestPushMessageImports(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(gotoken.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		files++
		for _, imp := range f.Imports {
			if path, _ := strconv.Unquote(imp.Path.Value); strings.Contains(strings.Split(path, "/")[0], ".") {
				t.Errorf("%s imports %s", name, path)
			}
		}
	}
	if files == 0 {
		t.Fatal("there is no Go file here")
	}
}

// pushMessageImport is what an example on a page imports.
var pushMessageImport = regexp.MustCompile(`(?m)^import (\([^)]*\)|"[^"]*")$`)

// TestPushMessageDocs: the SDK's page has an example of both calls, and it is Go that would be sent.
func TestPushMessageDocs(t *testing.T) {
	page, err := os.ReadFile("../../../docs/sdk-go.md")
	if err != nil {
		t.Fatal(err)
	}
	var examples []*ast.File
	for i, block := range strings.Split(string(page), "```") {
		code, ok := strings.CutPrefix(block, "go\n")
		if !ok || i%2 == 0 || !strings.Contains(code, ".SendMessage(") {
			continue
		}
		if !strings.Contains("\n"+code, "\npackage ") { // a few lines, and not a whole program
			code = "package p\nfunc f() {\n" + pushMessageImport.ReplaceAllString(code, "") + "\n}"
		}
		f, err := parser.ParseFile(gotoken.NewFileSet(), "example.go", code, 0)
		if err != nil {
			t.Fatalf("the example isn't Go: %v", err)
		}
		examples = append(examples, f)
	}
	if len(examples) == 0 {
		t.Fatal("docs/sdk-go.md has no Go example that calls SendMessage")
	}
	if !strings.Contains(string(page), ".MessageReceipts(") && !strings.Contains(string(page), "`MessageReceipts") {
		t.Error("docs/sdk-go.md doesn't say how to ask who got a message")
	}
	look := func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if typ, ok := lit.Type.(*ast.SelectorExpr); !ok || typ.Sel.Name != "Message" {
			return true
		}
		targets := 0
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				t.Error("the example's message doesn't name its fields")
				continue
			}
			switch key := fmt.Sprint(kv.Key); key {
			case "User", "Topic", "Device":
				targets++
			case "Title", "Body", "Data", "Priority", "TTL":
			default:
				t.Errorf("the example's message has %s, which there isn't", key)
			}
		}
		if targets > 1 {
			t.Errorf("the example's message names %d targets", targets)
		}
		return true
	}
	for _, f := range examples {
		ast.Inspect(f, look)
	}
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
