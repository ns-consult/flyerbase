package console

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/event"
)

// AddTaskRequest is the console's form for a task added by hand.
type AddTaskRequest struct {
	// Topic is what should be true when the task is done.
	Topic string `json:"topic"`
	Role  string `json:"role"`
	// Area groups the task on the map.
	Area string `json:"area,omitempty"`
	// Parent is the goal the task belongs to; DependsOn the tasks it waits for.
	Parent    string   `json:"parent,omitempty"`
	DependsOn []string `json:"dependsOn,omitempty"`
	// Check is the test that proves the task, for the worker and the verifier.
	Check string `json:"check,omitempty"`
}

// addTask posts an open task on the swarm's board, written as the operator
// like a run's goal, so the members that react to the role pick it up.
func (s *Server) addTask(w http.ResponseWriter, r *http.Request) {
	if s.writable(w, r) {
		return
	}
	if s.BoardLog == nil {
		http.Error(w, "adding tasks needs the run controller (console.runs.enabled)", http.StatusForbidden)
		return
	}
	sw := s.findSwarm(r.PathValue("name"))
	if sw == nil {
		http.Error(w, "no such swarm", http.StatusNotFound)
		return
	}
	var req AddTaskRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	req.Topic, req.Area, req.Check = strings.TrimSpace(req.Topic), strings.TrimSpace(req.Area), strings.TrimSpace(req.Check)
	switch {
	case req.Topic == "" || len(req.Topic) > 2000:
		http.Error(w, "topic must be 1 to 2000 characters", http.StatusBadRequest)
		return
	case !sw.HasRole(req.Role):
		http.Error(w, fmt.Sprintf("swarm %s has no role %q", sw.Metadata.Name, req.Role), http.StatusBadRequest)
		return
	case len(req.Area) > 80 || len(req.Check) > 2000 || len(req.DependsOn) > 20:
		http.Error(w, "area, check or dependsOn too long", http.StatusBadRequest)
		return
	}
	for _, id := range append([]string{req.Parent}, req.DependsOn...) {
		if strings.ContainsAny(id, "/ ") {
			http.Error(w, fmt.Sprintf("task id %q must not contain / or spaces", id), http.StatusBadRequest)
			return
		}
	}
	id := "task-" + strings.TrimPrefix(runName("t"), "t-")
	path := sw.Spec.Board.Collection + "/" + id
	author := "console/" + s.Namespace
	brief := map[string]any{"objective": req.Topic}
	if req.Area != "" {
		brief["area"] = req.Area
	}
	if req.Check != "" {
		brief["checks"] = []any{req.Check}
	}
	doc := map[string]any{"topic": req.Topic, "role": req.Role, "status": agent.BoardOpen, "author": author,
		"postedAt": s.now().UTC().Format(time.RFC3339), "brief": brief}
	if req.Parent != "" {
		doc["parent"] = req.Parent
	}
	if len(req.DependsOn) > 0 {
		doc["dependsOn"] = req.DependsOn
	}
	ev, err := event.New(event.DocumentCreated, docSubject(path), event.Origin{
		Source:   fmt.Sprintf("//flyerbase/projects/%s/envs/%s/databases/%s", s.Project, s.Env, s.Database),
		AuthType: event.AuthOperator, AuthID: author, Sensitivity: event.Internal,
	}, event.DocumentData{New: doc})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := s.BoardLog.Append(r.Context(), path, 0, ev); err != nil {
		http.Error(w, "post the task: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, map[string]string{"id": id, "path": path})
}
