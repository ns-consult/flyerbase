package console

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"strings"
	"time"

	"encoding/json"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

var swarmRunsGVR = schema.GroupVersionResource{Group: "flyerbase.dev", Version: "v1alpha1", Resource: "swarmruns"}

// RunStore is where runs are recorded for the model gateway
// (modelgw.KVRuns).
type RunStore interface {
	modelgw.RunStore
	Put(ctx context.Context, r modelgw.Run) error
	All(ctx context.Context) ([]modelgw.Run, error)
}

// Runs is the SwarmRun controller (ADR-0015). Each pass lists the
// namespace's SwarmRuns, posts the goal of a new one on its swarm's board,
// follows every running one by its correlation and writes its status. A run
// that ends, or whose SwarmRun is deleted, is marked over for the model
// gateway, which then refuses its agents' calls.
type Runs struct {
	*Server
	// Log is the database's commit log, where goals are posted.
	Log   *commitlog.Sharded
	Store RunStore
	// Interval between passes. Zero means 3s.
	Interval time.Duration
}

// Loop runs passes until ctx ends.
func (r *Runs) Loop(ctx context.Context) error {
	iv := r.Interval
	if iv <= 0 {
		iv = 3 * time.Second
	}
	t := time.NewTicker(iv)
	defer t.Stop()
	for {
		if err := r.Pass(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("swarm runs", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Pass reconciles every SwarmRun once.
func (r *Runs) Pass(ctx context.Context) error {
	list, err := r.Kube.Resource(swarmRunsGVR).Namespace(r.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list swarmruns: %w", err)
	}
	live := map[string]bool{}
	cache := passCache{boards: map[string][]Task{}, sessions: map[string][]Session{}}
	var errs []error
	for i := range list.Items {
		var run v1alpha1.SwarmRun
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(list.Items[i].Object, &run); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", list.Items[i].GetName(), err))
			continue
		}
		live[r.Namespace+"/"+run.Name] = true
		next, err := r.reconcile(ctx, &run, &cache)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", run.Name, err))
		}
		if next != nil && !statusEqual(run.Status, *next) {
			if err := r.writeStatus(ctx, &list.Items[i], *next); err != nil {
				errs = append(errs, fmt.Errorf("%s status: %w", run.Name, err))
			}
		}
	}
	// A deleted SwarmRun stops its run: agents still reacting to its goal
	// get no more model calls.
	all, err := r.Store.All(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, sw := range r.Swarms {
		if err := r.sweep(ctx, &cache, sw); err != nil {
			errs = append(errs, fmt.Errorf("swarm %s leases: %w", sw.Metadata.Name, err))
		}
	}
	for _, rec := range all {
		if strings.HasPrefix(rec.Name, r.Namespace+"/") && !live[rec.Name] && !rec.Stopped {
			rec.Stopped = true
			if err := r.Store.Put(ctx, rec); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// sweep puts board tasks whose claims lapsed back to open, keeping the
// attempt (#350). The write wakes members through their board triggers,
// so a task whose claimant died is picked up again without waiting for
// someone to try it. It is conditional on the version read: a heartbeat
// or a completion that got there first wins.
func (r *Runs) sweep(ctx context.Context, c *passCache, sw *v1alpha1.Swarm) error {
	tasks, err := r.board(ctx, c, sw)
	if err != nil {
		return err
	}
	now := r.now().UTC()
	var errs []error
	for _, t := range tasks {
		if lapsed, _ := agent.Lapsed(sw, map[string]any{"status": t.Status, "role": t.Role, "claim": t.Claim}, now); !lapsed {
			continue
		}
		path := sw.Spec.Board.Collection + "/" + t.ID
		l, err := r.Log.Log(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		cur, version, found, err := l.Current(ctx, path)
		if err != nil || !found {
			errs = append(errs, err)
			continue
		}
		var d event.DocumentData
		if err := json.Unmarshal(cur.Data, &d); err != nil || d.New == nil {
			continue
		}
		lapsed, why := agent.Lapsed(sw, d.New, now)
		if !lapsed {
			continue
		}
		next := map[string]any{}
		for k, v := range d.New {
			next[k] = v
		}
		for k, v := range agent.LapseFields(d.New, why, now) {
			next[k] = v
		}
		ev, err := event.CausedBy(cur, event.DocumentUpdated, docSubject(path), event.Origin{
			Source:   fmt.Sprintf("//flyerbase/projects/%s/envs/%s/databases/%s", r.Project, r.Env, r.Database),
			AuthType: event.AuthOperator, AuthID: "console/leases", Sensitivity: event.Internal,
		}, event.DocumentData{Old: d.New, New: next, UpdateMask: []string{"attempts", "claim", "status"}})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := l.Append(ctx, path, version, ev); err != nil && !errors.Is(err, commitlog.ErrConflict) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// passCache reads each swarm's board and sessions once per pass.
type passCache struct {
	boards   map[string][]Task
	sessions map[string][]Session
}

func (r *Runs) board(ctx context.Context, c *passCache, sw *v1alpha1.Swarm) ([]Task, error) {
	if t, ok := c.boards[sw.Metadata.Name]; ok {
		return t, nil
	}
	t, err := r.Server.board(ctx, sw)
	if err == nil {
		c.boards[sw.Metadata.Name] = t
	}
	return t, err
}

func (r *Runs) runSessions(ctx context.Context, c *passCache, sw *v1alpha1.Swarm) ([]Session, error) {
	if s, ok := c.sessions[sw.Metadata.Name]; ok {
		return s, nil
	}
	s, err := r.sessions(ctx, sw)
	if err == nil {
		c.sessions[sw.Metadata.Name] = s
	}
	return s, err
}

var notBoardID = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// docSubject is a document event's subject, as the Data API writes it.
// Agents match their triggers on it (documents/boards/*), so an event with
// the bare path would wake nobody.
func docSubject(path string) string { return "documents/" + path }

// GoalID is the board document id of a run's goal task.
func GoalID(run string) string {
	id := "run-" + notBoardID.ReplaceAllString(run, "-")
	if len(id) > 100 {
		id = id[:100]
	}
	return id
}

// reconcile returns the run's next status (nil: leave it).
func (r *Runs) reconcile(ctx context.Context, run *v1alpha1.SwarmRun, c *passCache) (*v1alpha1.SwarmRunStatus, error) {
	st := run.Status.DeepCopy()
	st.ObservedGeneration = run.Generation
	name := r.Namespace + "/" + run.Name
	if v1alpha1.RunFinal(st.Phase) {
		return st, r.over(ctx, name, st, run)
	}
	sw := r.findSwarm(run.Spec.Swarm)
	if sw == nil {
		return r.finish(ctx, name, st, run, v1alpha1.RunFailed, fmt.Sprintf("no swarm %q: the model gateway loads only the swarms in modelgw.swarms", run.Spec.Swarm))
	}
	role := sw.GoalRole(run.Spec.Role)
	if !sw.HasRole(role) {
		return r.finish(ctx, name, st, run, v1alpha1.RunFailed, fmt.Sprintf("swarm %s has no role %q to take the goal", sw.Metadata.Name, role))
	}
	if st.Correlation == "" {
		if run.Spec.Stop {
			return r.finish(ctx, name, st, run, v1alpha1.RunStopped, "stopped before it started")
		}
		if err := r.post(ctx, run, sw, role, st); err != nil {
			st.Phase, st.Reason = v1alpha1.RunPending, err.Error()
			return st, err
		}
		if err := r.Store.Put(ctx, modelgw.Run{Correlation: st.Correlation, Name: name, Tokens: run.Spec.Budget.Tokens}); err != nil {
			return st, err
		}
	}
	if run.Spec.Stop {
		return r.finish(ctx, name, st, run, v1alpha1.RunStopped, "stopped by spec.stop")
	}

	tasks, err := r.board(ctx, c, sw)
	if err != nil {
		return st, err
	}
	goalID := GoalID(run.Name)
	st.Tasks = map[string]int{}
	goalStatus := ""
	var goal Task
	for _, t := range tasks {
		if t.Correlation != st.Correlation {
			continue
		}
		st.Tasks[t.Status]++
		if t.ID == goalID {
			goalStatus, goal = t.Status, t
			st.Rounds, st.Stalls = t.Rounds, t.Stalls
		}
	}
	sessions, err := r.runSessions(ctx, c, sw)
	if err != nil {
		return st, err
	}
	st.Sessions = 0
	for _, se := range sessions {
		if se.Correlation == st.Correlation {
			st.Sessions++
		}
	}
	if r.Budget != nil {
		used, err := r.Budget.Used(ctx, modelgw.RunKey(st.Correlation))
		if err != nil {
			return st, err
		}
		st.Tokens = used
	}
	rec, ok, err := r.Store.Run(ctx, st.Correlation)
	if err != nil {
		return st, err
	}
	if !ok || rec.Tokens != run.Spec.Budget.Tokens {
		if err := r.Store.Put(ctx, modelgw.Run{Correlation: st.Correlation, Name: name, Tokens: run.Spec.Budget.Tokens}); err != nil {
			return st, err
		}
	}
	// With a required check of the goal, done is not the end: the
	// verifier's verdict is.
	v := sw.Spec.Verify
	verdictNeeded := v != nil && v.Required && v.VerifyPer() == v1alpha1.VerifyGoal
	switch {
	case goalStatus == agent.BoardVerified || (goalStatus == agent.BoardDone && !verdictNeeded):
		return r.finish(ctx, name, st, run, v1alpha1.RunSucceeded, "the goal task is "+goalStatus)
	case goalStatus == agent.BoardRejected:
		reason := "the goal task was rejected"
		if goal.Findings != "" {
			reason += ": " + goal.Findings
		}
		return r.finish(ctx, name, st, run, v1alpha1.RunFailed, reason)
	case run.Spec.Budget.Tokens > 0 && st.Tokens >= run.Spec.Budget.Tokens:
		return r.finish(ctx, name, st, run, v1alpha1.RunBudgetExhausted, fmt.Sprintf("used %d of %d tokens", st.Tokens, run.Spec.Budget.Tokens))
	}
	st.Phase = v1alpha1.RunRunning
	switch {
	case goalStatus == agent.BoardDone:
		st.Reason = "the goal is done; waiting for " + v.Agent + " to verify it"
	case goalStatus == agent.BoardClaimed && goal.Stalled:
		st.Reason = fmt.Sprintf("stalled after %d setbacks in a row: open tasks are paused until the lead %s replans", st.Stalls, sw.Spec.Lead.Agent)
	case goalStatus == agent.BoardClaimed && sw.Spec.Lead != nil:
		st.Reason = fmt.Sprintf("the lead %s has the goal: round %d of %d", sw.Spec.Lead.Agent, st.Rounds, sw.Spec.Lead.Rounds())
	case goalStatus == agent.BoardClaimed:
		st.Reason = "the goal is claimed"
	default:
		st.Reason = "waiting for a member with role " + role + " to claim the goal"
	}
	return st, nil
}

// post appends the goal task to the board. If an earlier pass posted it but
// could not record the status, the document is already there: the run
// takes it over when it is the run's own.
func (r *Runs) post(ctx context.Context, run *v1alpha1.SwarmRun, sw *v1alpha1.Swarm, role string, st *v1alpha1.SwarmRunStatus) error {
	path := sw.Spec.Board.Collection + "/" + GoalID(run.Name)
	author := "swarmrun/" + r.Namespace + "/" + run.Name
	data := map[string]any{"goal": run.Spec.Goal.Text}
	if run.Spec.Goal.DoneWhen != "" {
		data["doneWhen"] = run.Spec.Goal.DoneWhen
	}
	if run.Spec.Data != nil && len(run.Spec.Data.Raw) > 0 {
		var extra any
		if err := json.Unmarshal(run.Spec.Data.Raw, &extra); err == nil {
			data["input"] = extra
		}
	}
	doc := map[string]any{
		"topic": run.Spec.Goal.Text, "role": role, "status": agent.BoardOpen, "author": author,
		"run": run.Name, "postedAt": r.now().UTC().Format(time.RFC3339), "data": data,
	}
	ev, err := event.New(event.DocumentCreated, docSubject(path), event.Origin{
		Source:   fmt.Sprintf("//flyerbase/projects/%s/envs/%s/databases/%s", r.Project, r.Env, r.Database),
		AuthType: event.AuthOperator, AuthID: author, Sensitivity: event.Internal,
	}, event.DocumentData{New: doc})
	if err != nil {
		return err
	}
	_, err = r.Log.Append(ctx, path, 0, ev)
	if errors.Is(err, commitlog.ErrConflict) {
		l, lerr := r.Log.Log(path)
		if lerr != nil {
			return lerr
		}
		cur, _, found, cerr := l.Current(ctx, path)
		if cerr != nil {
			return cerr
		}
		if !found || cur.AuthID != author {
			return fmt.Errorf("board document %s already exists and is not this run's goal", path)
		}
		ev = cur
	} else if err != nil {
		return fmt.Errorf("post the goal: %w", err)
	}
	now := metav1.NewTime(r.now())
	st.Correlation, st.Goal, st.Phase, st.StartedAt = ev.CorrelationID, path, v1alpha1.RunRunning, &now
	st.Reason = "goal posted"
	return nil
}

// finish moves the run to a final phase and marks it over for the gateway.
func (r *Runs) finish(ctx context.Context, name string, st *v1alpha1.SwarmRunStatus, run *v1alpha1.SwarmRun, phase, reason string) (*v1alpha1.SwarmRunStatus, error) {
	st.Phase, st.Reason = phase, reason
	if st.FinishedAt == nil {
		now := metav1.NewTime(r.now())
		st.FinishedAt = &now
	}
	return st, r.over(ctx, name, st, run)
}

func (r *Runs) over(ctx context.Context, name string, st *v1alpha1.SwarmRunStatus, run *v1alpha1.SwarmRun) error {
	if st.Correlation == "" {
		return nil
	}
	rec, ok, err := r.Store.Run(ctx, st.Correlation)
	if err != nil || (ok && rec.Stopped) {
		return err
	}
	return r.Store.Put(ctx, modelgw.Run{Correlation: st.Correlation, Name: name, Tokens: run.Spec.Budget.Tokens, Stopped: true})
}

func (r *Runs) writeStatus(ctx context.Context, u *unstructured.Unstructured, st v1alpha1.SwarmRunStatus) error {
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&st)
	if err != nil {
		return err
	}
	u = u.DeepCopy()
	u.Object["status"] = raw
	_, err = r.Kube.Resource(swarmRunsGVR).Namespace(r.Namespace).UpdateStatus(ctx, u, metav1.UpdateOptions{})
	return err
}

func statusEqual(a, b v1alpha1.SwarmRunStatus) bool {
	return a.Phase == b.Phase && a.Reason == b.Reason && a.Correlation == b.Correlation && a.Goal == b.Goal &&
		maps.Equal(a.Tasks, b.Tasks) && a.Tokens == b.Tokens && a.Sessions == b.Sessions &&
		a.ObservedGeneration == b.ObservedGeneration && (a.FinishedAt == nil) == (b.FinishedAt == nil) &&
		(a.StartedAt == nil) == (b.StartedAt == nil)
}
