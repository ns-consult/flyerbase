package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Function is code that runs on events. The controller runs it as a Knative
// Service and gives the dispatcher a trigger that delivers matching events to
// it as CloudEvents. See docs/functions.md.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=fn
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Trigger",type=string,JSONPath=`.status.trigger.filter`
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.status.url`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Function struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FunctionSpec   `json:"spec"`
	Status FunctionStatus `json:"status,omitempty"`
}

// FunctionSpec declares the code, how it scales and what triggers it.
//
// +kubebuilder:validation:XValidation:rule="has(self.image) != has(self.source)",message="set exactly one of image or source"
// +kubebuilder:validation:XValidation:rule="!(has(self.trigger) && has(self.http) && self.http.public)",message="a function with a trigger can't be public: anyone could send it made-up events"
type FunctionSpec struct {
	// Runtime runs the function. Only knative for now; wasm runtimes can be
	// added without changing triggers.
	// +kubebuilder:validation:Enum=knative
	// +kubebuilder:default=knative
	// +optional
	Runtime string `json:"runtime,omitempty"`

	// Image is a built image, ideally pinned by digest.
	// +optional
	Image string `json:"image,omitempty"`

	// Source is code to build with Cloud Native Buildpacks (issue #56).
	// +optional
	Source *FunctionSource `json:"source,omitempty"`

	// Env is passed to the container. FLYERBASE_PROJECT, FLYERBASE_ENV,
	// FLYERBASE_FUNCTION and FLYERBASE_SA_TOKEN_FILE are always set by the
	// controller and can't be overridden.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// Command runs in place of the image's entrypoint. In an image built from
	// source, /cnb/lifecycle/launcher as the command runs the program in args
	// with the environment that the buildpacks set up.
	// +kubebuilder:validation:MaxItems=100
	// +optional
	Command []string `json:"command,omitempty"`

	// Args are passed to the image's entrypoint, or to command, such as an
	// agent program's flags.
	// +optional
	Args []string `json:"args,omitempty"`

	// ServiceAccountName is the identity the function runs as.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// CloudIdentity lets the function reach the cloud's metadata server, which
	// gives it credentials of the cloud identity that its service account has
	// there (on GKE, Workload Identity). An operator allows it for the cluster.
	// +optional
	CloudIdentity bool `json:"cloudIdentity,omitempty"`

	// Resources is the memory and CPU of each instance. What it doesn't set
	// comes from the namespace's defaults, if it has any.
	// +optional
	Resources *FunctionResources `json:"resources,omitempty"`

	// Timeout is how long the function may take for a request or an event,
	// such as 9m, for all that is between it and its caller. Without one it is
	// 30 s for an event and what Knative gives a revision (5 minutes) for a
	// request. The cluster has a maximum, 10 minutes unless its operator
	// raises it.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// HTTP says who may call the function over HTTP. Without it only what runs
	// in the cluster may.
	// +optional
	HTTP *FunctionHTTP `json:"http,omitempty"`

	// +optional
	Scaling Scaling `json:"scaling,omitempty"`

	// Trigger selects the events delivered to the function. Without one the
	// function is only reachable over HTTP inside the cluster.
	// +optional
	Trigger *FunctionTrigger `json:"trigger,omitempty"`

	// +optional
	Delivery Delivery `json:"delivery,omitempty"`

	// Reads declares the events the function reads and the data fields it
	// relies on, checked against the event schemas (docs/events.md#consumers).
	// +optional
	Reads []EventRead `json:"reads,omitempty"`
}

// FunctionSource is code to build with Cloud Native Buildpacks: a Git
// repository or a .tar.gz archive. A build is keyed by this whole struct, so
// pin Revision to a commit, or change it, to get a new build.
//
// +kubebuilder:validation:XValidation:rule="has(self.git) != has(self.archive)",message="set exactly one of git or archive"
type FunctionSource struct {
	// Git is an https URL of a repository.
	// +optional
	Git string `json:"git,omitempty"`
	// Revision is a branch, tag or commit. Empty means the default branch.
	// +optional
	Revision string `json:"revision,omitempty"`
	// GitSecretName names a Secret with keys username and password (a
	// token) for a private repository.
	// +optional
	GitSecretName string `json:"gitSecretName,omitempty"`
	// Archive is an http(s) URL of a .tar.gz of the source.
	// +optional
	Archive string `json:"archive,omitempty"`
	// Path is the function's directory in the repository or archive.
	// +optional
	Path string `json:"path,omitempty"`
	// Codebase makes one build serve every Function of the namespace with this
	// name here and the rest of the source the same: the functions of one
	// repository, each with its own args. Without it each Function has a build
	// of its own.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Codebase string `json:"codebase,omitempty"`
	// Env is build-time configuration for the buildpacks, such as
	// BP_NODE_RUN_SCRIPTS=build. It is not set at run time.
	// +optional
	Env []BuildEnv `json:"env,omitempty"`
}

// BuildEnv is one buildpack setting.
type BuildEnv struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	Name  string `json:"name"`
	Value string `json:"value"`
}

// FunctionResources is what each instance of a function may use and what is
// kept free for it, as in a pod.
type FunctionResources struct {
	// Requests is kept free for each instance.
	// +optional
	Requests *ResourceAmounts `json:"requests,omitempty"`
	// Limits is the most that an instance gets. One that uses more memory is
	// killed; one that wants more CPU is slowed down. Without a memory limit,
	// a memory request is the limit too.
	// +optional
	Limits *ResourceAmounts `json:"limits,omitempty"`
}

// FunctionHTTP is how a function is reached over HTTP.
//
// +kubebuilder:validation:XValidation:rule="!has(self.limits) || self.public",message="limits are those of the public route: set public too"
// +kubebuilder:validation:XValidation:rule="!has(self.name) || self.public",message="name is that of the public route: set public too"
type FunctionHTTP struct {
	// Public gives the function a route at the environment's edge,
	// {host}/functions/{name}, that anyone on the internet can call
	// (docs/functions.md#public-functions).
	// +kubebuilder:default=false
	// +optional
	Public bool `json:"public"`
	// Name is what callers know the function by, when that isn't a name that
	// a resource can have, such as placeOrder: it is then served at
	// {host}/functions/placeOrder too. When two functions of an environment
	// want the same, the older one has it.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*$`
	// +optional
	Name string `json:"name,omitempty"`
	// Limits are the route's own requests per second. What isn't set comes
	// from the environment.
	// +optional
	Limits *RequestLimits `json:"limits,omitempty"`
}

