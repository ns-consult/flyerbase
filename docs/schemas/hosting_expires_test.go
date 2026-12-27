package schemas_test

import (
	"encoding/json"
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/docs/schemas"
)

// The event of a move says when the preview ends, if it does, and in one way only: a time in UTC,
// to the second. The events from before there were ends stay valid.
func TestHostingExpiresSchema(t *testing.T) {
	check := func(change func(data map[string]any)) error {
		t.Helper()
		data := map[string]any{"site": "www", "channel": "pr-12", "release": "r-20261220-01", "files": 42}
		change(data)
		b, err := json.Marshal(map[string]any{
			"specversion": "1.0", "id": "x", "type": "dev.flyerbase.hosting.v1.released", "source": "//s", "time": "2026-12-17T11:40:02Z",
			"dataschema": "https://flyerbase.dev/schemas/events/hosting.v1.released.schema.json",
			"authtype":   "system", "correlationid": "x", "hops": 0, "data": data,
		})
		if err != nil {
			t.Fatal(err)
		}
		return schemas.Validate(b)
	}
	if err := check(func(map[string]any) {}); err != nil {
		t.Errorf("a release without an end: %v", err)
	}
	ends := []string{"2027-01-03T08:00:00Z", "2026-12-31T23:59:59Z", "2028-02-29T00:00:00Z", "9999-12-31T23:59:59Z"}
	for range 40 { // any second until the year 9999
		ends = append(ends, time.Unix(1798963200+rand.Int64N(251_600_000_000), 0).UTC().Format("2006-01-02T15:04:05Z"))
	}
	for _, end := range ends {
		if err := check(func(data map[string]any) { data["expires"] = end }); err != nil {
			t.Errorf("a preview that ends at %s: %v", end, err)
		}
		for _, field := range []string{"expiresAt", "Expires", "ends"} {
			if err := check(func(data map[string]any) { data[field] = end }); !errors.Is(err, schemas.ErrInvalid) {
				t.Errorf("the schema takes a field %q, which the event doesn't have", field)
			}
		}
	}
	for _, end := range []any{
		"", nil, 1798963200, true, []string{"2027-01-03T08:00:00Z"}, "7d", "604800", "2027-01-03", "2027-01-03T08:00:00", "2027-01-03 08:00:00Z",
		"2027-01-03T08:00:00+01:00", "2027-01-03T08:00:00.5Z", "2027-01-03T08:00:00Z ", "x2027-01-03T08:00:00Z",
	} {
		if err := check(func(data map[string]any) { data["expires"] = end }); !errors.Is(err, schemas.ErrInvalid) {
			t.Errorf("the schema takes the end %#v", end)
		}
	}
}
