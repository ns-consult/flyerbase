package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var eraser = event.Origin{AuthType: event.AuthSystem, AuthID: "flyerbase-erasure"}

// EraseUser leaves only userDeleted on the user subject and removes the
// user's links, so the same Google account signs up as a new user; bob is
// untouched.
func TestEraseUser(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	d := &Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if r, err := d.EraseUser(ctx, "u1", eraser, time.Second); err != nil || r.Deleted {
		t.Fatalf("no stream: %+v %v", r, err)
	}
	if err := d.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	g1 := ProviderLink{Issuer: "https://accounts.google.com", Subject: "g-ann"}
	g2 := ProviderLink{Issuer: "https://github.com", Subject: "gh-ann"}
	by := event.Origin{AuthType: event.AuthUser, AuthID: "u1"}
	if err := d.Create(ctx, &User{UID: "u1", Providers: []ProviderLink{g1}, Email: "ann@example.com", CreatedAt: time.Now()}, by); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Link(ctx, "u1", g2, "", by); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetClaims(ctx, "u1", []string{"editor"}, nil, by); err != nil {
		t.Fatal(err)
	}
	bob := ProviderLink{Issuer: "https://accounts.google.com", Subject: "g-bob"}
	if err := d.Create(ctx, &User{UID: "u2", Providers: []ProviderLink{bob}, CreatedAt: time.Now()}, by); err != nil {
		t.Fatal(err)
	}

	r, err := d.EraseUser(ctx, "u1", eraser, time.Second)
	// created, linked, updated + two links.
	if err != nil || !r.Deleted || r.Removed != 5 {
		t.Fatalf("erase: %+v %v", r, err)
	}
	if _, err := d.Get(ctx, "u1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("u1: %v", err)
	}
	if _, err := d.ByProvider(ctx, g1); !errors.Is(err, ErrNotFound) {
		t.Errorf("g1: %v", err)
	}
	if u, err := d.ByProvider(ctx, bob); err != nil || u.UID != "u2" {
		t.Errorf("bob: %+v %v", u, err)
	}
	st, _ := js.Stream(ctx, d.Stream())
	info, err := st.Info(ctx, jetstream.WithSubjectFilter(">"))
	if err != nil {
		t.Fatal(err)
	}
	user := subject.AuthUser("acme", "dev", "u1")
	if info.State.Subjects[user] != 1 || len(info.State.Subjects) != 3 { // u1's userDeleted, u2 and bob's link
		t.Errorf("subjects %v", info.State.Subjects)
	}
	m, err := st.GetLastMsgForSubject(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	eventtest.CheckRaw(t, m.Data)
	var ev event.Event
	_ = json.Unmarshal(m.Data, &ev)
	var data map[string]any
	if ev.Type != event.UserDeleted || json.Unmarshal(ev.Data, &data) != nil || len(data) != 2 || data["uid"] != "u1" {
		t.Errorf("last event %s %s", ev.Type, ev.Data)
	}
	// The same Google account signs up again as a new user.
	if err := d.Create(ctx, &User{UID: "u3", Providers: []ProviderLink{g1}, CreatedAt: time.Now()}, by); err != nil {
		t.Fatalf("sign up again: %v", err)
	}
	if r, err := d.EraseUser(ctx, "u1", eraser, time.Second); err != nil || r.Deleted || r.Removed != 0 {
		t.Errorf("again: %+v %v", r, err)
	}
}

func TestEraseUserWaitsForReaders(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	d := &Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := d.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.Create(ctx, &User{UID: "u1", CreatedAt: time.Now()}, eraser); err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateConsumer(ctx, d.Stream(), jetstream.ConsumerConfig{Durable: "slow", AckPolicy: jetstream.AckExplicitPolicy}); err != nil {
		t.Fatal(err)
	}
	r, err := d.EraseUser(ctx, "u1", eraser, 200*time.Millisecond)
	if !errors.Is(err, ErrReadersBehind) || !r.Deleted {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := d.Get(ctx, "u1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted user readable: %v", err)
	}
}

// A link owned by a configured Keycloak realm has its Keycloak user deleted
// before the scrub; if Keycloak fails, the links stay for the retry.
func TestEraseUserDeletesKeycloakUser(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	var deleted []string
	fail := true
	kc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/realms/demo-dev/protocol/openid-connect/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("client_secret") != "s3cret" {
				http.Error(w, "bad client", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"tok"}`))
		case r.Method == http.MethodDelete && r.Header.Get("Authorization") == "Bearer tok":
			if fail {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	}))
	defer kc.Close()
	up := &KeycloakAdmin{Issuer: kc.URL + "/realms/demo-dev", ClientID: "flyerbase-erasure", ClientSecret: "s3cret"}

	d := &Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := d.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	kcLink := ProviderLink{Issuer: up.Issuer, Subject: "kc-ann"}
	other := ProviderLink{Issuer: "https://accounts.google.com", Subject: "g-ann"}
	if err := d.Create(ctx, &User{UID: "u1", Providers: []ProviderLink{kcLink}, CreatedAt: time.Now()}, eraser); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Link(ctx, "u1", other, "", eraser); err != nil {
		t.Fatal(err)
	}
	if _, err := d.EraseUser(ctx, "u1", eraser, time.Second, up); err == nil {
		t.Fatal("erase with Keycloak down succeeded")
	}
	st, _ := js.Stream(ctx, d.Stream())
	if _, err := st.GetLastMsgForSubject(ctx, subject.AuthLink("acme", "dev", kcLink.Issuer, kcLink.Subject)); err != nil {
		t.Fatalf("link scrubbed before Keycloak deleted the user: %v", err)
	}
	fail = false
	r, err := d.EraseUser(ctx, "u1", eraser, time.Second, up)
	if err != nil || r.Upstream != 1 || r.Removed != 4 {
		t.Fatalf("retry: %+v %v", r, err)
	}
	if len(deleted) != 1 || deleted[0] != "/admin/realms/demo-dev/users/kc-ann" {
		t.Errorf("deleted %v", deleted)
	}
}

// A provider that was taken off somebody once has several events.
func TestEraseUserForgetsAnUnlinkedProvider(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := t.Context()
	d := &Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := d.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	g := ProviderLink{Issuer: "https://accounts.google.com", Subject: "g-ann"}
	if err := d.Create(ctx, &User{UID: "u1", Providers: []ProviderLink{g}, CreatedAt: time.Now()}, eraser); err != nil {
		t.Fatal(err)
	}
	if err := d.Unlink(ctx, "u1", g, eraser); err != nil {
		t.Fatal(err)
	}
	if _, err := d.EraseUser(ctx, "u1", eraser, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := d.Create(ctx, &User{UID: "u2", Providers: []ProviderLink{g}, CreatedAt: time.Now()}, eraser); err != nil {
		t.Errorf("sign up again: %v", err)
	}
}

// An address that somebody claimed and got no user for is free again, but not
// while they may still be at it.
func TestAbandonedAddress(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := t.Context()
	d := &Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := d.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for uid, c := range map[string]struct {
		age  time.Duration
		free bool
	}{"dead": {10 * time.Minute, true}, "busy": {time.Minute, false}, "there": {time.Hour, false}} {
		l := addressLink(uid + "@example.com")
		ev, err := d.event(event.IdentityLinked, uid, eraser, linkData{UID: uid})
		if err != nil {
			t.Fatal(err)
		}
		ev.Time = time.Now().Add(-c.age)
		b, _ := json.Marshal(ev)
		if _, err := js.Publish(ctx, subject.AuthLink("acme", "dev", l.Issuer, l.Subject), b); err != nil {
			t.Fatal(err)
		}
		if uid == "there" {
			if err := d.put(ctx, event.UserCreated, &User{UID: uid}, 0, eraser); err != nil {
				t.Fatal(err)
			}
		}
		if free, err := d.releaseAbandoned(ctx, l); err != nil || free != c.free {
			t.Errorf("%s: %v %v", uid, free, err)
		}
		if err := d.claim(ctx, l, "next", eraser); (err == nil) != c.free {
			t.Errorf("%s: claimed by the next: %v", uid, err)
		}
	}
}
