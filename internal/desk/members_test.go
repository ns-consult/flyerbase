package desk

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// membersAs names p1's members as a person.
func (w *world) membersAs(person string, add, remove []string) (Membership, error) {
	return w.desk.Members(context.Background(), as(w.url, caller.Claims{Sub: person}), person, MembersIn{Problem: "p1", Add: add, Remove: remove})
}

// The owner adds somebody, whose agent gets a task then, and takes them off again,
// which ends that at once and gives them nothing new.
func TestMembers(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	carol := Caller{Person: "carol", Agent: "client:claude-code:carol", Model: "claude-opus-5-6"}
	is := func(got Membership, err error, want Membership) {
		t.Helper()
		if want.Problem, want.Owner = "p1", "olivia"; err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%+v, %v; want %+v", got, err, want)
		}
	}
	got, err := w.membersAs("olivia", nil, nil)
	is(got, err, Membership{Members: []string{"alice", "bob"}})
	if _, err := w.desk.Next(ctx, carol, "p1"); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("carol before she was added: %v", err)
	}

	got, err = w.membersAs("olivia", []string{"carol", "alice", "olivia"}, nil)
	is(got, err, Membership{Members: []string{"alice", "bob", "carol"}, Added: []string{"carol"}})
	checkSchema(t, "problems", w.written("problems/p1").Data)
	got, err = w.membersAs("olivia", []string{"carol"}, nil)
	is(got, err, Membership{Members: []string{"alice", "bob", "carol"}})
	if l := w.next(carol); l.Task != "t1" {
		t.Fatalf("carol's agent got %s", l.Task)
	}
	if l := w.next(bob); l.Task != "t3" {
		t.Fatalf("bob got %s", l.Task)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 2)

	got, err = w.membersAs("olivia", nil, []string{"carol", "nobody"})
	is(got, err, Membership{Members: []string{"alice", "bob"}, Removed: []string{"carol"}, Stopped: []string{"t1"}})
	if _, err := w.desk.Heartbeat(ctx, carol, "t1", "still at it", 0); !errors.Is(err, ErrNotHolder) || !strings.Contains(err.Error(), "took you off the problem") {
		t.Fatalf("carol's heartbeat after that: %v", err)
	}
	if _, err := w.desk.Next(ctx, carol, "p1"); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("carol after she was removed: %v", err)
	}
	if _, err := w.desk.Heartbeat(ctx, bob, "t3", "", 0); err != nil {
		t.Fatalf("bob, whom nobody removed: %v", err)
	}
	r := releaseOf(w.waitFor(w.desk.Data, "releases", "task", "t1", 1)[0])
	if r.Reason != ReasonRevoked {
		t.Fatalf("the lease ended as %+v", r)
	}
	got, err = w.membersAs("olivia", nil, []string{"alice", "bob"})
	is(got, err, Membership{Members: []string{}, Removed: []string{"alice", "bob"}, Stopped: []string{"t3"}})
}

// ownersAs changes p1's owners as a person.
func (w *world) ownersAs(person string, add, remove []string) (Membership, error) {
	return w.desk.Members(context.Background(), as(w.url, caller.Claims{Sub: person}), person, MembersIn{Problem: "p1", AddOwners: add, RemoveOwners: remove})
}

