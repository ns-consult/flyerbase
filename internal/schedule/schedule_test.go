package schedule

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestValidate(t *testing.T) {
	ok := []Spec{
		{Name: "nightly", Cron: "0 0 2 * * *", TimeZone: "America/New_York"},
		{Name: "hourly", Cron: "@hourly"},
		{Name: "fn-tick_1", Every: "15m"},
	}
	for _, s := range ok {
		if err := s.Validate(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
	bad := []Spec{
		{Name: "Bad.Name", Every: "1m"},
		{Name: "both", Cron: "@daily", Every: "1m"},
		{Name: "neither"},
		{Name: "fast", Every: "500ms"},
		{Name: "five", Cron: "0 2 * * *"},
		{Name: "zone", Cron: "@daily", TimeZone: "Mars/Olympus"},
		{Name: "every-zone", Every: "1m", TimeZone: "UTC"},
	}
	for _, s := range bad {
		if s.Validate() == nil {
			t.Errorf("%+v should fail", s)
		}
	}
}

func fired(t *testing.T, js jetstream.JetStream, e Env, name string) jetstream.Consumer {
	t.Helper()
	c, err := js.OrderedConsumer(context.Background(), e.Stream(), jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{e.FiredSubject(name)}, DeliverPolicy: jetstream.DeliverNewPolicy})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestApplyFiresReplacesAndRemoves(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	e := Env{JS: js, Project: "demo", Env: "dev"}
	if err := e.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	// Fired copies, as the dispatcher stamps them; definitions are templates.
	t.Cleanup(func() {
		eventtest.CheckStreamFunc(t, js, e.Stream(), func(m *jetstream.RawStreamMsg) ([]byte, bool) {
			if !strings.HasPrefix(m.Subject, e.prefix()+".fired.") {
				return nil, false
			}
			return Stamp(m.Header, m.Data, m.Sequence, m.Time), true
		})
	})
	if err := e.Apply(ctx, []Spec{{Name: "tick", Every: "1s"}}); err != nil {
		t.Fatal(err)
	}
	c := fired(t, js, e, "tick")
	var ids []string
	for range 2 {
		m, err := c.Next(jetstream.FetchMaxWait(5 * time.Second))
		if err != nil {
			t.Fatal(err)
		}
		md, _ := m.Metadata()
		raw := Stamp(m.Headers(), m.Data(), md.Sequence.Stream, md.Timestamp)
		var ev event.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type != event.ScheduleFired || ev.Subject != "schedules/tick" || ev.CorrelationID != ev.ID {
			t.Errorf("event %+v", ev)
		}
		if d := ev.Time.Sub(md.Timestamp); d > time.Millisecond || d < -time.Millisecond {
			t.Errorf("time %s, fired at %s", ev.Time, md.Timestamp)
		}
		ids = append(ids, ev.ID)
	}
	if ids[0] == ids[1] {
		t.Errorf("two firings share id %s", ids[0])
	}

	// Applying the same spec again changes nothing: no new definition.
	s, _ := js.Stream(ctx, e.Stream())
	before, _ := s.GetLastMsgForSubject(ctx, e.defSubject("tick"))
	if err := e.Apply(ctx, []Spec{{Name: "tick", Every: "1s"}}); err != nil {
		t.Fatal(err)
	}
	after, _ := s.GetLastMsgForSubject(ctx, e.defSubject("tick"))
	if before.Sequence != after.Sequence {
		t.Errorf("an unchanged schedule was republished: %d then %d", before.Sequence, after.Sequence)
	}

	// Removing it stops the firings.
	if err := e.Apply(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetLastMsgForSubject(ctx, e.defSubject("tick")); err == nil {
		t.Error("the definition should be purged")
	}
	c = fired(t, js, e, "tick")
	if m, err := c.Next(jetstream.FetchMaxWait(2500 * time.Millisecond)); err == nil {
		t.Errorf("fired after removal: %s", m.Data())
	}
}

func TestStampLeavesOtherMessages(t *testing.T) {
	raw := []byte(`{"id":"a"}`)
	if got := Stamp(nats.Header{}, raw, 5, time.Now()); string(got) != string(raw) {
		t.Errorf("stamped a message that is not a fired schedule: %s", got)
	}
}
