package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Project is one team's app. It groups its environments, which hold
// everything that runs, and sets their default limits. Deleting a project
// deletes its environments. See docs/projects.md.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=fbproj
// +kubebuilder:printcolumn:name="Display name",type=string,JSONPath=`.spec.displayName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([a-z0-9-]*[a-z0-9])?$') && size(self.metadata.name) <= 30",message="a project name is at most 30 lower case letters, digits and dashes, starting with a letter"
type Project struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Spec ProjectSpec `json:"spec,omitempty"`
}

// ProjectSpec describes a project.
type ProjectSpec struct {
	// +kubebuilder:validation:MaxLength=100
	// +optional
	DisplayName string `json:"displayName,omitempty"`

	// Limits apply to each environment that doesn't set its own.
	// +optional
	Limits EnvironmentLimits `json:"limits,omitempty"`
}

// EnvironmentLimits caps what one environment can take from the cluster. An
// unset limit takes the project's, then the controller's default.
type EnvironmentLimits struct {
	// CPU is the sum of the pods' CPU requests.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// Memory is the sum of the pods' memory limits.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
	// Storage is the sum of the volumes, Postgres's included.
	// +optional
	Storage *resource.Quantity `json:"storage,omitempty"`
	// Pods is how many pods may exist at once.
	// +optional
	Pods *resource.Quantity `json:"pods,omitempty"`
	// EventLog is the size of the environment's streams in NATS, before
	// replication.
	// +optional
	EventLog *resource.Quantity `json:"eventLog,omitempty"`
}

// Environment is one isolated copy of a project, such as dev or prod. The
// controller makes its boundary: the namespace fb-{project}-{environment}, a
// NATS account, network policies and a quota (ADR-0022). The flyerbase-env
// chart is then installed into the namespace. Deleting an environment deletes
// its namespace and its event log.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=fbenv
// +kubebuilder:printcolumn:name="Project",type=string,JSONPath=`.spec.project`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.status.namespace`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.project + '-' + self.spec.environment",message="metadata.name must be {project}-{environment}"
type Environment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   EnvironmentSpec   `json:"spec"`
	Status EnvironmentStatus `json:"status,omitempty"`
}

// EnvironmentSpec names the environment and its limits.
type EnvironmentSpec struct {
	// Project is the name of a Project.
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="project can't change"
	Project string `json:"project"`

	// Environment is the name inside the project, such as dev.
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=20
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="environment can't change"
	Environment string `json:"environment"`

	// +optional
	Limits EnvironmentLimits `json:"limits,omitempty"`
}

// EnvironmentStatus is what the controller made.
type EnvironmentStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// NATSAccount is the account of the environment's event log.
	// +optional
	NATSAccount string `json:"natsAccount,omitempty"`
	// NATSReplicas is how many replicas the environment's streams get: the
	// chart's nats.replicas.
	// +optional
	NATSReplicas int64 `json:"natsReplicas,omitempty"`
	// PostgresSecret holds the connection to the environment's database on the
	// cluster's shared Postgres server: the chart's postgres.existingSecret,
	// with postgres.create off. Empty means that the chart runs its own.
	// +optional
	PostgresSecret string `json:"postgresSecret,omitempty"`
	// PostgresCASecret is the chart's postgres.tls.caSecret for that server.
	// +optional
	PostgresCASecret string `json:"postgresCASecret,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ProjectList is a list of Projects.
//
// +kubebuilder:object:root=true
type ProjectList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Project `json:"items"`
}

// EnvironmentList is a list of Environments.
//
// +kubebuilder:object:root=true
type EnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Environment `json:"items"`
}