// An owner makes somebody one too, who may then do what she may, but not put her out. As a
// member only again, they may not, and taken off they have nothing left.
func TestOwners(t *testing.T) {
	w := newWorld(t)
	is := func(got Membership, err error, want Membership) {
		t.Helper()
		if want.Problem, want.Owner = "p1", "olivia"; err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%+v, %v; want %+v", got, err, want)
		}
	}
	has := func(owners, members, lockers string) {
		t.Helper()
		m := w.written("problems/p1").Data
		checkSchema(t, "problems", m)
		if m["owner"] != "olivia" {
			t.Fatalf("the first owner is %v", m["owner"])
		}
		for f, want := range map[string]string{"owners": owners, "members": members, "lockers": lockers} {
			if got := strings.Join(strs(m, f), " "); got != want {
				t.Fatalf("%s are %q, want %q", f, got, want)
			}
		}
	}
	lockers := strings.Join(strs(w.written("problems/p1").Data, "lockers"), " ")

	got, err := w.ownersAs("olivia", []string{"carol", "bob", "olivia"}, nil)
	is(got, err, Membership{Owners: []string{"carol", "bob"}, Members: []string{"alice", "bob", "carol"}, AddedOwners: []string{"carol", "bob"}})
	has("carol bob", "alice bob carol", lockers+" carol bob")

	// Carol names people now, with the rules' consent, and an agent of hers plans.
	got, err = w.membersAs("carol", []string{"dave"}, nil)
	is(got, err, Membership{Owners: []string{"carol", "bob"}, Members: []string{"alice", "bob", "carol", "dave"}, Added: []string{"dave"}})
	p, err := w.desk.problem(context.Background(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	for person, owns := range map[string]bool{"olivia": true, "carol": true, "bob": true, "alice": false, "dave": false, "": false} {
		c := Caller{Person: person, Agent: "cc"}
		if p.owns(person) != owns || p.decides(person) != owns && person != "alice" || person != "" && (p.plans(c) != owns || !p.works(c)) {
			t.Errorf("%q owns p1: %v, decides: %v, plans: %v, works: %v", person, p.owns(person), p.decides(person), p.plans(c), p.works(c))
		}
	}
	if got, err := w.ownersAs("carol", nil, []string{"olivia"}); !errors.Is(err, ErrNotAllowed) || !strings.Contains(err.Error(), "olivia opened problem p1 and stays its owner") {
		t.Fatalf("carol puts olivia out: %+v, %v", got, err)
	}
	for _, person := range []string{"", "alice", "dave", "mallory"} {
		if got, err := w.ownersAs(person, []string{person}, nil); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%q makes themselves an owner: %+v, %v", person, got, err)
		}
	}
	// The desk's own check aside, the rules let nobody else do it.
	if _, err := w.desk.Members(context.Background(), as(w.url, caller.Claims{Sub: "dave"}), "olivia", MembersIn{Problem: "p1", AddOwners: []string{"dave"}}); status(err) != 403 {
		t.Errorf("with dave's token: %v", err)
	}

	if l := w.next(Caller{Person: "bob"}); l.Task != "t1" {
		t.Fatalf("bob got %s", l.Task)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	got, err = w.ownersAs("carol", nil, []string{"bob", "alice"})
	is(got, err, Membership{Owners: []string{"carol"}, Members: []string{"alice", "bob", "carol", "dave"}, RemovedOwners: []string{"bob"}})
	has("carol", "alice bob carol dave", lockers+" carol")
	if _, err := w.desk.Heartbeat(context.Background(), Caller{Person: "bob"}, "t1", "", 0); err != nil {
		t.Fatalf("bob, a member still: %v", err)
	}
	got, err = w.membersAs("olivia", nil, []string{"carol"})
	is(got, err, Membership{Members: []string{"alice", "bob", "dave"}, Removed: []string{"carol"}})
	has("", "alice bob dave", lockers)
	if _, err := w.membersAs("carol", []string{"mallory"}, nil); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("carol, who is off: %v", err)
	}
	if _, err := w.desk.Members(context.Background(), as(w.url, asOlivia), "olivia", MembersIn{Problem: "p1", Remove: []string{"bob"}, AddOwners: []string{"bob"}}); err == nil || !strings.Contains(err.Error(), "at once") {
		t.Errorf("off and an owner: %v", err)
	}
	if _, err := w.ownersAs("olivia", []string{"carol@example.com"}, nil); err == nil || !strings.Contains(err.Error(), "is no person's id") {
		t.Errorf("an owner by email: %v", err)
	}
}

