package agent

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

// laggingBoard is a Data API whose plain reads don't show what was written
// after settled: a document reads as it was then, unless the caller asks
// for a later version (minVersion) or for a strong read. A version that isn't
// written yet times out. Writes are checked against the newest version.
type laggingBoard struct {
	mu  sync.Mutex
	seq uint64
	// settled is the last version plain reads show.
	settled uint64
	docs    map[string][]boardVersion
	// collection holds every document.
	collection string
	// after runs once, right after the first write to its document, and
	// beforePause once, right before the first write that would pause it.
	after, beforePause map[string]func(b *laggingBoard)
}

type boardVersion struct {
	version uint64
	data    map[string]any
}

func (b *laggingBoard) put(id string, fields map[string]any) uint64 {
	next := map[string]any{}
	if vs := b.docs[id]; len(vs) > 0 {
		for k, v := range vs[len(vs)-1].data {
			next[k] = v
		}
	}
	for k, v := range fields {
		if v == nil {
			delete(next, k)
		} else {
			next[k] = v
		}
	}
	b.seq++
	b.docs[id] = append(b.docs[id], boardVersion{b.seq, next})
	return b.seq
}

func (b *laggingBoard) newest(id string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	vs := b.docs[id]
	return vs[len(vs)-1].data
}

func (b *laggingBoard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id, ok := strings.CutPrefix(r.URL.Path, "/v1/documents/"+b.collection+"/")
	vs := b.docs[id]
	if !ok || len(vs) == 0 {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	last := vs[len(vs)-1]
	switch r.Method {
	case http.MethodGet:
		read := last
		if r.URL.Query().Get("consistency") != "strong" {
			want, _ := strconv.ParseUint(r.URL.Query().Get("minVersion"), 10, 64)
			if want > b.seq {
				http.Error(w, `{"error":"timed out waiting for the version"}`, http.StatusGatewayTimeout)
				return
			}
			for i := len(vs) - 1; i > 0 && read.version > b.settled && vs[i-1].version >= want; i-- {
				read = vs[i-1]
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"path": b.collection + "/" + id, "data": read.data, "version": read.version})
	case http.MethodPatch:
		var fields map[string]any
		_ = json.NewDecoder(r.Body).Decode(&fields)
		if f := b.beforePause[id]; f != nil && fields["status"] == BoardPaused {
			delete(b.beforePause, id)
			f(b)
			last = b.docs[id][len(b.docs[id])-1]
		}
		if m := strings.Trim(r.Header.Get("If-Match"), `"`); m != "" && m != strconv.FormatUint(last.version, 10) {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "version conflict", "path": b.collection + "/" + id, "version": last.version})
			return
		}
		v := b.put(id, fields)
		if f := b.after[id]; f != nil {
			delete(b.after, id)
			f(b)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"path": b.collection + "/" + id, "version": v})
	default:
		http.Error(w, "unexpected "+r.Method, http.StatusMethodNotAllowed)
	}
}

// stallGoal is a goal whose tasks, their order and their number are made up
// for each run, so nothing can pass by knowing them.
type stallGoal struct {
	id    string
	tasks []string
	// held is a task another member has claimed. late is one they claimed so
	// recently that plain reads still show it open, and released one they gave
	// back so recently that plain reads still show it claimed.
	held, late, released string
}

// stallName is a made-up name of any length: letters, digits, _ and -.
func stallName() string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const all = letters + "0123456789_-"
	b := []byte{letters[rand.IntN(len(letters))]}
	for range 5 + rand.IntN(25) {
		b = append(b, all[rand.IntN(len(all))])
	}
	return string(b)
}

func newStallGoal() stallGoal {
	g := stallGoal{id: stallName()}
	for range 6 + rand.IntN(4) {
		g.tasks = append(g.tasks, stallName())
	}
	// Three of the tasks between the first and the last.
	p := rand.Perm(len(g.tasks) - 2)
	g.held, g.late, g.released = g.tasks[1+p[0]], g.tasks[1+p[1]], g.tasks[1+p[2]]
	return g
}

