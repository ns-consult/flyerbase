package messaging

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var origin = event.Origin{Source: "//test", AuthType: event.AuthWorkload, AuthID: "tester"}

func setup(t *testing.T) Env {
	t.Helper()
	_, js := testenv.NATS(t)
	e := Env{JS: js, Project: "demo", Env: "dev", Source: "//flyerbase/projects/demo/envs/dev/messaging"}
	if err := e.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		eventtest.CheckStream(t, js, e.RegistryStream(), nil)
		eventtest.CheckStream(t, js, e.MessagesStream(), nil)
	})
	return e
}

// fakeProvider records deliveries and fails by token value.
type fakeProvider struct {
	mu    sync.Mutex
	got   []Delivery
	calls map[string]int
	fail  map[string]error // token -> error to return
	flaky map[string]int   // token -> transient failures before success
}

func (p *fakeProvider) Send(_ context.Context, d Delivery) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.calls == nil {
		p.calls = map[string]int{}
	}
	p.calls[d.Token.Token]++
	if err := p.fail[d.Token.Token]; err != nil {
		return err
	}
	if p.calls[d.Token.Token] <= p.flaky[d.Token.Token] {
		return errors.New("503 from provider")
	}
	p.got = append(p.got, d)
	return nil
}

func (p *fakeProvider) tokens() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, d := range p.got {
		out = append(out, d.Token.Token)
	}
	slices.Sort(out)
	return out
}