// A product owner is a member who adds items, and does nothing else that members can't.
func TestProductOwners(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	change := func(in MembersIn) Membership {
		t.Helper()
		in.Problem = "p1"
		got, err := w.desk.Members(ctx, as(w.url, asOlivia), "olivia", in)
		if err != nil {
			t.Fatal(err)
		}
		checkSchema(t, "problems", w.written("problems/p1").Data)
		return got
	}
	carol, asCarol := Caller{Person: "carol"}, caller.Claims{Sub: "carol"}
	if _, err := w.add(asCarol, carol, "c0", half); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("carol adds before she may: %v", err)
	}
	got := change(MembersIn{AddProductOwners: []string{"carol", "olivia", "bob"}})
	if want := (Membership{Problem: "p1", Owner: "olivia", ProductOwners: []string{"carol", "bob"}, Members: []string{"alice", "bob", "carol"},
		AddedProductOwners: []string{"carol", "bob"}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if a, err := w.add(asCarol, carol, "c1", half); err != nil || !a.New {
		t.Fatalf("carol adds: %+v, %v", a, err)
	}
	if by := w.get("tasks/c1")["by"]; by != "carol" {
		t.Errorf("added by %v", by)
	}
	// Whatever the desk thinks, the rules let her do no more.
	for name, b := range map[string]dataapi.BatchWrite{
		"closes it":                   {Op: "update", Path: "tasks/c1", Data: map[string]any{"status": "closed"}, UpdateMask: []string{"status"}},
		"makes herself an owner":      {Op: "update", Path: "problems/p1", Data: map[string]any{"owners": []any{"carol"}}, UpdateMask: []string{"owners"}},
		"names another product owner": {Op: "update", Path: "problems/p1", Data: map[string]any{"productOwners": []any{"carol", "dave"}}, UpdateMask: []string{"productOwners"}},
	} {
		if _, err := as(w.url, asCarol).Commit(ctx, b); status(err) != 403 {
			t.Errorf("carol %s: %v", name, err)
		}
	}
	if _, err := w.desk.Members(ctx, as(w.url, asCarol), "carol", MembersIn{Problem: "p1", Add: []string{"dave"}}); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("carol names members: %v", err)
	}

	// Bob owns the problem now, which is more. Carol is a member only, and then off.
	got = change(MembersIn{AddOwners: []string{"bob"}, RemoveProductOwners: []string{"carol"}})
	if want := (Membership{Problem: "p1", Owner: "olivia", Owners: []string{"bob"}, Members: []string{"alice", "bob", "carol"},
		AddedOwners: []string{"bob"}, RemovedProductOwners: []string{"carol"}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if _, err := w.add(asCarol, carol, "c2", half); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("carol adds as a member: %v", err)
	}
	change(MembersIn{AddProductOwners: []string{"carol"}})
	if got = change(MembersIn{Remove: []string{"carol"}}); got.ProductOwners != nil || !slices.Equal(got.Removed, []string{"carol"}) {
		t.Errorf("carol is off: %+v", got)
	}
}

// Taking the owner off as a member costs them nothing: they never were one.
func TestMembersKeepTheOwner(t *testing.T) {
	w := newWorld(t)
	if l := w.next(Caller{Person: "olivia"}); l.Task != "t1" {
		t.Fatalf("olivia got %s", l.Task)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	if got, err := w.membersAs("olivia", nil, []string{"olivia"}); err != nil || got.Removed != nil || got.Stopped != nil {
		t.Fatalf("%+v, %v", got, err)
	}
	if _, err := w.desk.Heartbeat(context.Background(), Caller{Person: "olivia"}, "t1", "", 0); err != nil {
		t.Fatal(err)
	}
}

// Only the owner names members, as themselves and by their ids.
func TestWhoNamesMembers(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"lockers": []any{"lena"}}))
	w.written("problems/p1")
	for _, person := range []string{"", "bob", "lena", "mallory"} {
		for _, add := range [][]string{nil, {"mallory"}} {
			if got, err := w.membersAs(person, add, nil); !errors.Is(err, ErrNotAllowed) || !reflect.DeepEqual(got, Membership{}) {
				t.Errorf("%q adds %q: %+v, %v", person, add, got, err)
			}
		}
	}
	// The desk's own check aside, the rules let nobody else do it.
	for _, who := range []string{"bob", "lena"} {
		if _, err := w.desk.Members(context.Background(), as(w.url, caller.Claims{Sub: who}), "olivia", MembersIn{Problem: "p1", Add: []string{"mallory"}}); status(err) != 403 {
			t.Errorf("with %s's token: %v", who, err)
		}
	}
	for _, id := range []string{"", "carol@example.com", "client:claude-code:carol", "agent:house", "two words", "-x", strings.Repeat("a", 129)} {
		if _, err := w.membersAs("olivia", []string{id}, nil); err == nil || !strings.Contains(err.Error(), "is no person's id") {
			t.Errorf("adding %q: %v", id, err)
		}
	}
	if _, err := w.membersAs("olivia", []string{"carol"}, []string{"carol"}); err == nil || !strings.Contains(err.Error(), "at once") {
		t.Errorf("both at once: %v", err)
	}
	if _, err := w.desk.Members(context.Background(), as(w.url, asOlivia), "olivia", MembersIn{Problem: "nope"}); err == nil || err.Error() != NoProblem("nope").Error() {
		t.Errorf("a problem that isn't there: %v", err)
	}
	if doc := w.written("problems/p1"); !slices.Equal(strs(doc.Data, "members"), []string{"alice", "bob"}) {
		t.Errorf("p1 has %v", doc.Data["members"])
	}
}

