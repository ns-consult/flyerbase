package auth_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// lookSomebodyUpRaw posts a body as it is, as an admin workload, to the Auth
// API at base.
func (f *lookSomebodyUpFixture) lookSomebodyUpRaw(base, body string) (int, []byte) {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, base+"/v1/accounts:lookup", strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.admin)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp.StatusCode, raw
}

// second starts another Auth API for the same environment, with a connection
// to the store of its own.
func (f *lookSomebodyUpFixture) second() (string, *nats.Conn) {
	f.t.Helper()
	nc, err := nats.Connect(f.js.Conn().ConnectedUrl())
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		f.t.Fatal(err)
	}
	dir := &auth.Directory{JS: js, Project: f.svc.Dir.Project, Env: f.svc.Dir.Env, Source: f.svc.Dir.Source}
	svc := &auth.Service{
		Project: f.svc.Project, Env: f.svc.Env, Issuer: f.svc.Issuer, Upstream: f.svc.Upstream,
		Dir: dir, Hooks: f.svc.Hooks, Config: f.svc.Config,
	}
	api := httptest.NewServer(svc.Handler())
	f.t.Cleanup(api.Close)
	return api.URL, nc
}

// put writes u's record as it is, as a sign-in with a new address would.
func (f *lookSomebodyUpFixture) put(u auth.User) {
	f.t.Helper()
	by := lookSomebodyUpOrigin()
	by.Source = f.svc.Dir.Source
	ev, err := event.New(event.UserUpdated, "users/"+u.UID, by, u)
	if err != nil {
		f.t.Fatal(err)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.js.Publish(f.t.Context(), subject.AuthUser(f.svc.Dir.Project, f.svc.Dir.Env, u.UID), raw); err != nil {
		f.t.Fatal(err)
	}
}

// Whatever is in an id, it stands for itself.
func TestLookSomebodyUpAnyID(t *testing.T) {
	f := newLookSomebodyUp(t)
	n := fmt.Sprint(rand.Uint32())
	mail := "shared" + n + "@example.test"
	ids := []string{
		"team." + n, "team." + n + ".ana", "team-" + n, "ana " + n, "Ana " + n, "zoë-" + n, "山田" + n, "a/b:" + n, "50%25" + n, "~2E" + n,
		`q"\` + n, n + "+<b>&", "ana" + n + "@example.test",
	}
	var people []auth.User
	for _, id := range ids {
		people = append(people, f.add(id, mail))
	}
	for _, p := range people {
		f.expect(lookSomebodyUpJSON{"uid": p.UID}, p)
	}
	for _, id := range []string{
		"*", ">", "*.*", "team.*", "team.>", "team.*.ana", "team", "team.", "team%", "%", "_", ".*", "?",
		"TEAM." + n, "." + n, "~" + n, " " + ids[0], ids[0] + " ", "ana%20" + n, "team~2E" + n, ".~2E" + n, "Zoë-" + n, mail,
	} {
		f.expect(lookSomebodyUpJSON{"uid": id})
		f.expect(lookSomebodyUpJSON{"uids": []string{id, ids[1]}}, people[1])
	}
	f.expect(lookSomebodyUpJSON{"uids": ids}, slices.Clone(people)...)
	byID := slices.Clone(people)
	slices.SortFunc(byID, func(a, b auth.User) int { return strings.Compare(a.UID, b.UID) })
	f.expect(lookSomebodyUpJSON{"email": mail}, byID...)

	// An address that is somebody's id is nobody's address.
	f.expect(lookSomebodyUpJSON{"email": "ana" + n + "@example.test"})
	// Somebody whose id is a star is only that one person.
	star := f.add("*", "star"+n+"@example.test")
	f.expect(lookSomebodyUpJSON{"uid": "*"}, star)
	f.expect(lookSomebodyUpJSON{"uid": ">"})
}

func TestLookSomebodyUpLongBatch(t *testing.T) {
	f := newLookSomebodyUp(t)
	var ids []string
	for i := range 100 {
		ids = append(ids, fmt.Sprintf("%03d%s", i, strings.Repeat("x", 125)))
	}
	first, last := f.add(ids[0], ""), f.add(ids[99], "")
	f.expect(lookSomebodyUpJSON{"uids": ids}, first, last)
}

// The answer has the claims as they are stored, large numbers included.
func TestLookSomebodyUpKeepsNumbers(t *testing.T) {
	f := newLookSomebodyUp(t)
	id, mail := fmt.Sprintf("n%d", rand.Uint64()), "numbers@example.test"
	big := func() string { return fmt.Sprint(1<<53 + 1 + 2*rand.Int64N(1<<52)) }
	account, below, listed := big(), "-"+big(), big()
	custom := map[string]any{
		"account": json.Number(account),
		"nested":  map[string]any{"below": json.Number(below), "list": []any{json.Number(listed), "x"}},
		"half":    json.Number("0.5"),
	}
	u := auth.User{UID: id, Email: mail, Custom: custom, CreatedAt: f.add("other", "").CreatedAt}
	if err := f.svc.Dir.Create(t.Context(), &u, lookSomebodyUpOrigin()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`{"uid":%q}`, `{"uids":[%q]}`, `{"email":%q}`} {
		who := id
		if strings.Contains(q, "email") {
			who = mail
		}
		status, raw := f.lookSomebodyUpRaw(f.api.URL, fmt.Sprintf(q, who))
		var got struct {
			Users []struct {
				Claims struct {
					Account json.Number `json:"account"`
					Nested  struct {
						Below json.Number       `json:"below"`
						List  []json.RawMessage `json:"list"`
					} `json:"nested"`
					Half json.Number `json:"half"`
				} `json:"claims"`
			} `json:"users"`
		}
		if err := json.Unmarshal(raw, &got); status != 200 || err != nil || len(got.Users) != 1 {
			t.Fatalf("%s: %d %s", q, status, raw)
		}
		c := got.Users[0].Claims
		if c.Account.String() != account || c.Nested.Below.String() != below || c.Half != "0.5" ||
			len(c.Nested.List) != 2 || string(c.Nested.List[0]) != listed || string(c.Nested.List[1]) != `"x"` {
			t.Errorf("%s: the claims are %s, want the numbers %s, %s, %s and 0.5", q, raw, account, below, listed)
		}
	}
}

// Everybody is looked through for an address, however many there are.
func TestLookSomebodyUpAmongMany(t *testing.T) {
	f := newLookSomebodyUp(t)
	n := fmt.Sprint(rand.Uint32())
	shared := "Many" + n + "@example.test"
	const all = 2300
	var want []auth.User
	for i := range all {
		u := auth.User{UID: fmt.Sprintf("m%s-%05d", n, i), Email: fmt.Sprintf("m%d.%s@example.test", i, n), EmailVerified: true, CreatedAt: lookSomebodyUpDay}
		if i%450 == 7 || i == all-1 {
			u.Email = shared
			want = append(want, u)
		}
		if err := f.svc.Dir.Create(t.Context(), &u, lookSomebodyUpOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	f.expect(lookSomebodyUpJSON{"email": strings.ToUpper(shared)}, want...)
	last := auth.User{
		UID: fmt.Sprintf("m%s-%05d", n, all-2), Email: fmt.Sprintf("m%d.%s@example.test", all-2, n), EmailVerified: true, CreatedAt: lookSomebodyUpDay,
	}
	f.expect(lookSomebodyUpJSON{"email": last.Email}, last)
	f.expect(lookSomebodyUpJSON{"uid": last.UID}, last)
}

var lookSomebodyUpDay = time.Unix(1700000000, 123000000).UTC()

// The answer is what the directory has now, whatever was asked before and
// whichever server wrote it.
func TestLookSomebodyUpNow(t *testing.T) {
	f := newLookSomebodyUp(t)
	n := fmt.Sprint(rand.Uint32())
	id, old, mail := "u"+n, "OLD"+n+"@Example.test", "Jörg"+n+"@example.test"
	other, _ := f.second()
	// both asks both servers, so that each has a chance to remember.
	both := func(q lookSomebodyUpJSON, want ...auth.User) {
		t.Helper()
		f.expect(q, want...)
		body, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		_, here := f.lookSomebodyUpRaw(f.api.URL, string(body))
		status, there := f.lookSomebodyUpRaw(other, string(body))
		if status != 200 || !bytes.Equal(here, there) {
			t.Fatalf("%s: another server says %d %s, want %s", body, status, there, here)
		}
	}
	all := func(oldAddress, newAddress []auth.User, byID ...auth.User) {
		t.Helper()
		both(lookSomebodyUpJSON{"uid": id}, byID...)
		both(lookSomebodyUpJSON{"uids": []string{id, "nobody"}}, byID...)
		both(lookSomebodyUpJSON{"email": strings.ToLower(old)}, oldAddress...)
		both(lookSomebodyUpJSON{"email": strings.ToUpper(mail)}, newAddress...)
	}
	all(nil, nil)

	// Somebody without an address, then with one, then with another.
	u := f.add(id, "")
	all(nil, nil, u)
	u.Email = old
	f.put(u)
	all([]auth.User{u}, nil, u)
	u.Email = mail
	f.put(u)
	all(nil, []auth.User{u}, u)

	// Somebody else gets the address too, and the one before is deleted.
	second := f.add(id+"b", mail)
	all(nil, []auth.User{u, second}, u)
	if _, err := f.svc.Dir.EraseUser(t.Context(), id, lookSomebodyUpOrigin(), 0); err != nil {
		t.Fatal(err)
	}
	all(nil, []auth.User{second})
}

func TestLookSomebodyUpUnreadable(t *testing.T) {
	f := newLookSomebodyUp(t)
	id := fmt.Sprintf("u%d", rand.Uint64())
	u := f.add(id, id+"@example.test")
	f.expect(lookSomebodyUpJSON{"uid": id}, u)
	who, mail := fmt.Sprintf("%q", id), fmt.Sprintf("%q", u.Email)
	for _, body := range []string{
		``, `lookup`, `{`, `{"uid":` + who, `[]`, `[{"uid":` + who + `}]`, who, `7`, `null`,
		`{"uid":7}`, `{"uid":null}`, `{"uid":true}`, `{"uid":[` + who + `]}`, `{"uid":{"uid":` + who + `}}`,
		`{"email":7}`, `{"email":[` + mail + `]}`, `{"email":false}`,
		`{"uids":` + who + `}`, `{"uids":7}`, `{"uids":{"0":` + who + `}}`,
		`{"uids":[` + who + `,7]}`, `{"uids":[7,` + who + `]}`, `{"uids":[[` + who + `]]}`,
		`{"uid":` + who + `,"email":7}`, `{"email":7,"uid":` + who + `}`,
		`{"uid":` + who + `,"uids":7}`, `{"uids":` + who + `,"uid":` + who + `}`,
		`{"uid":7,"email":` + mail + `}`, `{"email":` + mail + `,"uids":"x"}`,
		`{"uids":[` + who + `],"uid":7}`,
		`{"userId":` + who + `}`,
	} {
		status, raw := f.lookSomebodyUpRaw(f.api.URL, body)
		var message struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(raw, &message); status != 400 || err != nil || message.Error == "" {
			t.Errorf("%s: got %d %s, want 400 with a named error", body, status, raw)
		}
		if bytes.Contains(raw, []byte(`"users"`)) {
			t.Errorf("%s: a refusal names people: %s", body, raw)
		}
	}
}

// A store that can't be asked isn't an empty one.
func TestLookSomebodyUpOutage(t *testing.T) {
	f := newLookSomebodyUp(t)
	id := fmt.Sprintf("u%d", rand.Uint64())
	u := f.add(id, id+"@example.test")
	other, nc := f.second()
	bodies := []string{
		fmt.Sprintf(`{"uid":%q}`, id), fmt.Sprintf(`{"uids":[%q,"nobody"]}`, id), fmt.Sprintf(`{"email":%q}`, u.Email),
		`{"uid":"nobody"}`, `{"uids":["nobody"]}`, `{"email":"nobody@example.test"}`,
	}
	for _, body := range bodies {
		if status, raw := f.lookSomebodyUpRaw(other, body); status != 200 {
			t.Fatalf("%s before the outage: %d %s", body, status, raw)
		}
	}
	nc.Close()
	for _, body := range bodies {
		status, raw := f.lookSomebodyUpRaw(other, body)
		if status < 500 || bytes.Contains(raw, []byte(`"users"`)) {
			t.Errorf("%s while the store can't be reached: got %d %s, want a server error and no list", body, status, raw)
		}
	}
}
