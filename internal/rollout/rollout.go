// Package rollout is the Flyerbase rollout engine: one state machine that
// moves traffic from a stable revision to a candidate revision in steps,
// checks metrics at every step, and promotes or rolls back.
//
// The engine knows nothing about what a revision is. A Router applies the
// traffic split to one kind of artifact: a ruleset pointer in the rules
// engine, the traffic block of a Knative Service, or the revision new agent
// sessions start on. See docs/rollouts.md and ADR-0011.
package rollout

import (
	"errors"
	"fmt"
	"time"
)

// Kind is the kind of artifact a rollout moves.
type Kind string

// Artifact kinds known today. Routers register for a kind.
const (
	KindRuleSet  Kind = "ruleset"
	KindFunction Kind = "function"
	KindAgent    Kind = "agent"
	KindSite     Kind = "site"
	KindConfig   Kind = "config"
	// KindRelease moves several targets together (spec section 12,
	// coordinated releases). Its revisions are in Spec.Members.
	KindRelease Kind = "release"
)

// Member is one target of a release.
type Member struct {
	Kind      Kind   `json:"kind"`
	Target    string `json:"target"`
	Stable    string `json:"stable"`
	Candidate string `json:"candidate"`
}

// Step is one stage of a rollout. Weight is the percentage of traffic (or of
// cohort keys) the candidate serves. Mirror sends a copy of stable traffic to
// the candidate without letting it act: shadow evaluation for rules, dry-run
// delivery for functions, shadow steps for agents. A step with Weight 0 and
// Mirror true is pure shadow.
type Step struct {
	Weight int           `json:"weight"`
	Mirror bool          `json:"mirror,omitempty"`
	Hold   time.Duration `json:"hold,omitempty"`
	// Pause waits for Resume after Hold has passed, for a human look.
	Pause bool `json:"pause,omitempty"`
}

// Check is one success metric, evaluated at every Interval while the
// candidate sees traffic. The query may use {{stable}}, {{candidate}},
// {{rollout}} and {{target}}, which are replaced before it is sent.
type Check struct {
	Name  string   `json:"name"`
	Query string   `json:"query"`
	Max   *float64 `json:"max,omitempty"`
	Min   *float64 `json:"min,omitempty"`
	// FailureLimit is how many consecutive breaches are tolerated; the next
	// one rolls back. 0 means the first breach rolls back.
	FailureLimit int `json:"failureLimit,omitempty"`
	// RequireData treats "no samples" as a breach. Off by default, because a
	// canary at 1% often has no traffic yet.
	RequireData bool `json:"requireData,omitempty"`
}

// Strategy is how a rollout proceeds.
type Strategy struct {
	Steps    []Step        `json:"steps"`
	Checks   []Check       `json:"checks,omitempty"`
	Interval time.Duration `json:"interval,omitempty"`
}

// Spec is what the caller asks for: move Target from Stable to Candidate.
type Spec struct {
	ID        string   `json:"id"`
	Kind      Kind     `json:"kind"`
	Target    string   `json:"target"` // e.g. the function or ruleset name
	Stable    string   `json:"stable"`
	Candidate string   `json:"candidate"`
	Strategy  Strategy `json:"strategy"`
	// Members are the targets of a release. Every step applies to all of
	// them, and a breach rolls all of them back.
	Members []Member `json:"members,omitempty"`
}

// Targets returns the (kind, target) pairs a rollout moves.
func (s *Spec) Targets() []Member {
	if s.Kind == KindRelease {
		return s.Members
	}
	return []Member{{Kind: s.Kind, Target: s.Target, Stable: s.Stable, Candidate: s.Candidate}}
}

// Phase is where a rollout is.
type Phase string

// Phases. Promoted and RolledBack are terminal.
const (
	Pending     Phase = ""
	Progressing Phase = "Progressing"
	Paused      Phase = "Paused"
	Promoted    Phase = "Promoted"
	RolledBack  Phase = "RolledBack"
)

// Terminal reports whether nothing more will happen.
func (p Phase) Terminal() bool { return p == Promoted || p == RolledBack }

// Status is the observed state. It is plain data so a store can persist it.
type Status struct {
	Phase       Phase          `json:"phase"`
	Step        int            `json:"step"`
	Weight      int            `json:"weight"`
	Mirror      bool           `json:"mirror,omitempty"`
	StepStarted time.Time      `json:"stepStarted"`
	Failures    map[string]int `json:"failures,omitempty"`
	Resumed     bool           `json:"resumed,omitempty"`
	Message     string         `json:"message,omitempty"`
	Updated     time.Time      `json:"updated"`
}

