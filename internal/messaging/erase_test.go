package messaging

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
)

// EraseUser removes alice's tokens, their topic memberships and every
// alice link, tombstones too, and leaves a token that moved to bob, bob's
// links and anonymous tokens alone.
func TestEraseUser(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if n, err := (Env{JS: e.JS, Project: "none", Env: "x"}).EraseUser(ctx, "alice"); err != nil || n != 0 {
		t.Fatalf("no messaging: %d %v", n, err)
	}
	a, _ := e.Register(ctx, FCM, "tok-a", "alice", origin)
	b, _ := e.Register(ctx, FCM, "tok-b", "alice", origin)
	moved, _ := e.Register(ctx, FCM, "tok-m", "alice", origin)
	if _, err := e.Register(ctx, FCM, "tok-m", "bob", origin); err != nil { // leaves an alice tombstone
		t.Fatal(err)
	}
	anon, _ := e.Register(ctx, FCM, "tok-n", "", origin)
	for _, id := range []string{a.ID, moved.ID, anon.ID} {
		if err := e.Subscribe(ctx, "news", id, origin); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Subscribe(ctx, "sports", a.ID, origin); err != nil {
		t.Fatal(err)
	}

	n, err := e.EraseUser(ctx, "alice")
	// 3 alice links (a, b, the moved tombstone) + 2 tokens + 2 topic memberships.
	if err != nil || n != 7 {
		t.Fatalf("erased %d, want 7: %v", n, err)
	}
	for _, id := range []string{a.ID, b.ID} {
		if _, err := e.Token(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("token %s: %v", id, err)
		}
	}
	if r, err := e.Token(ctx, moved.ID); err != nil || r.UID != "bob" {
		t.Errorf("moved token: %+v %v", r, err)
	}
	if ids, _ := e.UserTokens(ctx, "bob"); !slices.Equal(ids, []string{moved.ID}) {
		t.Errorf("bob's tokens %v", ids)
	}
	news, _ := e.TopicMembers(ctx, "news")
	slices.Sort(news)
	want := []string{moved.ID, anon.ID}
	slices.Sort(want)
	if !slices.Equal(news, want) {
		t.Errorf("news members %v, want %v", news, want)
	}
	st, err := e.JS.Stream(ctx, e.RegistryStream())
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Info(ctx, jetstream.WithSubjectFilter(">"))
	if err != nil {
		t.Fatal(err)
	}
	for s := range info.State.Subjects {
		if strings.Contains(s, ".alice.") {
			t.Errorf("left %s", s)
		}
	}
	if n, err := e.EraseUser(ctx, "alice"); err != nil || n != 0 {
		t.Errorf("again: %d %v", n, err)
	}
}
