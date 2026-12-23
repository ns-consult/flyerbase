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
	// Lead, when set, is the member that takes each run's goal, splits it
	// into tasks for the roles with swarm.plan and completes the goal once
	// the tasks are in. Without a lead the goal goes straight to a role.
	Lead *SwarmLead `json:"lead,omitempty"`
	// Verify, when set, is an independent member that checks finished work
	// with swarm.verify, marking it verified or rejected.
	Verify *SwarmVerify `json:"verify,omitempty"`
}

// SwarmLead is the member that plans a run's goal into tasks.
type SwarmLead struct {
	Agent string `json:"agent"`
	// MaxTasks caps how many tasks the lead may post for one goal. Zero
	// means DefaultMaxTasks.
	MaxTasks int `json:"maxTasks,omitempty"`
	// MaxRounds caps how many times the lead may plan for one goal: the
	// first plan and each re-plan after a rejection. Zero means
	// DefaultMaxRounds.
	MaxRounds int `json:"maxRounds,omitempty"`
	// MaxStalls is how many setbacks in a row (a planned task rejected or
	// released with nothing verified since) pause the goal's open tasks
	// and wake the lead to replan. Zero means DefaultMaxStalls.
	MaxStalls int `json:"maxStalls,omitempty"`
}

// Stalls is how many setbacks in a row make the lead replan.
func (l *SwarmLead) Stalls() int {
	if l.MaxStalls > 0 {
		return l.MaxStalls
	}
	return DefaultMaxStalls
}

// SwarmVerify is the member that checks finished work.
type SwarmVerify struct {
	// Agent is the verifier. It must not be the lead or take any role, so
	// that no member checks its own work.
	Agent string `json:"agent"`
	// Per is what the verifier checks: VerifyGoal (default), the goal's
	// result once the lead or the role completes it, or VerifyTask, each
	// task the lead planned.
	Per string `json:"per,omitempty"`
	// Required means unverified work does not count: a run succeeds only
	// on a verified goal (per goal), and the lead can complete the goal
	// only once every task is verified (per task).
	Required bool `json:"required,omitempty"`
	// MaxAttempts is how many times a planned task may be tried: a
	// rejection before the last attempt puts the task back to open with
	// the failed attempt kept on it. Zero means DefaultMaxAttempts.
	MaxAttempts int `json:"maxAttempts,omitempty"`
}

// Attempts is how many times a planned task may be tried.
func (v *SwarmVerify) Attempts() int {
	if v.MaxAttempts > 0 {
		return v.MaxAttempts
	}
	return DefaultMaxAttempts
}

// What a verifier checks.
const (
	VerifyGoal = "goal"
	VerifyTask = "task"
)

// RoleLead is the role of a goal when the swarm has a lead. It is
// reserved: spec.roles may not declare it.
const RoleLead = "lead"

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
	// MaxHold is the longest one claim may last, heartbeats or not, such
	// as 6h. Empty means DefaultMaxHold.
	MaxHold string `json:"maxHold,omitempty"`
}

// SwarmBudget bounds the whole swarm: tokens every member session draws
// on together within each window. Zero tokens means no swarm budget.
type SwarmBudget struct {
	Tokens int `json:"tokens,omitempty"`
	// TaskTokens caps the tokens one attempt at one board task may spend
	// (issue #351). The model gateway counts every call a member makes
	// while it holds a task on that task's own line and refuses calls past
	// the cap, so one impossible task cannot drain the swarm or a run. A
	// lead's brief may set a lower cap (maxTokens), never a higher one.
	// Zero: no cap from the swarm; spend is still counted per task.
	TaskTokens int `json:"taskTokens,omitempty"`
	// Window is the period the tokens cover, such as 1h or 24h; the count
	// starts again at each window. Empty means DefaultBudgetWindow.
	Window string `json:"window,omitempty"`
}

// Defaults for empty fields.
const (
	// DefaultLease is a claim's lease when its role names none.
	DefaultLease = 5 * time.Minute
	// DefaultMaxHold is the longest a claim lasts when its role names none.
	DefaultMaxHold = 6 * time.Hour
	// DefaultBudgetWindow is a swarm budget's window when it names none.
	DefaultBudgetWindow = 24 * time.Hour
	// DefaultMaxTasks caps a lead's tasks per goal when it names none.
	DefaultMaxTasks = 20
	// DefaultMaxRounds caps a lead's plans per goal when it names none.
	DefaultMaxRounds = 3
	// DefaultMaxStalls is the setbacks in a row that make a lead replan.
	DefaultMaxStalls = 3
	// DefaultMaxAttempts caps tries of a planned task when verify names none.
	DefaultMaxAttempts = 3
)