// RequestLimits are requests per second for each replica of the gateway
// (docs/edge.md#requests-per-client).
type RequestLimits struct {
	// Caller is for each caller with a token.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Caller *int32 `json:"caller,omitempty"`
	// Address is for each address without a token.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Address *int32 `json:"address,omitempty"`
	// Callers is for all callers with a token together.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Callers *int32 `json:"callers,omitempty"`
	// Guests is for everyone without a token together.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Guests *int32 `json:"guests,omitempty"`
}

// ResourceAmounts is an amount of memory and of CPU.
type ResourceAmounts struct {
	// Memory is in bytes, such as 1Gi.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
	// CPU is in cores, such as 2 or 500m.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
}

// Scaling maps to Knative autoscaling.
type Scaling struct {
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinScale *int32 `json:"minScale,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxScale *int32 `json:"maxScale,omitempty"`
	// Concurrency is requests in flight per instance (Knative's
	// containerConcurrency). 0 means unlimited.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Concurrency *int64 `json:"concurrency,omitempty"`
}

// EventRead is a consumer's declaration of one event type it reads.
type EventRead struct {
	// Type is the event type, with or without the dev.flyerbase. prefix,
	// such as document.v1.updated.
	// +kubebuilder:validation:MinLength=1
	Type string `json:"type"`
	// Fields are dotted paths into the event's data that the consumer
	// relies on, such as new.status.
	// +optional
	Fields []string `json:"fields,omitempty"`
}

// FunctionTrigger is one kind of event source. Set exactly one member.
//
// +kubebuilder:validation:XValidation:rule="[has(self.document), has(self.storage), has(self.schedule), has(self.task), has(self.config), has(self.topic), has(self.job), has(self.user)].exists_one(x, x)",message="set exactly one of document, storage, schedule, task, config, topic, job or user"
type FunctionTrigger struct {
	// +optional
	Document *DocumentTrigger `json:"document,omitempty"`
	// +optional
	Storage *StorageTrigger `json:"storage,omitempty"`
	// +optional
	Schedule *ScheduleTrigger `json:"schedule,omitempty"`
	// +optional
	Task *TaskTrigger `json:"task,omitempty"`
	// +optional
	Config *ConfigTrigger `json:"config,omitempty"`
	// +optional
	Topic *TopicTrigger `json:"topic,omitempty"`
	// +optional
	Job *JobTrigger `json:"job,omitempty"`
	// +optional
	User *UserTrigger `json:"user,omitempty"`
}

// UserTrigger fires when somebody signs up or is deleted, like Firebase's
// auth.user().onCreate and onDelete. The events are auth.v1.userCreated, whose
// data is the user's record, and auth.v1.userDeleted, whose data has only the
// uid and the time. Users who had their account elsewhere before, and came in
// by an import or under the uid they had, aren't new: they start no function.
type UserTrigger struct {
	// On lists what to deliver; empty means both. The field is "events" in
	// YAML, where a bare on: would parse as true.
	// +optional
	On []UserOp `json:"events,omitempty"`
}

// UserOp is what happens to a user.
// +kubebuilder:validation:Enum=created;deleted
type UserOp string

// JobTrigger fires when a run of a BatchJob has ended, however it did. The
// event is job.v1.finished, whose data has the run's id and state.
type JobTrigger struct {
	// Name is the BatchJob's name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=50
	Name string `json:"name"`
}

// TopicTrigger delivers the messages of a topic (issue #1231), like
// Firebase's onMessagePublished. Any number of Functions can have the same
// topic, and each gets every message. Messages are published with the Data
// API's POST /v1/topics/{topic}/messages.
type TopicTrigger struct {
	// Name is the topic's name.
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9._~+%-]*$`
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=255
	Name string `json:"name"`
}

