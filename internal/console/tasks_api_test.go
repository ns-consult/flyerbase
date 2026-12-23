package console

import (
	"bytes"
	"context"
	"net/http"
	"testing"
)

// A task added by hand lands open on the board, with its area, the test
// that proves it and the tasks it waits for, and shows on the swarm page.
func TestAddTask(t *testing.T) {
	f, r, _ := runsFixture(t)
	f.s.Launch = true
	post := func(body string) int {
		req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/api/swarms/triage/tasks", bytes.NewBufferString(body))
		req.Header.Set(ConsoleHeader, "1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if c := post(`{"topic":"x","role":"check"}`); c != http.StatusForbidden {
		t.Fatalf("without a board log: %d", c)
	}
	f.s.BoardLog = r.Log
	if c := post(`{"topic":"x","role":"judge"}`); c != http.StatusBadRequest {
		t.Fatalf("bad role: %d", c)
	}
	if c := post(`{"topic":"x","role":"check","dependsOn":["a/b"]}`); c != http.StatusBadRequest {
		t.Fatalf("bad id: %d", c)
	}
	if c := post(`{"topic":"Map fields match Firestore","role":"check","area":"Filters","dependsOn":["t0"],"check":"TestQuery/map_fields"}`); c != http.StatusCreated {
		t.Fatalf("add: %d", c)
	}
	var d SwarmDetail
	getJSON(t, f.srv.URL+"/api/swarms/triage", &d)
	var got *Task
	for i := range d.Board {
		if d.Board[i].Topic == "Map fields match Firestore" {
			got = &d.Board[i]
		}
	}
	if got == nil || got.Status != "open" || got.Role != "check" || got.Brief["area"] != "Filters" || len(got.DependsOn) != 1 {
		t.Fatalf("task = %+v", got)
	}
	l, err := r.Log.Log("boards/" + got.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ev, _, _, err := l.Current(context.Background(), "boards/"+got.ID); err != nil || ev.Subject != "documents/boards/"+got.ID {
		t.Fatalf("task event = %+v %v: no agent's trigger would match its subject", ev, err)
	}
	var o Overview
	getJSON(t, f.srv.URL+"/api/overview", &o)
	if !o.AddTasks {
		t.Fatal("overview does not offer adding tasks")
	}
}
