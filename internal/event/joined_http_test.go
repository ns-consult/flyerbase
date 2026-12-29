package event_test

import (
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
)

func joinedEvent(t *testing.T, id string, size int) *event.Event {
	t.Helper()
	e, err := event.New(event.DocumentCreated, "documents/items/a", event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"}, event.DocumentData{New: map[string]any{"a": 1}})
	if err != nil {
		t.Fatal(err)
	}
	e.TransactionID, e.TransactionSize = id, size
	return e
}

// joinedGet sends a request to a server that reads its event, as an agent does.
func joinedGet(t *testing.T, req *http.Request) (got *event.Event, err error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got, err = event.FromHTTP(r) }))
	defer srv.Close()
	u := *req.URL
	u.Scheme, u.Host = "http", strings.TrimPrefix(srv.URL, "http://")
	req.URL = &u
	res, failed := http.DefaultClient.Do(req)
	if failed != nil {
		t.Fatal(failed)
	}
	_ = res.Body.Close()
	return got, err
}

// An event keeps its transaction on the way from the dispatcher to a program in Go, and from Go to Go.
func TestJoinedOverHTTP(t *testing.T) {
	for _, c := range []struct {
		id   string
		size int
	}{{"tx-" + strconv.FormatUint(rand.Uint64(), 36), 2 + rand.IntN(498)}, {"01JOINED", 1}, {"", 0}} {
		e := joinedEvent(t, c.id, c.size)
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		sent, err := dispatch.BinaryRequest(t.Context(), "http://agent.test/", raw)
		if err != nil {
			t.Fatal(err)
		}
		plain, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://agent.test/", strings.NewReader(string(e.Data)))
		event.ToHTTP(e, plain)
		whole, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://agent.test/", strings.NewReader(string(raw)))
		whole.Header.Set("Content-Type", "application/cloudevents+json")
		for how, req := range map[string]*http.Request{"from the dispatcher": sent, "with ToHTTP": plain, "as one JSON value": whole} {
			if c.id == "" && (len(req.Header.Values("Ce-Transactionid")) > 0 || len(req.Header.Values("Ce-Transactionsize")) > 0) {
				t.Errorf("%s: an event of no transaction has headers of one: %v", how, req.Header)
			}
			got, err := joinedGet(t, req)
			if err != nil {
				t.Errorf("%s, transaction %q of %d: %v", how, c.id, c.size, err)
				continue
			}
			if got.TransactionID != c.id || got.TransactionSize != c.size || got.ID != e.ID || got.Hops != e.Hops || string(got.Data) != string(e.Data) {
				t.Errorf("%s: got transaction %q of %d in %+v, want %q of %d", how, got.TransactionID, got.TransactionSize, got, c.id, c.size)
			}
		}
	}
}

// A size that isn't a whole number above 0 is refused, as other numbers are.
func TestJoinedSizeOverHTTP(t *testing.T) {
	for size, fine := range map[string]bool{"3": true, "500": true, "x": false, "3x": false, "2.5": false, "two": false, "-1": false, "-500": false, "+3": false, "0": false, "0x2": false, "1e2": false, "3, 4": false, "99999999999999999999999": false} {
		e := joinedEvent(t, "tx", 3)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://agent.test/", io.NopCloser(strings.NewReader(string(e.Data))))
		event.ToHTTP(e, req)
		req.Header.Set("Ce-Transactionid", "tx")
		req.Header.Set("Ce-Transactionsize", size)
		got, err := joinedGet(t, req)
		if fine && (err != nil || strconv.Itoa(got.TransactionSize) != size) {
			t.Errorf("a size of %q: %+v, %v, want it taken", size, got, err)
		}
		if !fine && !errors.Is(err, event.ErrInvalid) {
			t.Errorf("a size of %q: %v, want an ErrInvalid", size, err)
		}
	}
}
