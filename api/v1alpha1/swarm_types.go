package v1alpha1

import (
	"fmt"
	"strings"
	"time"
)

// Swarm groups agents around shared state: a board every member reads and
// writes, roles whose tasks exactly one member claims, a token budget all
// member sessions share and a cap on how deep they may trigger each other.
// See docs/architecture/agents.md section 4 and docs/agents.md#swarms.
type Swarm struct {
	TypeMeta `json:",inline"`
	Metadata ObjectMeta `json:"metadata"`
	Spec     SwarmSpec  `json:"spec"`
}

// SwarmSpec is what a swarm is.
type SwarmSpec struct {
	// Members are the agents in the swarm, by Agent name.
	Members []SwarmMember `json:"members"`
	// Board is the shared blackboard.
	Board SwarmBoard `json:"board"`
	// Roles are kinds of work. A task for a role is claimed by exactly one
	// member that has the role.
	Roles []SwarmRole `json:"roles,omitempty"`
	// Budget is shared by every member session.
	Budget SwarmBudget `json:"budget,omitempty"`
	// MaxHops caps how many agents deep a chain inside the swarm may go;
	// it lowers, never raises, a member's own delegation.maxHops. Zero
	// means the members' own limits.
	MaxHops int `json:"maxHops,omitempty"`
}

// SwarmMember is one agent and the roles it takes work for.
type SwarmMember struct {
	Agent string   `json:"agent"`
	Roles []string `json:"roles,omitempty"`
}

// SwarmBoard is the collection that holds the board's documents. Members
// see changes through document triggers; claims are conditional writes.
type SwarmBoard struct {
	Collection string `json:"collection"`
}

// SwarmRole is a kind of work and how long a claim on it holds.
type SwarmRole struct {
	Name string `json:"name"`
	// Lease is how long a claim holds before another member may take the
	// task over, such as 5m. Empty means DefaultLease.
	Lease string `json:"lease,omitempty"`
}

// SwarmBudget bounds the whole swarm: tokens every member session draws
// on together within each window. Zero tokens means no swarm budget.
type SwarmBudget struct {
	Tokens int `json:"tokens,omitempty"`
	// Window is the period the tokens cover, such as 1h or 24h; the count
	// starts again at each window. Empty means DefaultBudgetWindow.
	Window string `json:"window,omitempty"`
}

// Defaults for empty fields.
const (
	// DefaultLease is a claim's lease when its role names none.
	DefaultLease = 5 * time.Minute
	// DefaultBudgetWindow is a swarm budget's window when it names none.
	DefaultBudgetWindow = 24 * time.Hour
)

// BudgetWindow is the period the swarm's tokens cover.
func (s *Swarm) BudgetWindow() time.Duration {
	if d, err := time.ParseDuration(s.Spec.Budget.Window); err == nil && d > 0 {
		return d
	}
	return DefaultBudgetWindow
}

// LoadSwarm reads a Swarm manifest (YAML or JSON).
func LoadSwarm(file string) (*Swarm, error) {
	var s Swarm
	if err := load(file, "Swarm", &s); err != nil {
		return nil, err
	}
	return &s, s.Validate()
}

// Validate checks a swarm.
func (s *Swarm) Validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if !contractName.MatchString(s.Metadata.Name) {
		add("metadata.name %q must be a DNS label", s.Metadata.Name)
	}
	roles := map[string]bool{}
	for i, r := range s.Spec.Roles {
		if !purposeID.MatchString(r.Name) {
			add("spec.roles[%d].name %q must be lower case letters, digits and -", i, r.Name)
		}
		if roles[r.Name] {
			add("spec.roles[%d]: role %s is declared twice", i, r.Name)
		}
		roles[r.Name] = true
		if r.Lease != "" {
			if d, err := time.ParseDuration(r.Lease); err != nil || d <= 0 {
				add("spec.roles[%d].lease %q must be a positive duration, such as 5m", i, r.Lease)
			}
		}
	}
	if len(s.Spec.Members) == 0 {
		add("spec.members needs at least one agent")
	}
	members := map[string]bool{}
	taken := map[string]bool{}
	for i, m := range s.Spec.Members {
		if !contractName.MatchString(m.Agent) {
			add("spec.members[%d].agent %q must be an Agent name", i, m.Agent)
		}
		if members[m.Agent] {
			add("spec.members[%d]: agent %s is listed twice", i, m.Agent)
		}
		members[m.Agent] = true
		for _, r := range m.Roles {
			if !roles[r] {
				add("spec.members[%d]: role %q is not in spec.roles", i, r)
			}
			taken[r] = true
		}
	}
	for _, r := range s.Spec.Roles {
		if roles[r.Name] && !taken[r.Name] {
			add("spec.roles: no member takes role %s, so its tasks would never be claimed", r.Name)
		}
	}
	if !collectionID.MatchString(s.Spec.Board.Collection) {
		add("spec.board.collection %q must be one collection id", s.Spec.Board.Collection)
	}
	if w := s.Spec.Budget.Window; w != "" {
		if d, err := time.ParseDuration(w); err != nil || d < time.Minute {
			add("spec.budget.window %q must be a duration of at least 1m, such as 24h", w)
		}
	}
	if s.Spec.Budget.Tokens < 0 {
		add("spec.budget.tokens must not be negative")
	}
	if s.Spec.MaxHops < 0 || s.Spec.MaxHops > 64 {
		add("spec.maxHops must be between 0 and 64")
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: swarm %s: %s", ErrInvalid, s.Metadata.Name, strings.Join(errs, "; "))
	}
	return nil
}

// Member returns the member entry for an agent.
func (s *Swarm) Member(agent string) (SwarmMember, bool) {
	for _, m := range s.Spec.Members {
		if m.Agent == agent {
			return m, true
		}
	}
	return SwarmMember{}, false
}

// Lease is how long a claim on a role's task holds.
func (s *Swarm) Lease(role string) time.Duration {
	for _, r := range s.Spec.Roles {
		if r.Name == role && r.Lease != "" {
			if d, err := time.ParseDuration(r.Lease); err == nil {
				return d
			}
		}
	}
	return DefaultLease
}