// ConfigTrigger fires on each new revision of a flag set (issue #143), like
// Firebase's onConfigUpdated. The event is config.v1.updated, whose data
// lists the changed flag keys and carries the whole set.
type ConfigTrigger struct {
	// Set is the flag set's name; empty means every set.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=100
	// +optional
	Set string `json:"set,omitempty"`
}

// TaskTrigger delivers the tasks of a task queue (issue #140), like
// Firebase's onTaskDispatched. Tasks are enqueued with the Data API's
// POST /v1/queues/{queue}/tasks.
type TaskTrigger struct {
	// Queue is the queue's name. Default: the Function's name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=100
	// +optional
	Queue string `json:"queue,omitempty"`
}

// ScheduleTrigger fires on a timetable (JetStream message schedules, issue
// #137). Set exactly one of Cron and Every.
//
// +kubebuilder:validation:XValidation:rule="has(self.cron) != has(self.every)",message="set exactly one of cron or every"
type ScheduleTrigger struct {
	// Cron has six fields, seconds first, such as "0 0 9 * * MON-FRI", or
	// is a shorthand: @yearly, @monthly, @weekly, @daily or @hourly.
	// +optional
	Cron string `json:"cron,omitempty"`
	// Every is an interval of at least a second, such as 15m.
	// +optional
	Every string `json:"every,omitempty"`
	// TimeZone is an IANA time zone for Cron, such as America/New_York.
	// Default UTC.
	// +optional
	TimeZone string `json:"timeZone,omitempty"`
}

