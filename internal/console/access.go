package console

import (
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/siteauth"
)

// Viewer is who is looking at the console and whether they may change
// things. Without sign-in (Server.Site nil) the console is only reachable
// inside the cluster, and everyone who reaches it may.
type Viewer = siteauth.Viewer

// maxPublicLive caps visitors' open live feeds, so a crowd can't hold every
// NATS consumer the console may make.
const maxPublicLive = 64

var publicLive atomic.Int64

func (s *Server) viewer(r *http.Request) Viewer {
	if s.Site == nil {
		return Viewer{CanWrite: true}
	}
	return s.Site.Viewer(r)
}

// public reports whether r gets the visitor's view: sign-in is on and r is
// not a signed-in owner.
func (s *Server) public(r *http.Request) bool {
	return s.Site != nil && !s.Site.Owner(r)
}

const publicError = "Some parts of this page could not be read just now."

func publicErrors(errs []string) []string {
	if len(errs) == 0 {
		return nil
	}
	return []string{publicError}
}

// aPerson stands in for anyone on the board who is not one of the swarm's
// agents: visitors never see people's ids.
const aPerson = "a person"

// members is the set of agent names in a swarm.
func members(sw *v1alpha1.Swarm) map[string]bool {
	m := map[string]bool{}
	if sw == nil {
		return m
	}
	for _, mb := range sw.Spec.Members {
		m[mb.Agent] = true
	}
	if sw.Spec.Lead != nil {
		m[sw.Spec.Lead.Agent] = true
	}
	if sw.Spec.Verify != nil {
		m[sw.Spec.Verify.Agent] = true
	}
	return m
}

func publicName(name string, agents map[string]bool) string {
	if name == "" || agents[name] {
		return name
	}
	return aPerson
}

// publicTask keeps what a visitor may see of a task: where it is in the
// work, not what is in it. Fields are copied by name, so a field added to
// Task later stays private until it is listed here.
func publicTask(t Task, agents map[string]bool) Task {
	out := Task{
		ID: t.ID, Topic: t.Topic, Role: t.Role, Status: t.Status, PostedAt: t.PostedAt, Updated: t.Updated,
		Correlation: t.Correlation, Parent: t.Parent, DependsOn: t.DependsOn, Rounds: t.Rounds,
		Stalls: t.Stalls, Stalled: t.Stalled, Attempts: t.Attempts, Rejected: t.Rejected, LastTry: t.LastTry, Author: publicName(t.Author, agents),
	}
	if a, ok := t.Claim["agent"].(string); ok {
		out.Claim = map[string]any{"agent": publicName(a, agents)}
	}
	// The brief's area is a short label the map groups tiles by.
	if v, ok := t.Brief["area"].(string); ok {
		out.Brief = map[string]any{"area": v}
	}
	if v, ok := t.Verification["verdict"].(string); ok {
		out.Verification = map[string]any{"verdict": v}
	}
	if v, ok := t.Release["reason"].(string); ok {
		out.Release = map[string]any{"reason": v}
	}
	return out
}

// publicService keeps a service's name and health, not its messages or
// addresses.
func publicService(sv Service) Service {
	return Service{Name: sv.Name, Kind: sv.Kind, State: sv.State, Ready: sv.Ready, Desired: sv.Desired}
}

// publicRun keeps a run's progress and budget, not its goal text, which
// can quote a brief. Its correlation is on its public tasks already, and
// tells the map which of them ended with it.
func publicRun(r RunView) RunView {
	return RunView{Name: r.Name, Created: r.Created,
		Spec:   v1alpha1.SwarmRunSpec{Swarm: r.Spec.Swarm, Role: r.Spec.Role, Budget: r.Spec.Budget, Stop: r.Spec.Stop},
		Status: v1alpha1.SwarmRunStatus{Phase: r.Status.Phase, Correlation: r.Status.Correlation, Tasks: r.Status.Tasks, Tokens: r.Status.Tokens, Sessions: r.Status.Sessions, Rounds: r.Status.Rounds, Stalls: r.Status.Stalls, StartedAt: r.Status.StartedAt, FinishedAt: r.Status.FinishedAt}}
}

func publicOverview(o Overview) Overview {
	o.Namespace = ""
	for i := range o.Services {
		o.Services[i] = publicService(o.Services[i])
	}
	o.Errors = publicErrors(o.Errors)
	return o
}

// publicSwarm strips a swarm page down to the visitor's view.
func publicSwarm(d SwarmDetail, sw *v1alpha1.Swarm) SwarmDetail {
	agents := members(sw)
	for i := range d.Board {
		d.Board[i] = publicTask(d.Board[i], agents)
	}
	for i := range d.Sessions {
		d.Sessions[i].Reason = ""
		d.Sessions[i].Agent = publicName(d.Sessions[i].Agent, agents)
	}
	for i := range d.Members {
		if f := d.Members[i].Function; f != nil {
			p := publicService(*f)
			d.Members[i].Function = &p
		}
	}
	for i := range d.Runs {
		d.Runs[i] = publicRun(d.Runs[i])
	}
	d.Errors = publicErrors(d.Errors)
	return d
}

// publicActivity strips one live feed line.
func publicActivity(a Activity, agents map[string]bool) Activity {
	a.Agent = publicName(a.Agent, agents)
	switch a.Kind {
	case "ended":
		// agentActivity appends ": reason"; the reason is the agent's own text.
		if i := strings.Index(a.Text, ": "); i >= 0 {
			a.Text = a.Text[:i]
		}
	case "board":
		if a.Task == nil {
			a.Text = "a task was removed"
			break
		}
		t := publicTask(*a.Task, agents)
		a.Task = &t
	}
	return a
}