// newSmallGoal is a goal with n tasks, up to five: one that nobody has
// touched, then one just given back, one just claimed, one held, and another
// that nobody has touched, in any order.
func newSmallGoal(n int) stallGoal {
	g := stallGoal{id: stallName()}
	for range n {
		g.tasks = append(g.tasks, stallName())
	}
	for i, task := range []*string{&g.released, &g.late, &g.held} {
		if i+1 < n {
			*task = g.tasks[i+1]
		}
	}
	rand.Shuffle(n, func(i, j int) { g.tasks[i], g.tasks[j] = g.tasks[j], g.tasks[i] })
	return g
}

// free is the goal's tasks that nobody has touched, in its order. In a goal
// from newStallGoal it starts with the first task, ends with the last and
// has one between them.
func (g stallGoal) free() []string {
	var out []string
	for _, id := range g.tasks {
		if id != g.held && id != g.late && id != g.released {
			out = append(out, id)
		}
	}
	return out
}

// open is every task of the goal that no other member holds.
func (g stallGoal) open() []string {
	if g.released == "" {
		return g.free()
	}
	return append(g.free(), g.released)
}

// stallRuns counts the swarms made, to take turns with the settings that
// don't matter here.
var stallRuns int

// rejectAndStall has the checker reject task id of a goal that is one setback
// short of a stall, and returns the board and what the tool answered. setup,
// if not nil, changes the board first.
func rejectAndStall(t *testing.T, g stallGoal, id string, maxAttempts int, setup func(b *laggingBoard)) (*laggingBoard, map[string]any) {
	t.Helper()
	lead, writer, checker, role := stallName(), stallName(), stallName(), stallName()
	maxStalls := 1 + rand.IntN(5)
	b := &laggingBoard{collection: strings.ToLower(stallName()), docs: map[string][]boardVersion{},
		after: map[string]func(*laggingBoard){}, beforePause: map[string]func(*laggingBoard){}}
	list := make([]any, 0, len(g.tasks))
	for _, task := range g.tasks {
		list = append(list, task)
	}
	b.put(g.id, map[string]any{"role": v1alpha1.RoleLead, "status": BoardClaimed, "tasks": list, "stalls": maxStalls - 1})
	for _, task := range g.tasks {
		b.put(task, map[string]any{"parent": g.id, "role": role, "status": BoardOpen})
	}
	claimed := func() map[string]any {
		return map[string]any{"status": BoardClaimed, "claim": map[string]any{"agent": stallName()}}
	}
	for _, task := range []string{g.held, g.released} {
		if task != "" {
			b.put(task, claimed())
		}
	}
	b.put(id, map[string]any{"status": BoardClaimed, "claim": map[string]any{"agent": writer}})
	b.put(id, map[string]any{"status": BoardDone, "result": map[string]any{"ok": true}})
	b.settled = b.seq
	if g.late != "" {
		b.put(g.late, claimed())
	}
	if g.released != "" {
		b.put(g.released, map[string]any{"status": BoardOpen, "claim": nil})
	}
	if setup != nil {
		setup(b)
	}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: stallName()}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: lead, Roles: []string{v1alpha1.RoleLead}}, {Agent: writer, Roles: []string{role}}, {Agent: checker}},
		Board:   v1alpha1.SwarmBoard{Collection: b.collection},
		Lead:    &v1alpha1.SwarmLead{Agent: lead, MaxStalls: maxStalls},
		Verify:  &v1alpha1.SwarmVerify{Agent: checker, Per: v1alpha1.VerifyTask, MaxAttempts: maxAttempts},
	}}
	stallRuns++
	sw.Spec.Verify.Required = stallRuns%2 == 0
	if stallRuns%4 < 2 {
		sw.Spec.Lead.MaxTasks = len(g.tasks) + rand.IntN(20)
		sw.Spec.Lead.MaxRounds = 2 + rand.IntN(5)
	}
	tools, err := SwarmTools(sw, checker, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := event.New(event.DocumentCreated, "documents/"+stallName()+"/"+stallName(), event.Origin{Source: "//test", AuthType: event.AuthSystem}, nil)
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{"id": id, "verdict": BoardRejected, "findings": stallName()})
	res, err := tools[ToolSwarmVerify].Run(context.Background(), Env{DataURL: srv.URL, Session: &Session{ID: stallName(), Trigger: tr}}, "c1", in)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := res.(map[string]any)
	if m["recorded"] != true || m["stalled"] != true {
		t.Fatalf("the rejection should be recorded and stall the goal: %v", m)
	}
	return b, m
}