// DocumentTrigger fires on document writes matching a path pattern such as
// posts/{id}, users/{uid}/{rest=**}, users/{uid=a*} or {path=**}/comments/{id}.
type DocumentTrigger struct {
	// +kubebuilder:default=default
	// +optional
	Database string `json:"database,omitempty"`
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`
	// On lists the writes to deliver; empty means all. The field is
	// "events" in YAML, where a bare on: would parse as true.
	// +optional
	On []DocumentOp `json:"events,omitempty"`
	// Fields delivers a write only if one of these fields is different after
	// it, by their paths, such as status or address.city. A document that is
	// created or deleted has to have one of them. Empty means every write.
	// +optional
	Fields []string `json:"fields,omitempty"`
}

// DocumentOp is a kind of document write.
// +kubebuilder:validation:Enum=created;updated;deleted;erased
type DocumentOp string

// StorageTrigger fires when an object under Prefix is uploaded, or on what
// events names.
type StorageTrigger struct {
	// +kubebuilder:validation:MinLength=1
	Bucket string `json:"bucket"`
	// Prefix is a folder, such as users or users/alice/flyers; empty means
	// the whole bucket.
	// +optional
	Prefix string `json:"prefix,omitempty"`
	// On lists what to deliver; empty means finalized, an upload that is
	// complete. A rename is a deleted of the old name and a finalized of the
	// new one. The field is "events" in YAML, as for documents.
	// +optional
	On []ObjectOp `json:"events,omitempty"`
}

// ObjectOp is what happens to an object.
// +kubebuilder:validation:Enum=finalized;deleted
type ObjectOp string

// Delivery tunes the dispatcher for this function.
type Delivery struct {
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxDeliver int `json:"maxDeliver,omitempty"`
	// +optional
	Backoff []metav1.Duration `json:"backoff,omitempty"`
	// Timeout is how long the dispatcher waits for an answer, where the
	// function has no timeout of its own (spec.timeout).
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
	// Concurrency is in-flight deliveries per dispatcher replica.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Concurrency int `json:"concurrency,omitempty"`
	// MaxInFlight caps in-flight deliveries across all replicas.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxInFlight int `json:"maxInFlight,omitempty"`
	// Ordered delivers one event at a time, in log order.
	// +optional
	Ordered bool `json:"ordered,omitempty"`
	// RateLimit caps deliveries per dispatcher replica, as a count per
	// second, minute or hour: 5/s, 30/m, 100/h.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?/(s|m|h)$`
	// +optional
	RateLimit string `json:"rateLimit,omitempty"`
}

// FunctionStatus reports what the controller made.
type FunctionStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// URL is the function's in-cluster address.
	// +optional
	URL string `json:"url,omitempty"`
	// PublicURL is the address of a public function's route at the edge.
	// +optional
	PublicURL string `json:"publicURL,omitempty"`
	// LatestReadyRevision is the Knative revision serving traffic.
	// +optional
	LatestReadyRevision string `json:"latestReadyRevision,omitempty"`
	// Trigger is the compiled trigger the dispatcher runs.
	// +optional
	Trigger *CompiledTrigger `json:"trigger,omitempty"`
	// Image is the image the function runs: spec.image, or for source the
	// last successful build, pinned by digest.
	// +optional
	Image string `json:"image,omitempty"`
	// Build is the latest source build.
	// +optional
	Build *BuildStatus `json:"build,omitempty"`
}

// BuildStatus is one source build.
type BuildStatus struct {
	// Job is the build Job's name.
	Job string `json:"job"`
	// Source identifies the source spec that was built.
	Source string `json:"source"`
	// Image is the built image, pinned by digest, once the build succeeded.
	// +optional
	Image string `json:"image,omitempty"`
}

// CompiledTrigger is a trigger as a stream, subject filter and event types.
type CompiledTrigger struct {
	Stream string `json:"stream"`
	Filter string `json:"filter"`
	// +optional
	Types []string `json:"types,omitempty"`
	// Fields are the document's fields that have to be different after an
	// event for the function to get it.
	// +optional
	Fields []string `json:"fields,omitempty"`
	// Path is what the document's path has to fit as well, for a pattern that
	// Filter can't say, such as users/a* or **/comments/*.
	// +optional
	Path string `json:"path,omitempty"`
	// Schedule is set for a scheduled trigger; the dispatcher keeps the
	// schedule that fires it.
	// +optional
	Schedule *ScheduleTrigger `json:"schedule,omitempty"`
	// Queue is set for a task trigger: the queue it delivers.
	// +optional
	Queue string `json:"queue,omitempty"`
	// Since is when this trigger was first compiled. The dispatcher
	// delivers events from then on, so writes made while the Function's
	// service was starting are not missed.
	// +optional
	Since *metav1.Time `json:"since,omitempty"`
}

// FunctionList is a list of Functions.
//
// +kubebuilder:object:root=true
type FunctionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Function `json:"items"`
}