func TestRegistry(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.Register(ctx, "sms", "x", "", origin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad provider: %v", err)
	}
	a, err := e.Register(ctx, FCM, "tok-a", "alice", origin)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := e.Register(ctx, FCM, "tok-a", "alice", origin); err != nil || again.ID != a.ID {
		t.Fatalf("register again: %+v %v", again, err)
	}
	b, err := e.Register(ctx, WebPush, newBrowser(t, "https://push.example/b").token, "alice", origin)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := e.Register(ctx, APNs, "tok-c", "", origin)

	ids, err := e.UserTokens(ctx, "alice")
	slices.Sort(ids)
	want := []string{a.ID, b.ID}
	slices.Sort(want)
	if err != nil || !slices.Equal(ids, want) {
		t.Fatalf("alice's tokens: %v %v", ids, err)
	}
	// The device changes hands: it leaves alice and joins bob.
	if _, err := e.Register(ctx, FCM, "tok-a", "bob", origin); err != nil {
		t.Fatal(err)
	}
	if ids, _ := e.UserTokens(ctx, "alice"); !slices.Equal(ids, []string{b.ID}) {
		t.Fatalf("alice after the move: %v", ids)
	}
	if ids, _ := e.UserTokens(ctx, "bob"); !slices.Equal(ids, []string{a.ID}) {
		t.Fatalf("bob: %v", ids)
	}
	if ids, err := e.UserTokens(ctx, "nobody"); err != nil || len(ids) != 0 {
		t.Fatalf("nobody: %v %v", ids, err)
	}

	for _, id := range []string{a.ID, c.ID} {
		if err := e.Subscribe(ctx, "news", id, origin); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Subscribe(ctx, "news", strings.Repeat("0", 32), origin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("subscribe an unknown token: %v", err)
	}
	if err := e.Subscribe(ctx, "news", "a.>", origin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wildcard id: %v", err)
	}
	if _, err := e.Receipts(ctx, "x.>"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wildcard message id: %v", err)
	}
	if err := e.Subscribe(ctx, "bad topic", a.ID, origin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad topic: %v", err)
	}
	if err := e.Unsubscribe(ctx, "news", c.ID, origin); err != nil {
		t.Fatal(err)
	}
	if ids, _ := e.TopicMembers(ctx, "news"); !slices.Equal(ids, []string{a.ID}) {
		t.Fatalf("news: %v", ids)
	}
	if err := e.Unregister(ctx, a.ID, origin); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Token(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after unregister: %v", err)
	}
	if ids, _ := e.UserTokens(ctx, "bob"); len(ids) != 0 {
		t.Fatalf("bob after unregister: %v", ids)
	}
}

func TestCheck(t *testing.T) {
	n := &Notification{Title: "hi"}
	for name, m := range map[string]Message{
		"no target":   {Notification: n},
		"two targets": {Topic: "a", UID: "u", Notification: n},
		"no content":  {Topic: "a"},
		"bad topic":   {Topic: "a b", Notification: n},
		"priority":    {Topic: "a", Notification: n, Priority: "urgent"},
		"ttl":         {Topic: "a", Notification: n, TTLSeconds: -1},
		"too big":     {Topic: "a", Data: map[string]string{"x": string(make([]byte, MaxPayload))}},
	} {
		if err := m.Check(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := (&Message{UID: "u", Data: map[string]string{"k": "v"}}).Check(); err != nil {
		t.Fatal(err)
	}
}

func TestWorker(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fcm := &fakeProvider{
		fail:  map[string]error{"gone": ErrUnregistered, "bad": Permanent{errors.New("400 invalid argument")}},
		flaky: map[string]int{"flaky": 2},
	}
	w := &Worker{Env: e, Providers: map[string]Provider{FCM: fcm}, Backoff: time.Millisecond}
	go func() { _ = w.Run(ctx) }()

	reg := map[string]*Registration{}
	for _, tok := range []string{"ok", "gone", "bad", "flaky"} {
		r, err := e.Register(ctx, FCM, tok, "", origin)
		if err != nil {
			t.Fatal(err)
		}
		reg[tok] = r
		if err := e.Subscribe(ctx, "news", r.ID, origin); err != nil {
			t.Fatal(err)
		}
	}
	apns, _ := e.Register(ctx, APNs, "no-provider", "carol", origin)
	_ = e.Subscribe(ctx, "news", apns.ID, origin)

	id, err := e.Send(ctx, Message{Topic: "news", Notification: &Notification{Title: "Flyer", Body: "Jazz night"}}, origin)
	if err != nil {
		t.Fatal(err)
	}
	rcs := waitReceipts(t, e, id, 5)
	byToken := map[string]Receipt{}
	for _, rc := range rcs {
		byToken[rc.TokenID] = rc
	}
	if rc := byToken[reg["ok"].ID]; rc.Error != "" || rc.Attempts != 1 {
		t.Errorf("ok: %+v", rc)
	}
	if rc := byToken[reg["flaky"].ID]; rc.Error != "" || rc.Attempts != 3 {
		t.Errorf("flaky: %+v", rc)
	}
	if rc := byToken[reg["bad"].ID]; rc.Error == "" || rc.Attempts != 1 || rc.Unregistered {
		t.Errorf("bad: %+v", rc)
	}
	if rc := byToken[reg["gone"].ID]; !rc.Unregistered || rc.Attempts != 1 {
		t.Errorf("gone: %+v", rc)
	}
	if rc := byToken[apns.ID]; rc.Error == "" || rc.Provider != APNs || rc.UID != "carol" {
		t.Errorf("no provider: %+v", rc)
	}
	if _, err := e.Token(ctx, reg["gone"].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("gone token still registered: %v", err)
	}
	if got := fcm.tokens(); !slices.Equal(got, []string{"flaky", "ok"}) {
		t.Fatalf("delivered to %v", got)
	}

	// The unregistered token is skipped on the next send, with no receipt;
	// a send to a user reaches only that user's devices.
	id2, err := e.Send(ctx, Message{Topic: "news", Data: map[string]string{"k": "v"}}, origin)
	if err != nil {
		t.Fatal(err)
	}
	if rcs := waitReceipts(t, e, id2, 4); len(rcs) != 4 {
		t.Fatalf("second send: %+v", rcs)
	}
	dave, _ := e.Register(ctx, FCM, "dave-phone", "dave", origin)
	id3, _ := e.Send(ctx, Message{UID: "dave", Data: map[string]string{"k": "v"}}, origin)
	if rcs := waitReceipts(t, e, id3, 1); rcs[0].TokenID != dave.ID || rcs[0].Error != "" {
		t.Fatalf("user send: %+v", rcs)
	}
	if _, err := e.Send(ctx, Message{Topic: "news"}, origin); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty message: %v", err)
	}
}

func waitReceipts(t *testing.T, e Env, id string, n int) []Receipt {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rcs, err := e.Receipts(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if len(rcs) >= n {
			time.Sleep(100 * time.Millisecond)
			if more, _ := e.Receipts(context.Background(), id); len(more) != n {
				t.Fatalf("receipts: got %d, want %d: %+v", len(more), n, more)
			}
			return rcs
		}
		if time.Now().After(deadline) {
			t.Fatalf("receipts for %s: %d of %d: %+v", id, len(rcs), n, rcs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
