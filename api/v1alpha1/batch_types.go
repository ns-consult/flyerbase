package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BatchJob declares work that runs to its end instead of answering a request:
// an export, an import, an hour with a model. Nothing runs until somebody
// starts a run with the Data API's POST /v1/jobs/{job}/runs. See docs/jobs.md.
//
// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.image`
// +kubebuilder:printcolumn:name="Timeout",type=string,JSONPath=`.spec.timeout`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 50",message="a job's name has at most 50 characters"
type BatchJob struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec BatchJobSpec `json:"spec"`
}

// BatchJobSpec is the container that each run starts. A change counts for runs
// that start after it.
type BatchJobSpec struct {
	// Image is the container to run. It ends with status 0 if all went well.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// Args replace the image's own arguments.
	// +optional
	Args []string `json:"args,omitempty"`

	// Env is passed to the container. FLYERBASE_PROJECT, FLYERBASE_ENV,
	// FLYERBASE_JOB, FLYERBASE_RUN, FLYERBASE_RUN_DATA and
	// FLYERBASE_SA_TOKEN_FILE are always set and can't be overridden.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// ServiceAccountName is the identity that a run has, as for a Function.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// Resources is the memory and CPU of a run. What it doesn't set comes from
	// the namespace's defaults, if it has any.
	// +optional
	Resources *FunctionResources `json:"resources,omitempty"`

	// Timeout is how long a run may take, such as 6h, with all its tries and
	// the wait for a place in the cluster. It is stopped then.
	// +kubebuilder:default="1h"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s') && duration(self) <= duration('24h')",message="timeout is between 1s and 24h"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// Retries is how often a container that failed is started again.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10
	// +kubebuilder:default=0
	// +optional
	Retries int32 `json:"retries,omitempty"`
}

// BatchJobList is a list of BatchJobs.
//
// +kubebuilder:object:root=true
type BatchJobList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BatchJob `json:"items"`
}

// BatchRun is one run of a BatchJob. The dispatcher makes it for a run that
// was started with the Data API; the Function controller runs it.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Job",type=string,JSONPath=`.spec.job`
// +kubebuilder:printcolumn:name="Run",type=string,JSONPath=`.spec.run`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type BatchRun struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BatchRunSpec   `json:"spec"`
	Status BatchRunStatus `json:"status,omitempty"`
}

// BatchRunSpec says which job to run and with what.
//
// +kubebuilder:validation:XValidation:rule="self.job == oldSelf.job && self.run == oldSelf.run && self.data == oldSelf.data",message="only cancel can change once a run exists"
type BatchRunSpec struct {
	// Job names a BatchJob in the namespace.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=50
	Job string `json:"job"`
	// Run is the run's id.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_-]+$`
	// +kubebuilder:validation:MaxLength=128
	Run string `json:"run"`
	// Data is what the run was started with, as JSON.
	// +kubebuilder:validation:MaxLength=32768
	// +kubebuilder:default=""
	// +optional
	Data string `json:"data"`
	// Cancel stops the run.
	// +optional
	Cancel bool `json:"cancel,omitempty"`
}

// Phases of a BatchRun. All but the first two are final.
const (
	BatchPending   = "Pending"
	BatchRunning   = "Running"
	BatchSucceeded = "Succeeded"
	BatchFailed    = "Failed"
	BatchTimedOut  = "TimedOut"
	BatchCanceled  = "Canceled"
)

// BatchFinal reports whether a phase is final.
func BatchFinal(phase string) bool {
	switch phase {
	case BatchSucceeded, BatchFailed, BatchTimedOut, BatchCanceled:
		return true
	}
	return false
}

// BatchRunStatus is where the run is.
type BatchRunStatus struct {
	// +optional
	Phase string `json:"phase,omitempty"`
	// Reason says why the phase is what it is, for people.
	// +optional
	Reason string `json:"reason,omitempty"`
	// JobName is the Kubernetes Job of the run, once there was one.
	// +optional
	JobName string `json:"jobName,omitempty"`
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +optional
	EndedAt *metav1.Time `json:"endedAt,omitempty"`
}

// BatchRunList is a list of BatchRuns.
//
// +kubebuilder:object:root=true
type BatchRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BatchRun `json:"items"`
}
