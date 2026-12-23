package agent

import (
	"context"
	"encoding/json"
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

// rejectAndStall has the checker reject task id of a goal that stalls at
// its first setback, and returns the board and what the tool answered.
func rejectAndStall(t *testing.T, id string, maxAttempts int, after func(b *laggingBoard)) (*laggingBoard, map[string]any) {
	t.Helper()
	b := &laggingBoard{docs: map[string][]boardVersion{}, after: map[string]func(*laggingBoard){}}
	b.put("goal", map[string]any{"role": v1alpha1.RoleLead, "status": BoardClaimed, "tasks": []any{"t1", "t2", "t3", "t4"}})
	for _, task := range []string{"t1", "t2", "t3", "t4"} {
		b.put(task, map[string]any{"parent": "goal", "role": "work", "status": BoardOpen})
	}
	b.put("t3", map[string]any{"status": BoardClaimed, "claim": map[string]any{"agent": "other"}})
	b.put(id, map[string]any{"status": BoardClaimed, "claim": map[string]any{"agent": "writer"}})
	b.put(id, map[string]any{"status": BoardDone, "result": map[string]any{"ok": true}})
	b.settled = b.seq
	if after != nil {
		b.after[id] = after
	}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "fix"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "lead", Roles: []string{v1alpha1.RoleLead}}, {Agent: "writer", Roles: []string{"work"}}, {Agent: "checker"}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Lead:    &v1alpha1.SwarmLead{Agent: "lead", MaxStalls: 1},
		Verify:  &v1alpha1.SwarmVerify{Agent: "checker", Per: v1alpha1.VerifyTask, MaxAttempts: maxAttempts},
	}}
	tools, err := SwarmTools(sw, "checker", nil)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := event.New(event.DocumentCreated, "documents/inbox/x", event.Origin{Source: "//test", AuthType: event.AuthSystem}, nil)
	if err != nil {
		t.Fatal(err)
	}
	in, _ := json.Marshal(map[string]any{"id": id, "verdict": BoardRejected, "findings": "breaks the build"})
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
// shows it as done.
func TestStallPausesTheRejectedTask(t *testing.T) {
	for _, id := range []string{"t1", "t2", "t4"} {
		t.Run(id, func(t *testing.T) {
			b, _ := rejectAndStall(t, id, 3, nil)
			if s := b.newest(id)["status"]; s != BoardPaused {
				t.Errorf("rejected task %s is %v, want %s", id, s, BoardPaused)
			}
			if a, _ := b.newest(id)["attempts"].([]any); len(a) != 1 {
				t.Errorf("rejected task %s keeps %d attempts, want 1", id, len(a))
			}
			for _, other := range []string{"t1", "t2", "t4"} {
				if s := b.newest(other)["status"]; s != BoardPaused {
					t.Errorf("open task %s is %v, want %s", other, s, BoardPaused)
				}
			}
			if s := b.newest("t3")["status"]; s != BoardClaimed {
				t.Errorf("task t3, which another member holds, is %v", s)
			}
			if b.newest("goal")["stalled"] != true {
				t.Error("the goal isn't stalled")
			}
		})
	}
	// Rejected for the last time, a task is out of attempts: the stall leaves
	// it rejected, and pauses only the open ones.
	t.Run("out of attempts", func(t *testing.T) {
		b, res := rejectAndStall(t, "t2", 1, nil)
		if s := b.newest("t2")["status"]; s != BoardRejected || res["reopened"] != false {
			t.Fatalf("a task out of attempts is %v (%v), want %s", s, res, BoardRejected)
		}
		if b.newest("t1")["status"] != BoardPaused {
			t.Fatalf("open task t1 is %v, want %s", b.newest("t1")["status"], BoardPaused)
		}
	})
}

// Pausing goes by the task's state in the log, not by what the rejection
// wrote: one a member claims right after the rejection stays theirs.
func TestStallLeavesATaskClaimedMeanwhile(t *testing.T) {
	b, _ := rejectAndStall(t, "t2", 3, func(b *laggingBoard) {
		b.put("t2", map[string]any{"status": BoardClaimed, "claim": map[string]any{"agent": "quick"}})
	})
	d := b.newest("t2")
	if c, _ := d["claim"].(map[string]any); d["status"] != BoardClaimed || c["agent"] != "quick" {
		t.Fatalf("the claimed task is now %v, held by %v", d["status"], d["claim"])
	}
}
