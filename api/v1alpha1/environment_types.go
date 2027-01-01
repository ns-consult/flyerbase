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
	// SleepAfter stops the environment's services when nobody has used them
	// for that long. The next request starts them again. 0s never does.
	// +optional
	SleepAfter *metav1.Duration `json:"sleepAfter,omitempty"`
	// AwakeHours is how many hours the services may run in a calendar month,
	// in UTC. After that the environment sleeps until the next month.
	// +optional
	AwakeHours *resource.Quantity `json:"awakeHours,omitempty"`
}

// LastActiveAnnotation says when an Environment was last used, as an RFC 3339
// time. Whatever forwards requests to the environment sets it.
const LastActiveAnnotation = "flyerbase.dev/last-active"

// ConditionAwake says whether an Environment's services should run, and if
// not, why.
const ConditionAwake = "Awake"

// ConditionInstalled says whether spec.app runs as it says, and if not, why.
const ConditionInstalled = "Installed"

// The reasons of ConditionAwake. Only an idle environment wakes up when it is
// used again.
const (
	ReasonInUse          = "InUse"
	ReasonIdle           = "Idle"
	ReasonPaused         = "Paused"
	ReasonAwakeHoursUsed = "AwakeHoursUsed"
	ReasonClusterBusy    = "ClusterBusy"
)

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
// +kubebuilder:printcolumn:name="Awake",type=string,JSONPath=`.status.conditions[?(@.type=="Awake")].status`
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

	// Paused stops the environment's services until it is unset. Its data
	// stays.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// App has the controller run Flyerbase in the environment, with the
	// values that the cluster's operator set for all of them. Without it,
	// somebody installs the chart: flyerbase projects create, or Argo CD.
	// +optional
	App *EnvironmentApp `json:"app,omitempty"`
}

// EnvironmentApp is what an app says about itself.
type EnvironmentApp struct {
	// Rules are its Cedar files by name: policies in *.cedar, and one
	// *.cedarschema. A ruleset that doesn't load is refused, and the one
	// before stays.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=20
	// +kubebuilder:validation:XValidation:rule="self.all(k, k.matches('^[a-zA-Z0-9][a-zA-Z0-9_-]*[.](cedar|cedarschema)$') && size(k) <= 100 && size(self[k]) <= 100000)",message="rules are .cedar and .cedarschema files of at most 100,000 characters"
	Rules map[string]string `json:"rules"`

	// Types say which entity type the documents of a collection have, such as
	// items: Item.
	// +kubebuilder:validation:MaxProperties=100
	// +optional
	Types map[string]string `json:"types,omitempty"`

	// Indexes is a firestore.indexes.json document: the composite indexes that
	// its queries need (docs/data-api.md#indexes).
	// +kubebuilder:validation:MaxLength=100000
	// +optional
	Indexes string `json:"indexes,omitempty"`

	// Functions are its onCall and onRequest functions. They run in a sandbox of
	// their own and are served at /functions/{name} of the app's address.
	// +optional
	Functions *EnvironmentFunctions `json:"functions,omitempty"`

	// Console lets the workload with the role admin read and change every document, for
	// the Data page of a console that the app's owner opens. It is a rule beside the app's own
	// (flyerbase-console.cedar in the ConfigMap with the rules), and a forbid of the app's
	// counts for it too. Rules whose schema has no Workload with roles do without.
	// +optional
	Console bool `json:"console,omitempty"`
}

// EnvironmentFunctions is the code of an app's functions.
type EnvironmentFunctions struct {
	// Files are the files of its folder, as Firebase's functions have one: a JSON
	// object of their texts by name, packed with gzip. index.js, or what
	// package.json names, exports the functions. They find firebase-functions and
	// firebase-admin without having them, and get the variables in .env and
	// .env.{environment}, and every secret of the app.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=700000
	Files []byte `json:"files"`
}

// EnvironmentUsage is what an environment used in a calendar month.
type EnvironmentUsage struct {
	// Month is the month, such as 2027-01, in UTC.
	// +optional
	Month string `json:"month,omitempty"`
	// AwakeSeconds is how long the services were awake in it, before
	// AwakeSince.
	// +optional
	AwakeSeconds int64 `json:"awakeSeconds,omitempty"`
	// AwakeSince is set while they are.
	// +optional
	AwakeSince *metav1.Time `json:"awakeSince,omitempty"`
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
	// App says which app runs, for spec.app.
	// +optional
	App string `json:"app,omitempty"`
	// +optional
	Usage EnvironmentUsage `json:"usage,omitempty"`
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
