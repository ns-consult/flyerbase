// Package eventtest checks events in tests against their schemas
// (docs/schemas), so a payload change that breaks the contract fails the
// test of the code that emits it.
package eventtest

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/docs/schemas"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Check fails t for each event that does not match the envelope schema or
// its type's data schema, or that fails event.Validate.
func Check(t testing.TB, evs ...*event.Event) {
	t.Helper()
	for _, e := range evs {
		if err := e.Validate(); err != nil {
			t.Errorf("%s %s: %v", e.Type, e.ID, err)
			continue
		}
		b, err := json.Marshal(e)
		if err != nil {
			t.Errorf("%s %s: %v", e.Type, e.ID, err)
			continue
		}
		if err := schemas.Validate(b); err != nil {
			t.Errorf("%s %s: %v\n%s", e.Type, e.ID, err, b)
		}
	}
}

// CheckRaw is Check for structured-mode JSON, as read from a stream.
func CheckRaw(t testing.TB, raws ...[]byte) {
	t.Helper()
	for _, raw := range raws {
		var e event.Event
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Errorf("not an event: %v\n%s", err, raw)
			continue
		}
		Check(t, &e)
	}
}

// CheckStream validates every message on a JetStream stream as an event,
// and checks that its subject is on a channel of its type (schemas.Channels),
// skipping subjects that skip says are not events (nil: none). Call it in
// t.Cleanup after the stream exists, so it sees what the whole test wrote.
func CheckStream(t testing.TB, js jetstream.JetStream, stream string, skip func(subject string) bool) {
	t.Helper()
	CheckStreamFunc(t, js, stream, func(m *jetstream.RawStreamMsg) ([]byte, bool) {
		return m.Data, skip == nil || !skip(m.Subject)
	})
}

// CheckStreamFunc is CheckStream with a function that turns each stream
// message into the event consumers see, or says it is not one (false).
func CheckStreamFunc(t testing.TB, js jetstream.JetStream, stream string, as func(*jetstream.RawStreamMsg) ([]byte, bool)) {
	t.Helper()
	ctx := context.Background()
	st, err := js.Stream(ctx, stream)
	if err != nil {
		t.Errorf("stream %s: %v", stream, err)
		return
	}
	info, err := st.Info(ctx)
	if err != nil {
		t.Errorf("stream %s: %v", stream, err)
		return
	}
	n := 0
	for seq := info.State.FirstSeq; info.State.Msgs > 0 && seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(ctx, seq)
		if err != nil {
			continue // deleted
		}
		raw, ok := as(m)
		if !ok {
			continue
		}
		CheckRaw(t, raw)
		var e struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &e) == nil {
			if err := schemas.CheckSubject(e.Type, m.Subject); err != nil {
				t.Errorf("%s seq %d: %v", stream, seq, err)
			}
		}
		n++
	}
	t.Logf("%s: checked %d events against their schemas", stream, n)
}