// The task whose rejection stalls its goal is paused with the goal's other
// open tasks, wherever it is in the goal's list, though a plain read still
// shows it as done. Plain reads lag for the other tasks just the same.
func TestStallPausesTheRejectedTask(t *testing.T) {
	type stallCase struct {
		name string
		goal func() stallGoal
		pick func(free []string) string
	}
	first := func(free []string) string { return free[0] }
	cases := []stallCase{
		{"first", newStallGoal, first},
		{"in the middle", newStallGoal, func(free []string) string { return free[1+rand.IntN(len(free)-2)] }},
		{"last", newStallGoal, func(free []string) string { return free[len(free)-1] }},
	}
	for n := 1; n <= 5; n++ {
		cases = append(cases, stallCase{"in a goal of " + strconv.Itoa(n), func() stallGoal { return newSmallGoal(n) }, first})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := c.goal()
			id := c.pick(g.free())
			b, _ := rejectAndStall(t, g, id, 2+rand.IntN(4), nil)
			if s := b.newest(id)["status"]; s != BoardPaused {
				t.Errorf("rejected task %s of %v is %v, want %s", id, g, s, BoardPaused)
			}
			if a, _ := b.newest(id)["attempts"].([]any); len(a) != 1 {
				t.Errorf("rejected task %s keeps %d attempts, want 1", id, len(a))
			}
			for _, other := range g.open() {
				if s := b.newest(other)["status"]; s != BoardPaused {
					t.Errorf("open task %s of %v is %v, want %s", other, g, s, BoardPaused)
				}
			}
			for _, held := range []string{g.held, g.late} {
				if held == "" {
					continue
				}
				if s := b.newest(held)["status"]; s != BoardClaimed {
					t.Errorf("task %s of %v, which another member holds, is %v", held, g, s)
				}
			}
			if b.newest(g.id)["stalled"] != true {
				t.Error("the goal isn't stalled")
			}
		})
	}
	// Rejected for the last time, a task is out of attempts: the stall leaves
	// it rejected, and pauses only the open ones.
	t.Run("out of attempts", func(t *testing.T) {
		g := newStallGoal()
		id := g.free()[rand.IntN(len(g.free()))]
		b, res := rejectAndStall(t, g, id, 1, nil)
		if s := b.newest(id)["status"]; s != BoardRejected || res["reopened"] != false {
			t.Fatalf("a task out of attempts is %v (%v), want %s", s, res, BoardRejected)
		}
		for _, other := range g.open() {
			if s := b.newest(other)["status"]; other != id && s != BoardPaused {
				t.Errorf("open task %s of %v is %v, want %s", other, g, s, BoardPaused)
			}
		}
	})
	// Pausing goes by the task's state in the log when it is paused, so a task
	// that a member claims meanwhile stays theirs: right after the rejection,
	// or between the read that shows it open and the write that pauses it.
	for _, c := range []struct {
		name     string
		rejected bool // the claimed task is the rejected one
		late     bool // claimed right before the write that pauses it
	}{
		{"claimed after the rejection", true, false},
		{"claimed before the pause", true, true},
		{"another task claimed before the pause", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, quick := newStallGoal(), stallName()
			free := g.free()
			p := rand.Perm(len(free))
			id, claimed := free[p[0]], free[p[1]]
			if c.rejected {
				claimed = id
			}
			b, _ := rejectAndStall(t, g, id, 3, func(b *laggingBoard) {
				claim := func(b *laggingBoard) {
					b.put(claimed, map[string]any{"status": BoardClaimed, "claim": map[string]any{"agent": quick}})
				}
				if c.late {
					b.beforePause[claimed] = claim
				} else {
					b.after[claimed] = claim
				}
			})
			d := b.newest(claimed)
			// A fix that never tries to pause the task lets nobody in between.
			if c.late && b.beforePause[claimed] != nil {
				t.Fatalf("nothing tried to pause task %s of %v, which was open", claimed, g)
			}
			if by, _ := d["claim"].(map[string]any); d["status"] != BoardClaimed || by["agent"] != quick {
				t.Errorf("the claimed task is now %v, held by %v", d["status"], d["claim"])
			}
			for _, other := range g.open() {
				if s := b.newest(other)["status"]; other != claimed && s != BoardPaused {
					t.Errorf("open task %s of %v is %v, want %s", other, g, s, BoardPaused)
				}
			}
		})
	}
}
