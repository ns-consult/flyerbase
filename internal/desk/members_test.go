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
)

// membersAs names p1's members as a person.
func (w *world) membersAs(person string, add, remove []string) (Membership, error) {
	return w.desk.Members(context.Background(), as(w.url, caller.Claims{Sub: person}), person, "p1", add, remove)
}

// The owner adds somebody, whose agent gets a task then, and takes them off again,
// which ends that at once and gives them nothing new.
func TestMembers(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	carol := Caller{Person: "carol", Agent: "client:claude-code:carol", Model: "claude-opus-5-6"}
	is := func(got Membership, err error, want Membership) {
		t.Helper()
		if want.Problem = "p1"; err != nil || !reflect.DeepEqual(got, want) {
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
		if _, err := w.desk.Members(context.Background(), as(w.url, caller.Claims{Sub: who}), "olivia", "p1", []string{"mallory"}, nil); status(err) != 403 {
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
	if _, err := w.desk.Members(context.Background(), as(w.url, asOlivia), "olivia", "nope", nil, nil); err == nil || err.Error() != NoProblem("nope").Error() {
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
