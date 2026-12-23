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
// for a later version (minVersion) or for a strong read. Writes are checked
// against the newest version.
type laggingBoard struct {
	mu  sync.Mutex
	seq uint64
	// settled is the last version plain reads show.
	settled uint64
	docs    map[string][]boardVersion
	// after runs once, right after the first write to its document.
	after map[string]func(b *laggingBoard)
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
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	vs := b.docs[id]
	if len(vs) == 0 {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	last := vs[len(vs)-1]
	switch r.Method {
	case http.MethodGet:
		read := last
		if len(vs) > 1 && r.URL.Query().Get("consistency") != "strong" {
			want, _ := strconv.ParseUint(r.URL.Query().Get("minVersion"), 10, 64)
			for i := len(vs) - 1; i > 0 && read.version > b.settled && vs[i-1].version >= want; i-- {
				read = vs[i-1]
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"path": "boards/" + id, "data": read.data, "version": read.version})
	case http.MethodPatch:
		if m := strings.Trim(r.Header.Get("If-Match"), `"`); m != "" && m != strconv.FormatUint(last.version, 10) {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "version conflict", "path": "boards/" + id, "version": last.version})
			return
		}
		var fields map[string]any
		_ = json.NewDecoder(r.Body).Decode(&fields)
		v := b.put(id, fields)
		if f := b.after[id]; f != nil {
			delete(b.after, id)
			f(b)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"path": "boards/" + id, "version": v})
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

func stallName() string {
	b := make([]byte, 12)
	for i := range b {
		b[i] = byte('a' + rand.IntN(26))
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

// free is the goal's tasks that nobody has touched, in its order. It starts
// with the goal's first task, ends with its last and has one between them.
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
func (g stallGoal) open() []string { return append(g.free(), g.released) }

// rejectAndStall has the checker reject task id of a goal that stalls at
// its first setback, and returns the board and what the tool answered.
func rejectAndStall(t *testing.T, g stallGoal, id string, maxAttempts int, after func(b *laggingBoard)) (*laggingBoard, map[string]any) {
	t.Helper()
	lead, writer, checker, role := stallName(), stallName(), stallName(), stallName()
	b := &laggingBoard{docs: map[string][]boardVersion{}, after: map[string]func(*laggingBoard){}}
	list := make([]any, 0, len(g.tasks))
	for _, task := range g.tasks {
		list = append(list, task)
	}
	b.put(g.id, map[string]any{"role": v1alpha1.RoleLead, "status": BoardClaimed, "tasks": list})
	for _, task := range g.tasks {
		b.put(task, map[string]any{"parent": g.id, "role": role, "status": BoardOpen})
	}
	claimed := func() map[string]any {
		return map[string]any{"status": BoardClaimed, "claim": map[string]any{"agent": stallName()}}
	}
	b.put(g.held, claimed())
	b.put(g.released, claimed())
	b.put(id, map[string]any{"status": BoardClaimed, "claim": map[string]any{"agent": writer}})
	b.put(id, map[string]any{"status": BoardDone, "result": map[string]any{"ok": true}})
	b.settled = b.seq
	b.put(g.late, claimed())
	b.put(g.released, map[string]any{"status": BoardOpen, "claim": nil})
	if after != nil {
		b.after[id] = after
	}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: stallName()}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: lead, Roles: []string{v1alpha1.RoleLead}}, {Agent: writer, Roles: []string{role}}, {Agent: checker}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Lead:    &v1alpha1.SwarmLead{Agent: lead, MaxStalls: 1},
		Verify:  &v1alpha1.SwarmVerify{Agent: checker, Per: v1alpha1.VerifyTask, MaxAttempts: maxAttempts},
	}}
	tools, err := SwarmTools(sw, checker, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := event.New(event.DocumentCreated, "documents/inbox/x", event.Origin{Source: "//test", AuthType: event.AuthSystem}, nil)
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{"id": id, "verdict": BoardRejected, "findings": stallName()})
	res, err := tools[ToolSwarmVerify].Run(context.Background(), Env{DataURL: srv.URL, Session: &Session{ID: "s", Trigger: tr}}, "c1", in)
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
	for _, c := range []struct {
		name string
		pick func(free []string) string
	}{
		{"first", func(free []string) string { return free[0] }},
		{"in the middle", func(free []string) string { return free[1+rand.IntN(len(free)-2)] }},
		{"last", func(free []string) string { return free[len(free)-1] }},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newStallGoal()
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
}

// Pausing goes by the task's state in the log, not by what the rejection
// wrote: one a member claims right after the rejection stays theirs.
func TestStallLeavesATaskClaimedMeanwhile(t *testing.T) {
	g, quick := newStallGoal(), stallName()
	id := g.free()[rand.IntN(len(g.free()))]
	b, _ := rejectAndStall(t, g, id, 3, func(b *laggingBoard) {
		b.put(id, map[string]any{"status": BoardClaimed, "claim": map[string]any{"agent": quick}})
	})
	d := b.newest(id)
	if c, _ := d["claim"].(map[string]any); d["status"] != BoardClaimed || c["agent"] != quick {
		t.Fatalf("the claimed task is now %v, held by %v", d["status"], d["claim"])
	}
}
