package auth_test

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

func TestEventDelegation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.js.CreateStream(ctx, jetstream.StreamConfig{Name: "FB_ACME_DEV_STORAGE", Subjects: []string{"fb.acme.dev.bucket.>"}}); err != nil {
		t.Fatal(err)
	}
	e.svc.Events = auth.JetStreamEvents{JS: e.js, Streams: []string{"FB_ACME_DEV_STORAGE"}}
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))

	put := func(ev *event.Event) uint64 {
		raw, _ := json.Marshal(ev)
		ack, err := e.js.Publish(ctx, "fb.acme.dev.bucket.uploads.obj.x", raw)
		if err != nil {
			t.Fatal(err)
		}
		return ack.Sequence
	}
	upload, _ := event.New(event.ObjectFinalized, "buckets/uploads/objects/flyers/u1/a.png",
		event.Origin{Source: "//storage", AuthType: event.AuthUser, AuthID: user.UID}, nil)
	seq := put(upload)

	exchange := func(want int, token, sa string) *auth.Token {
		return e.call("/v1/token", want, url.Values{
			"grant_type": {auth.GrantTokenExchange}, "subject_token": {token}, "subject_token_type": {auth.TokenTypeEvent},
			"actor_token": {e.cluster.token(t, sa, "flyerbase-auth", nil)}, "actor_token_type": {auth.TokenTypeJWT},
		}, "", "")
	}

	tok := exchange(200, auth.EventSubjectToken(seq, upload.ID), sa1)
	c, _ := payload(t, tok.AccessToken)
	if c.OnBehalfOf != user.UID || c.Hops != 1 || c.Kind != auth.KindAgent || c.Subject != "extractor" ||
		c.Scope != "flyers:read events:write calendar:read" || time.Until(c.Expiry.Time()) > auth.EventTokenTTL {
		t.Fatalf("claims: %+v", c)
	}
	if p := principal(t, tok.AccessToken); p.OnBehalfOf != user.UID || p.Hops != 1 || len(p.Scopes) != 3 {
		t.Fatalf("principal: %+v", p)
	}

	// After the user is signed out everywhere, a token from before is refused, and
	// agents can still react to what the user did.
	out, err := e.svc.Dir.SignOut(ctx, user.UID, time.Now, event.Origin{AuthType: event.AuthSystem, AuthID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if p := principal(t, tok.AccessToken); !p.AuthTime.Before(out) {
		t.Fatalf("a token from before counts from %s, after the sign-out at %s", p.AuthTime, out)
	}
	if p := principal(t, exchange(200, auth.EventSubjectToken(seq, upload.ID), sa1).AccessToken); p.AuthTime.Before(out) {
		t.Fatalf("a token from after it counts from %s, before the sign-out at %s", p.AuthTime, out)
	}

	// The id must match what is at that sequence.
	exchange(403, auth.EventSubjectToken(seq, "made-up"), sa1)
	// Only agents registered for this event type.
	exchange(403, auth.EventSubjectToken(seq, upload.ID), sa2)
	exchange(400, "garbage", sa1)

	// A system event delegates nobody's authority.
	sys, _ := event.New(event.ObjectFinalized, "x", event.Origin{Source: "//x", AuthType: event.AuthSystem}, nil)
	exchange(403, auth.EventSubjectToken(put(sys), sys.ID), sa1)

	// An agent's event delegates the user it acted for, one hop deeper,
	// within the hop limit (2 here).
	byAgent, _ := event.CausedBy(upload, event.ObjectFinalized, "x",
		event.Origin{Source: "//x", AuthType: event.AuthAgent, AuthID: "other", AgentRevision: "r", OnBehalfOf: user.UID}, nil)
	t2 := exchange(200, auth.EventSubjectToken(put(byAgent), byAgent.ID), sa1)
	if c2, _ := payload(t, t2.AccessToken); c2.OnBehalfOf != user.UID || c2.Hops != 2 {
		t.Fatalf("chained: %+v", c2)
	}
	deeper, _ := event.CausedBy(byAgent, event.ObjectFinalized, "x",
		event.Origin{Source: "//x", AuthType: event.AuthAgent, AuthID: "other", AgentRevision: "r", OnBehalfOf: user.UID}, nil)
	exchange(403, auth.EventSubjectToken(put(deeper), deeper.ID), sa1)
}
