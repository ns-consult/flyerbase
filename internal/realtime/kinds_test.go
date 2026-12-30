package realtime

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// A listener on one document tells the rules what kind a changed number is, as a read of
// it does: 1.0 is no whole number, although it is written like one.
func TestDocListenerKnowsKinds(t *testing.T) {
	f := newWhereverRTFixture(t, nil,
		`match /whole/{id} {`,
		`  allow get: if resource == null || resource.data.n is int;`,
		`  allow write: if true;`,
		`}`,
		`match /fraction/{id} {`,
		`  allow get: if resource == null || resource.data.n is float;`,
		`  allow write: if true;`,
		`}`,
	)
	tok := whereverToken(map[string]any{"sub": "alice"})
	h := f.api.Handler()
	set := func(path, types string) {
		t.Helper()
		body := `{"writes":[{"op":"set","path":"` + path + `","data":{"n":1}` + types + `}]}`
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/batch", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(dataapi.PayloadHeader, tok)
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, r); w.Code != http.StatusOK {
			t.Fatalf("set %s%s: HTTP %d %s", path, types, w.Code, w.Body)
		}
	}
	const double = `,"types":{"n":"double"}`
	for _, c := range []struct{ path, yes, no string }{{"whole/a", "", double}, {"fraction/a", double, ""}} {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://fixture/v1/listen?doc="+c.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set(dataapi.PayloadHeader, tok)
		resp, err := f.client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("listen to %s: HTTP %d", c.path, resp.StatusCode)
		}
		lines := bufio.NewScanner(resp.Body)
		next := func() string {
			for lines.Scan() {
				if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
					return data
				}
			}
			t.Fatalf("%s: the stream ended: %v", c.path, lines.Err())
			return ""
		}
		if first := next(); !strings.Contains(first, `"documents":[]`) {
			t.Fatalf("%s begins with %s", c.path, first)
		}
		for i, step := range []struct{ types, want string }{{c.yes, Added}, {c.no, Removed}, {c.yes, Added}} {
			set(c.path, step.types)
			ev := next()
			var got Change
			if err := json.Unmarshal([]byte(ev), &got); err != nil || got.Type != step.want {
				t.Fatalf("%s, write %d: %s, want %q", c.path, i+1, ev, step.want)
			}
		}
	}
}
