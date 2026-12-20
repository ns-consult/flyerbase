// Package eventtest checks events in tests against their schemas
// (docs/schemas), so a payload change that breaks the contract fails the
// test of the code that emits it.
package eventtest

import (
	"encoding/json"
	"testing"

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