// Rollout is a spec and its status.
type Rollout struct {
	Spec   Spec   `json:"spec"`
	Status Status `json:"status"`
}

// Traffic is the split a Router applies.
type Traffic struct {
	Stable    string
	Candidate string
	Weight    int
	Mirror    bool
}

// Traffic returns the split the status asks for.
func (r *Rollout) Traffic() Traffic {
	t := Traffic{Stable: r.Spec.Stable, Candidate: r.Spec.Candidate, Weight: r.Status.Weight, Mirror: r.Status.Mirror}
	if r.Status.Phase == RolledBack {
		t.Weight, t.Mirror = 0, false
	}
	return t
}

// ErrInvalid wraps spec validation failures.
var ErrInvalid = errors.New("invalid rollout")

// DefaultInterval is used when a strategy sets none.
const DefaultInterval = 30 * time.Second

// Validate checks a spec before it starts.
func (s *Spec) Validate() error {
	switch {
	case s.ID == "":
		return fmt.Errorf("%w: id is required", ErrInvalid)
	case s.Kind == "":
		return fmt.Errorf("%w: kind is required", ErrInvalid)
	case s.Kind == KindRelease:
		if err := s.validateMembers(); err != nil {
			return err
		}
	case len(s.Members) > 0:
		return fmt.Errorf("%w: only a release has members", ErrInvalid)
	case s.Stable == "" || s.Candidate == "":
		return fmt.Errorf("%w: stable and candidate revisions are required", ErrInvalid)
	case s.Stable == s.Candidate:
		return fmt.Errorf("%w: candidate %q is already stable", ErrInvalid, s.Candidate)
	}
	if len(s.Strategy.Steps) == 0 {
		return fmt.Errorf("%w: at least one step is required", ErrInvalid)
	}
	for i, st := range s.Strategy.Steps {
		if st.Weight < 0 || st.Weight > 100 {
			return fmt.Errorf("%w: step %d weight %d is outside 0..100", ErrInvalid, i, st.Weight)
		}
		if st.Hold < 0 {
			return fmt.Errorf("%w: step %d hold is negative", ErrInvalid, i)
		}
	}
	names := map[string]bool{}
	for _, c := range s.Strategy.Checks {
		if c.Name == "" || c.Query == "" {
			return fmt.Errorf("%w: every check needs a name and a query", ErrInvalid)
		}
		if names[c.Name] {
			return fmt.Errorf("%w: duplicate check %q", ErrInvalid, c.Name)
		}
		names[c.Name] = true
		if c.Max == nil && c.Min == nil {
			return fmt.Errorf("%w: check %q needs max or min", ErrInvalid, c.Name)
		}
	}
	return nil
}

func (s *Spec) validateMembers() error {
	if len(s.Members) == 0 {
		return fmt.Errorf("%w: a release needs members", ErrInvalid)
	}
	seen := map[string]bool{}
	for i, m := range s.Members {
		switch {
		case m.Kind == "" || m.Kind == KindRelease:
			return fmt.Errorf("%w: member %d: kind %q", ErrInvalid, i, m.Kind)
		case m.Target == "":
			return fmt.Errorf("%w: member %d: target is required", ErrInvalid, i)
		case m.Stable == "" || m.Candidate == "" || m.Stable == m.Candidate:
			return fmt.Errorf("%w: member %s: needs distinct stable and candidate revisions", ErrInvalid, m.Target)
		}
		k := string(m.Kind) + "/" + m.Target
		if seen[k] {
			return fmt.Errorf("%w: member %s listed twice", ErrInvalid, k)
		}
		seen[k] = true
	}
	return nil
}

func (s *Spec) interval() time.Duration {
	if s.Strategy.Interval > 0 {
		return s.Strategy.Interval
	}
	return DefaultInterval
}

// Canary returns a common strategy: shadow, then 5, 25 and 50 percent, each
// held for hold, then promote.
func Canary(hold time.Duration, checks ...Check) Strategy {
	return Strategy{Steps: []Step{
		{Mirror: true, Hold: hold},
		{Weight: 5, Hold: hold},
		{Weight: 25, Hold: hold},
		{Weight: 50, Hold: hold},
	}, Checks: checks}
}

// BlueGreen returns a strategy that previews the candidate, waits for a
// human, then switches all traffic at once.
func BlueGreen() Strategy {
	return Strategy{Steps: []Step{{Weight: 0, Pause: true}}}
}
