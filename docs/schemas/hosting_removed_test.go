package schemas_test

import (
	"encoding/json"
	"errors"
	"maps"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/ns-consult/flyerbase/docs/schemas"
)

// The event of a channel that was taken down has a schema, which says what is in it and that
// nothing else is, and it goes to the channels' own subjects.
func TestHostingRemovedSchema(t *testing.T) {
	const typ = "dev.flyerbase.hosting.v1.removed"
	with := func(data any) error {
		t.Helper()
		ev := map[string]any{
			"specversion": "1.0", "id": "x", "type": typ, "source": "//s", "time": "2026-12-17T11:40:02Z",
			"dataschema": "https://flyerbase.dev/schemas/events/hosting.v1.removed.schema.json",
			"authtype":   "system", "correlationid": "x", "hops": 0, "data": data,
		}
		if data == "missing" {
			delete(ev, "data")
		}
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		return schemas.Validate(b)
	}
	check := func(change map[string]any) error {
		t.Helper()
		data := map[string]any{"site": "www", "channel": "pr-12", "previousRelease": "r-20261220-01"}
		maps.Copy(data, change)
		maps.DeleteFunc(data, func(_ string, v any) bool { return v == "missing" })
		return with(data)
	}
	if err := check(nil); err != nil {
		t.Errorf("a channel taken down: %v", err)
	}
	for _, field := range []string{"site", "channel", "previousRelease"} {
		for _, v := range []any{"missing", "", nil, 7, true, []string{"www"}, map[string]any{field: "www"}} {
			if err := check(map[string]any{field: v}); !errors.Is(err, schemas.ErrInvalid) {
				t.Errorf("the schema takes %v as the %s", v, field)
			}
		}
	}
	for _, more := range []string{"release", "files", "rolledBackTo", "why", "Site", "", "x" + strconv.Itoa(rand.IntN(1e6))} {
		for _, v := range []any{"r-20261220-01", 7, nil} {
			if err := check(map[string]any{more: v}); !errors.Is(err, schemas.ErrInvalid) {
				t.Errorf("the schema takes a field %q with %v, which the event doesn't have", more, v)
			}
		}
	}
	for _, data := range []any{"missing", nil, "www", 7, true, []any{}, []any{map[string]any{"site": "www", "channel": "pr-12", "previousRelease": "r-20261220-01"}}, map[string]any{}} {
		if err := with(data); !errors.Is(err, schemas.ErrInvalid) {
			t.Errorf("the schema takes %v as the event's data", data)
		}
	}
	for subject, ok := range map[string]bool{
		"fb.acme.prod.hosting.www.pr-12": true, "fb.acme.prod.hosting.www": false, "fb.acme.prod.config.web": false,
		"fb.acme.prod.messages.send": false, "fb.acme.prod.storage.www.pr-12": false,
	} {
		if err := schemas.CheckSubject(typ, subject); (err == nil) != ok {
			t.Errorf("the event on %s: %v, want that it belongs there: %v", subject, err, ok)
		}
	}
}