// Tasks is how many tasks the lead may post for one goal.
func (l *SwarmLead) Tasks() int {
	if l.MaxTasks > 0 {
		return l.MaxTasks
	}
	return DefaultMaxTasks
}

// Rounds is how many times the lead may plan for one goal.
func (l *SwarmLead) Rounds() int {
	if l.MaxRounds > 0 {
		return l.MaxRounds
	}
	return DefaultMaxRounds
}

// VerifyPer is what the verifier checks, VerifyGoal when unset.
func (v *SwarmVerify) VerifyPer() string {
	if v.Per == "" {
		return VerifyGoal
	}
	return v.Per
}

// GoalRole is the role a run's goal is posted for: the lead's when the
// swarm has one, else the requested role, else the first role.
func (s *Swarm) GoalRole(requested string) string {
	switch {
	case s.Spec.Lead != nil:
		return RoleLead
	case requested != "":
		return requested
	case len(s.Spec.Roles) > 0:
		return s.Spec.Roles[0].Name
	}
	return ""
}

// HasRole reports whether tasks for role can be claimed in the swarm.
func (s *Swarm) HasRole(role string) bool {
	if role == RoleLead {
		return s.Spec.Lead != nil
	}
	for _, r := range s.Spec.Roles {
		if r.Name == role {
			return true
		}
	}
	return false
}

// RolesOf is the roles an agent claims tasks for, the lead role included.
func (s *Swarm) RolesOf(agent string) []string {
	m, _ := s.Member(agent)
	rs := append([]string(nil), m.Roles...)
	if s.Spec.Lead != nil && s.Spec.Lead.Agent == agent {
		rs = append(rs, RoleLead)
	}
	return rs
}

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
		if r.Name == RoleLead {
			add("spec.roles[%d]: role %s is reserved for spec.lead", i, r.Name)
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
		if r.MaxHold != "" {
			if d, err := time.ParseDuration(r.MaxHold); err != nil || d <= 0 {
				add("spec.roles[%d].maxHold %q must be a positive duration, such as 6h", i, r.MaxHold)
			} else if l, err := time.ParseDuration(r.Lease); err == nil && d < l {
				add("spec.roles[%d].maxHold %s is shorter than its lease %s", i, r.MaxHold, r.Lease)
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
	if s.Spec.Budget.TaskTokens < 0 {
		add("spec.budget.taskTokens must not be negative")
	}
	if l := s.Spec.Lead; l != nil {
		if !members[l.Agent] {
			add("spec.lead.agent %q is not in spec.members", l.Agent)
		}
		if l.MaxTasks < 0 || l.MaxTasks > 200 {
			add("spec.lead.maxTasks must be between 0 and 200")
		}
		if l.MaxRounds < 0 || l.MaxRounds > 20 {
			add("spec.lead.maxRounds must be between 0 and 20")
		}
		if l.MaxStalls < 0 || l.MaxStalls > 20 {
			add("spec.lead.maxStalls must be between 0 and 20")
		}
		if len(s.Spec.Roles) == 0 {
			add("spec.lead needs spec.roles to plan tasks for")
		}
	}
	if v := s.Spec.Verify; v != nil {
		m, ok := s.Member(v.Agent)
		switch {
		case !ok:
			add("spec.verify.agent %q is not in spec.members", v.Agent)
		case len(m.Roles) > 0:
			add("spec.verify.agent %s takes roles %v: a verifier must not check its own work", v.Agent, m.Roles)
		case s.Spec.Lead != nil && s.Spec.Lead.Agent == v.Agent:
			add("spec.verify.agent %s is the lead: a verifier must not check its own plan", v.Agent)
		}
		if p := v.Per; p != "" && p != VerifyGoal && p != VerifyTask {
			add("spec.verify.per %q must be goal or task", p)
		}
		if v.MaxAttempts < 0 || v.MaxAttempts > 10 {
			add("spec.verify.maxAttempts must be between 0 and 10")
		}
		if v.Per == VerifyTask && s.Spec.Lead == nil {
			add("spec.verify.per task needs spec.lead: only planned tasks are checked one by one")
		}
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

// MaxHold is the longest one claim on a role's task may last.
func (s *Swarm) MaxHold(role string) time.Duration {
	for _, r := range s.Spec.Roles {
		if r.Name == role && r.MaxHold != "" {
			if d, err := time.ParseDuration(r.MaxHold); err == nil {
				return d
			}
		}
	}
	return DefaultMaxHold
}