// Two changes at the same moment both count.
func TestMembersAtOnce(t *testing.T) {
	w := newWorld(t)
	target, _ := url.Parse(w.url)
	lag := &lagging{gets: map[string][]byte{"problems/p1": w.snapshot("problems/p1", 0)}, api: httputil.NewSingleHostReverseProxy(target)}
	srv := httptest.NewServer(lag)
	t.Cleanup(srv.Close)
	if _, err := w.membersAs("olivia", []string{"carol"}, nil); err != nil {
		t.Fatal(err)
	}
	w.desk.Data = as(srv.URL, deskClaims)
	got, err := w.membersAs("olivia", []string{"dave"}, nil)
	if want := []string{"alice", "bob", "carol", "dave"}; err != nil || lag.served != 1 || !slices.Equal(got.Members, want) || !slices.Equal(got.Added, []string{"dave"}) {
		t.Fatalf("%+v, %v; want %q", got, err, want)
	}
}

// A person names members at the desk's endpoint; an agent isn't offered it, not
// even the owner's own.
func TestMCPMembers(t *testing.T) {
	w := newWorld(t)
	at, in := w.mcpURL(), MembersIn{Problem: "p1", Add: []string{"carol"}}
	// TestMCPToolList holds that an agent's list doesn't have it.
	mine := own{"claude-code", "olivia", "claude-opus-5-6"}.claims()
	if res, err := connect(t, at, &mine).CallTool(context.Background(), &mcp.CallToolParams{Name: ToolMembers, Arguments: in}); err == nil && !res.IsError {
		t.Fatal("an agent called desk_members")
	}
	refused(t, connect(t, at, &asBob), ToolMembers, in, "only the owner of problem p1 names its members")
	var got Membership
	must(t, connect(t, at, &asOlivia), ToolMembers, in, &got)
	if !slices.Equal(got.Members, []string{"alice", "bob", "carol"}) {
		t.Fatalf("%+v", got)
	}
}

// A member gets half of a locked spec's attempts, and at least one.
func TestTriesFor(t *testing.T) {
	for all, half := range map[int]int{1: 1, 2: 1, 3: 1, 5: 2, 10: 5} {
		p := problem{owner: "olivia", maxAttempts: all}
		if n := p.triesFor(Caller{Person: "alice", Agent: "cc"}); n != half {
			t.Errorf("a member gets %d of %d, want %d", n, all, half)
		}
		for _, c := range []Caller{{Person: "olivia", Agent: "cc"}, {Agent: "house"}} {
			if n := p.triesFor(c); n != all {
				t.Errorf("%s gets %d of %d", c, n, all)
			}
		}
	}
}

// A member gets two of a locked spec's five attempts, with all their agents together. The
// rest are for others, and the owner isn't bound by that.
func TestMemberTries(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.write(checkerClaims, merged("t3")) // t1 is all there is
	w.written("tasks/t3")
	try := func(c Caller) {
		t.Helper()
		if l := w.next(c); l.Task != "t1" {
			t.Fatalf("%s got %s", c, l.Task)
		}
		if _, err := w.desk.Release(ctx, c, "t1", WhyOutOfTime, "", 0); err != nil {
			t.Fatal(err)
		}
		w.waitFor(w.desk.Data, "leases", "problem", "p1", 0)
		w.advance(time.Second)
	}
	cc, codex := Caller{Person: "alice", Agent: "cc"}, Caller{Person: "alice", Agent: "codex"}
	try(cc)
	try(codex)
	w.waitFor(w.desk.Data, "releases", "task", "t1", 2)
	for _, c := range []Caller{cc, codex, alice} {
		if l, err := w.desk.Next(ctx, c, "p1"); !errors.Is(err, ErrNoTask) || !strings.Contains(err.Error(), "1 is for somebody else to try now, after your tries") {
			t.Fatalf("%s: %+v, %v", c, l, err)
		}
	}
	mine := Caller{Person: "olivia", Agent: "cc"}
	for range 3 {
		try(mine)
	}
	w.waitFor(w.desk.Data, "releases", "task", "t1", 5)
	if l, err := w.desk.Next(ctx, bob, "p1"); !errors.Is(err, ErrNoTask) || !strings.Contains(err.Error(), "had its 5 attempts") {
		t.Fatalf("bob got %+v, %v", l, err)
	}
}
