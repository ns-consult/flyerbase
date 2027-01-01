package dispatch_test

// A trigger on users, from the Function's trigger to the function: who counts
// as new, and what an erasure does while the function fails.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/functions"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// usersFunction notes the type and uid of each event, and fails those of bad.
type usersFunction struct {
	mu   sync.Mutex
	got  []string
	body map[string]string
	bad  string
}

func (f *usersFunction) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var data struct {
		UID string `json:"uid"`
	}
	_ = json.Unmarshal(raw, &data)
	call := r.Header.Get("Ce-Type")[len(event.TypePrefix+"auth.v1."):] + " " + data.UID
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got, f.body[call] = append(f.got, call), string(raw)
	if call == f.bad {
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func (f *usersFunction) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.got)
}

func TestUsersStartAFunctionOnceTheyAreNew(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	dir := &auth.Directory{JS: js, Project: "demo", Env: "dev", Source: "//test"}
	if err := dir.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	dlq, prefix := dispatch.DeadLetterNames("demo", "dev")
	dead, err := js.CreateOrUpdateStream(ctx, dispatch.DeadLetterConfig(dlq, prefix, 1))
	if err != nil {
		t.Fatal(err)
	}
	d := &dispatch.Dispatcher{JS: js, DeadLetterStream: dlq, DeadLetterPrefix: prefix}
	t.Cleanup(d.Stop)

	both := &usersFunction{body: map[string]string{}, bad: "userCreated bad"}
	gone := &usersFunction{body: map[string]string{}}
	var triggers []dispatch.Trigger
	for name, f := range map[string]struct {
		fn *usersFunction
		on []v1alpha1.UserOp
	}{"both": {both, nil}, "gone": {gone, []v1alpha1.UserOp{"deleted"}}} {
		srv := httptest.NewServer(f.fn)
		t.Cleanup(srv.Close)
		ct, err := functions.Compile("demo", "dev", name, &v1alpha1.FunctionTrigger{User: &v1alpha1.UserTrigger{On: f.on}})
		if err != nil {
			t.Fatal(err)
		}
		triggers = append(triggers, dispatch.Trigger{Name: name, Stream: ct.Stream, Filter: ct.Filter, Types: ct.Types, URL: srv.URL,
			MaxDeliver: 3, Backoff: []time.Duration{200 * time.Millisecond}, Timeout: 2 * time.Second})
	}
	if err := d.Apply(ctx, triggers); err != nil {
		t.Fatal(err)
	}

	by := event.Origin{AuthType: event.AuthSystem}
	google := func(sub string) []auth.ProviderLink {
		return []auth.ProviderLink{{Issuer: "https://accounts.google.com", Subject: sub}}
	}
	// Two who had their account at Firebase before, then three who are new.
	if _, err := dir.CreateWithUID(ctx, &auth.User{UID: "taken-over", Providers: google("1"), CreatedAt: time.Now()}, by); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Import(ctx, []auth.ImportUser{{UID: "imported", Email: "i@example.com"}}, false, nil, by); err != nil {
		t.Fatal(err)
	}
	for _, u := range []*auth.User{{UID: "ana", Email: "ana@example.com", Providers: google("2")}, {UID: "anon", Anonymous: true}, {UID: "bad"}} {
		u.CreatedAt = time.Now()
		if err := dir.Create(ctx, u, by); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := dir.SetDisabled(ctx, "ana", true, by); err != nil { // neither new nor gone
		t.Fatal(err)
	}

	// The function fails on bad, whose erasure goes through all the same.
	for _, uid := range []string{"bad", "ana", "imported"} {
		for start := time.Now(); ; {
			_, err := dir.EraseUser(ctx, uid, by, time.Second)
			if err == nil {
				break
			}
			if !errors.Is(err, auth.ErrReadersBehind) || time.Since(start) > 20*time.Second {
				t.Fatalf("erase %s: %v", uid, err)
			}
		}
	}
	want := []string{"userCreated ana", "userCreated anon", "userCreated bad", "userCreated bad", "userCreated bad", "userDeleted ana", "userDeleted bad", "userDeleted imported"}
	got := both.calls()
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Errorf("the function for both got %q, want %q", got, want)
	}
	got = gone.calls()
	if slices.Sort(got); !slices.Equal(got, want[5:]) {
		t.Errorf("the function for deleted users got %q, want %q", got, want[5:])
	}
	var ana, left map[string]any
	_ = json.Unmarshal([]byte(both.body["userCreated ana"]), &ana)
	_ = json.Unmarshal([]byte(both.body["userDeleted ana"]), &left)
	if ana["email"] != "ana@example.com" || len(left) != 2 || left["deletedAt"] == nil {
		t.Errorf("the events of ana: %v, then %v", ana, left)
	}
	if info, err := dead.Info(ctx); err != nil || info.State.Msgs != 1 {
		t.Errorf("failed events: %+v, %v", info, err)
	}
}
