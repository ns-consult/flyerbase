package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// SwarmRun gives one goal to one Swarm: launching a swarm is creating a
// SwarmRun, stopping it is setting spec.stop or deleting it. The console's
// controller posts the goal on the swarm's board and follows the run by the
// goal event's correlation id. See docs/adr/0015-swarm-runs.md and
// docs/console.md#runs.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=sr
// +kubebuilder:printcolumn:name="Swarm",type=string,JSONPath=`.spec.swarm`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Tokens",type=integer,JSONPath=`.status.tokens`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type SwarmRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SwarmRunSpec   `json:"spec"`
	Status SwarmRunStatus `json:"status,omitempty"`
}

// SwarmRunSpec is the goal and its limits.
//
// +kubebuilder:validation:XValidation:rule="self.swarm == oldSelf.swarm && self.goal == oldSelf.goal",message="swarm and goal can't change once a run exists; start another run"
type SwarmRunSpec struct {
	// Swarm names a Swarm the env's model gateway loads (modelgw.swarms).
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	Swarm string `json:"swarm"`
	Goal  Goal   `json:"goal"`
	// Role is the swarm role whose member takes the goal. Empty means the
	// swarm's first role. Ignored when the swarm has a lead: the lead
	// always takes the goal.
	// +optional
	Role string `json:"role,omitempty"`
	// Data is handed to the goal task as-is.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	// +optional
	Data *runtime.RawExtension `json:"data,omitempty"`
	// +optional
	Budget RunBudget `json:"budget,omitempty"`
	// Stop ends the run: its agents' model calls are refused from then on.
	// +optional
	Stop bool `json:"stop,omitempty"`
}

// Goal is what the run is for and how to tell it is done.
type Goal struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4000
	Text string `json:"text"`
	// DoneWhen says how to tell the goal is met, for the member that takes
	// it and for a verifier.
	// +kubebuilder:validation:MaxLength=2000
	// +optional
	DoneWhen string `json:"doneWhen,omitempty"`
}

// RunBudget caps the model tokens of one run, inside the swarm's own budget.
type RunBudget struct {
	// Tokens is the cap; zero means only the swarm's budget applies.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Tokens int `json:"tokens,omitempty"`
}

// Run phases. The last four are final.
const (
	RunPending         = "Pending"
	RunRunning         = "Running"
	RunSucceeded       = "Succeeded"
	RunFailed          = "Failed"
	RunBudgetExhausted = "BudgetExhausted"
	RunStopped         = "Stopped"
)

// RunFinal reports whether a phase is final.
func RunFinal(phase string) bool {
	switch phase {
	case RunSucceeded, RunFailed, RunBudgetExhausted, RunStopped:
		return true
	}
	return false
}

// SwarmRunStatus is where the run is.
type SwarmRunStatus struct {
	// +optional
	Phase string `json:"phase,omitempty"`
	// Reason says why the phase is what it is, for people.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Correlation is the goal event's id. Every event the run causes,
	// member sessions and board posts, carries it as correlationid.
	// +optional
	Correlation string `json:"correlation,omitempty"`
	// Goal is the board document of the goal task.
	// +optional
	Goal string `json:"goal,omitempty"`
	// Tasks counts the run's board documents by status.
	// +optional
	Tasks map[string]int `json:"tasks,omitempty"`
	// Tokens the run's agents spent.
	// +optional
	Tokens int `json:"tokens,omitempty"`
	// Sessions is how many agent sessions the run started.
	// +optional
	Sessions int `json:"sessions,omitempty"`
	// Rounds is how many times the swarm's lead planned the goal.
	// +optional
	Rounds int `json:"rounds,omitempty"`
	// Stalls is the lead's current run of setbacks; at spec.lead.maxStalls
	// the goal's open tasks pause until the lead replans.
	// +optional
	Stalls int `json:"stalls,omitempty"`
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// SwarmRunList is a list of SwarmRuns.
//
// +kubebuilder:object:root=true
type SwarmRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SwarmRun `json:"items"`
}
