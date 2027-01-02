package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	cloudevents "github.com/cloudevents/sdk-go/v2"
)

var eventHeaders = map[string]string{
	"ce-specversion": "1.0", "ce-id": "01MA26QH58CQ8NBNTF9KGEM51Z", "ce-source": "//flyerbase/projects/demo/envs/dev/databases/default",
	"ce-type": "dev.flyerbase.document.v1.created", "ce-subject": "documents/events/e1",
	"ce-authtype": "user", "ce-authid": "alice", "ce-hops": "2", "ce-correlationid": "01MA26QH58CQ8NBNTF9KGEM000",
	"Content-Type": "application/json",
}

// post sends a binary-mode CloudEvent, as the dispatcher does, plus extra
// headers.
func post(t *testing.T, srv *httptest.Server, body string, extra map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
	for k, v := range eventHeaders {
		req.Header.Set(k, v)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func serve(t *testing.T, api *DataAPI, h handler) *httptest.Server {
	t.Helper()
	p, err := cloudevents.NewHTTP()
	if err != nil {
		t.Fatal(err)
	}
	rh, err := cloudevents.NewHTTPReceiveHandler(context.Background(), p, receiver(api, h))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(rh)
	t.Cleanup(srv.Close)
	return srv
}

func TestHandle(t *testing.T) {
	srv := serve(t, nil, handle)
	if resp := post(t, srv, `{"new": {"title": "Jazz night"}}`, nil); resp.StatusCode/100 != 2 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if resp := post(t, srv, `not json`, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad data: status %d, want 400 (dead letter)", resp.StatusCode)
	}
}

// fakeData is a Data API that records every request.
type fakeData struct {
	mu   sync.Mutex
	reqs []*http.Request
}

func (f *fakeData) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
	if r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(Doc{Path: "events/e1", Data: map[string]any{"title": "Jazz night"}, Version: 3})
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (f *fakeData) methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var m []string
	for _, r := range f.reqs {
		m = append(m, r.Method)
	}
	return m
}

// summarize reads the event and writes a summary document.
func summarize(ctx context.Context, e cloudevents.Event, db *Data) cloudevents.Result {
	doc, err := db.Get(ctx, "events/e1")
	if err != nil {
		return err
	}
	return db.Update(ctx, "summaries/e1", map[string]any{"title": doc.Data["title"], "seen": true})
}

func TestDryRunRecordsWrites(t *testing.T) {
	fake := &fakeData{}
	api := httptest.NewServer(fake)
	defer api.Close()
	client := &DataAPI{BaseURL: api.URL, Client: api.Client(), Token: func(context.Context) (string, error) { return "tok", nil }}
	srv := serve(t, client, summarize)

	resp := post(t, srv, `{}`, map[string]string{"ce-flyerbasedryrun": "true"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("ce-type"); got != dryRunType {
		t.Fatalf("ce-type %q, want %q", got, dryRunType)
	}
	b, _ := io.ReadAll(resp.Body)
	var out struct{ Writes []Write }
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	if len(out.Writes) != 1 || out.Writes[0].Method != http.MethodPatch || out.Writes[0].Path != "summaries/e1" || out.Writes[0].Mask != "seen,title" {
		t.Fatalf("writes %s", b)
	}
	if m := fake.methods(); len(m) != 1 || m[0] != http.MethodGet {
		t.Fatalf("Data API saw %v, want only the read", m)
	}
}

func TestDryRunRecordsCallsOutside(t *testing.T) {
	calls := 0
	pay := func(_ context.Context, _ cloudevents.Event, db *Data) cloudevents.Result {
		if !db.Outside(http.MethodPost, "https://ledger.example/entries", map[string]any{"cents": 1250}) {
			calls++
		}
		return cloudevents.ResultACK
	}
	srv := serve(t, nil, pay)
	b, _ := io.ReadAll(post(t, srv, `{}`, map[string]string{"ce-flyerbasedryrun": "true"}).Body)
	if want := `{"calls":[{"method":"POST","address":"https://ledger.example/entries","body":{"cents":1250}}],"writes":[]}`; strings.TrimSpace(string(b)) != want || calls != 0 {
		t.Fatalf("%d calls, answer %s, want %s", calls, b, want)
	}
	if resp := post(t, srv, `{}`, nil); resp.StatusCode/100 != 2 || resp.Header.Get("ce-type") != "" || calls != 1 {
		t.Fatalf("status %d type %q and %d calls, want one call", resp.StatusCode, resp.Header.Get("ce-type"), calls)
	}
}

func TestLiveRunWritesWithCause(t *testing.T) {
	fake := &fakeData{}
	api := httptest.NewServer(fake)
	defer api.Close()
	client := &DataAPI{BaseURL: api.URL, Client: api.Client(), Token: func(context.Context) (string, error) { return "tok", nil }}
	srv := serve(t, client, summarize)

	resp := post(t, srv, `{}`, nil)
	if resp.StatusCode/100 != 2 || resp.Header.Get("ce-type") != "" {
		t.Fatalf("status %d type %q, want 2xx and no reply event", resp.StatusCode, resp.Header.Get("ce-type"))
	}
	if m := fake.methods(); len(m) != 2 || m[1] != http.MethodPatch {
		t.Fatalf("Data API saw %v", m)
	}
	w := fake.reqs[1]
	for k, want := range map[string]string{
		"Authorization": "Bearer tok", "Ce-Causationid": "01MA26QH58CQ8NBNTF9KGEM51Z",
		"Ce-Correlationid": "01MA26QH58CQ8NBNTF9KGEM000", "Ce-Hops": "2",
	} {
		if got := w.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if got := w.URL.Query().Get("updateMask"); got != "seen,title" {
		t.Errorf("updateMask %q", got)
	}
}

// bodies is a Data API that has one document with a time and keeps the writes' bodies.
type bodies struct{ got []string }

func (b *bodies) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, `{"path":"events/e1","data":{"at":"2026-05-01T10:00:00.000000Z"},"types":{"at":"timestamp"},"version":3}`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	b.got = append(b.got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Ce-Causationid")+" "+string(body))
}

func TestWritesKeepTypes(t *testing.T) {
	fake := &bodies{}
	api := httptest.NewServer(fake)
	defer api.Close()
	client := &DataAPI{BaseURL: api.URL, Client: api.Client(), Token: func(context.Context) (string, error) { return "tok", nil }}
	copied := func(ctx context.Context, _ cloudevents.Event, db *Data) cloudevents.Result {
		doc, err := db.Get(ctx, "events/e1")
		if err != nil {
			return err
		}
		if err := db.Set(ctx, "copies/e1", doc.Data, doc.Types); err != nil {
			return err
		}
		return db.Update(ctx, "copies/e2", doc.Data, doc.Types)
	}
	srv := serve(t, client, copied)
	dry, _ := io.ReadAll(post(t, srv, `{}`, map[string]string{"ce-flyerbasedryrun": "true"}).Body)
	if want := `{"writes":[{"method":"PUT","path":"copies/e1","body":{"at":"2026-05-01T10:00:00.000000Z"},"types":{"at":"timestamp"}},` +
		`{"method":"PATCH","path":"copies/e2","updateMask":"at","body":{"at":"2026-05-01T10:00:00.000000Z"},"types":{"at":"timestamp"}}]}`; string(dry) != want {
		t.Errorf("dry run\n%s, want\n%s", dry, want)
	}
	post(t, srv, `{}`, nil)
	pre := "POST /v1/batch " + eventHeaders["ce-id"] + " "
	want := []string{
		pre + `{"writes":[{"data":{"at":"2026-05-01T10:00:00.000000Z"},"op":"set","path":"copies/e1","types":{"at":"timestamp"}}]}`,
		pre + `{"writes":[{"data":{"at":"2026-05-01T10:00:00.000000Z"},"op":"update","path":"copies/e2","types":{"at":"timestamp"},"updateMask":["at"]}]}`,
	}
	if strings.Join(fake.got, "\n") != strings.Join(want, "\n") {
		t.Errorf("sent\n%s, want\n%s", strings.Join(fake.got, "\n"), strings.Join(want, "\n"))
	}
}
