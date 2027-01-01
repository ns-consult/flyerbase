package functions

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/remount"
	"github.com/ns-consult/flyerbase/internal/schedule"
)

// Labels on a project env's namespace that name the project and env.
const (
	ProjectLabel  = "flyerbase.dev/project"
	EnvLabel      = "flyerbase.dev/env"
	FunctionLabel = "flyerbase.dev/function"
	// CloudIdentityLabel is on the pods of functions with spec.cloudIdentity.
	// The Environment controller's network policy goes by it.
	CloudIdentityLabel = "flyerbase.dev/cloud-identity"
	// RuntimeLabel names the RuntimeClass that the namespace's functions
	// and builds run in, such as gvisor. The Environment controller sets it
	// on clusters that several teams share.
	RuntimeLabel = "flyerbase.dev/function-runtime"
	// TriggersConfigMap holds the namespace's triggers for the dispatcher,
	// under TriggersKey.
	TriggersConfigMap = "flyerbase-triggers"
	TriggersKey       = "triggers.json"
	fieldOwner        = "flyerbase-functions"
	dispatcherApp     = "flyerbase-dispatcher"
	// SecretsAnnotation on a Function is when a secret that it reads last got a
	// new value. Each new time starts the function again, since a running one
	// keeps the values that it began with. flyerbase functions secrets set sets it.
	SecretsAnnotation = "flyerbase.dev/secrets-changed-at"
)

// KnativeService is the Knative Serving Service kind.
var KnativeService = schema.GroupVersionKind{Group: "serving.knative.dev", Version: "v1", Kind: "Service"}

// Reconciler runs Functions.
type Reconciler struct {
	client.Client
	// Builder builds Functions from source. Nil refuses source.
	Builder *Builder
	// MaxTimeout is the longest timeout that a Function may ask for: no more
	// than Knative's max-revision-timeout-seconds. 0 means DefaultMaxTimeout.
	MaxTimeout time.Duration
	// edge says that the cluster has what a public Function's route needs.
	edge bool
}

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	ksvc := &unstructured.Unstructured{}
	ksvc.SetGroupVersionKind(KnativeService)
	var err error
	if r.edge, err = hasEdge(mgr.GetRESTMapper()); err != nil {
		return err
	}
	b := ctrl.NewControllerManagedBy(mgr)
	if r.edge {
		for _, kind := range []schema.GroupVersionKind{httpRoute, trafficPolicy, edgeBackend} {
			o := &unstructured.Unstructured{}
			o.SetGroupVersionKind(kind)
			b = b.Owns(o)
		}
	}
	return b.
		For(&v1alpha1.Function{}).
		Owns(ksvc).
		Owns(&batchv1.Job{}).
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(r.ofCodebase)).
		// A name that callers use is free again, or taken.
		Watches(&v1alpha1.Function{}, handler.EnqueueRequestsFromMapFunc(r.ofName)).
		// A namespace's labels name its project and env.
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []ctrl.Request {
			return r.functionsIn(ctx, o.GetName())
		})).
		// A larger quota can make room for a function that asked for too much.
		Watches(&corev1.ResourceQuota{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []ctrl.Request {
			return r.functionsIn(ctx, o.GetNamespace())
		}), ctrlbuilder.WithPredicates(quotaChanged)).
		// The environment's hosts and limits are in its public functions' routes.
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []ctrl.Request {
			return r.functionsIn(ctx, o.GetNamespace())
		}), ctrlbuilder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool { return o.GetName() == EdgeConfigMap }))).
		Complete(r)
}

func (r *Reconciler) functionsIn(ctx context.Context, namespace string) []ctrl.Request {
	var list v1alpha1.FunctionList
	if err := r.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil
	}
	out := make([]ctrl.Request, 0, len(list.Items))
	for _, f := range list.Items {
		out = append(out, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: f.Namespace, Name: f.Name}})
	}
	return out
}

// +kubebuilder:rbac:groups=flyerbase.dev,resources=functions,verbs=get;list;watch
// +kubebuilder:rbac:groups=flyerbase.dev,resources=functions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=serving.knative.dev,resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=resourcequotas,verbs=get;list;watch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.envoyproxy.io,resources=backends;backendtrafficpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;patch

// Reconcile implements reconcile.Reconciler.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	var fn v1alpha1.Function
	if err := r.Get(ctx, req.NamespacedName, &fn); err != nil {
		if apierrors.IsNotFound(err) {
			// Deleted: its Knative Service goes by owner reference; drop its trigger.
			return ctrl.Result{}, r.syncTriggers(ctx, req.Namespace)
		}
		return ctrl.Result{}, err
	}
	if !fn.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	status := fn.Status.DeepCopy()
	status.ObservedGeneration = fn.Generation
	err := r.reconcile(ctx, &fn, status)
	if err != nil {
		logger.Info("function not ready", "reason", err.Error())
	}
	// Whatever keeps it from being ready, one that isn't public any more loses
	// its route.
	perr := r.syncPublic(ctx, &fn, status)
	if !equalStatus(&fn.Status, status) {
		fn.Status = *status
		if uerr := r.Status().Update(ctx, &fn); uerr != nil {
			return ctrl.Result{}, uerr
		}
	}
	if serr := r.syncTriggers(ctx, fn.Namespace); serr != nil {
		return ctrl.Result{}, serr
	}
	if perr != nil {
		return ctrl.Result{}, perr
	}
	var te transientError
	if errors.As(err, &te) {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// transientError is retried; other errors wait for a spec change.
type transientError struct{ error }

func (r *Reconciler) reconcile(ctx context.Context, fn *v1alpha1.Function, st *v1alpha1.FunctionStatus) error {
	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: fn.Namespace}, &ns); err != nil {
		return transientError{err}
	}
	project, env := ns.Labels[ProjectLabel], ns.Labels[EnvLabel]
	if project == "" || env == "" {
		return notReady(st, fn, "NoProject", fmt.Sprintf("namespace %s needs labels %s and %s", fn.Namespace, ProjectLabel, EnvLabel))
	}
	image := fn.Spec.Image
	var buildErr error
	if fn.Spec.Source != nil {
		built, state, msg, err := r.ensureBuild(ctx, fn, st, ns.Labels[RuntimeLabel])
		reason := map[buildState]string{buildDone: "Built", buildRunning: "Building", buildFailed: "BuildFailed"}[state]
		if err != nil {
			msg, buildErr = err.Error(), transientError{err}
		}
		cond := metav1.ConditionFalse
		if state == buildDone {
			cond, msg = metav1.ConditionTrue, "built "+built
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: "Built", Status: cond,
			Reason: reason, Message: msg, ObservedGeneration: fn.Generation})
		switch {
		case state == buildDone:
			image = built
		case st.Image != "":
			// Keep serving the last build while the next one runs or
			// after it fails; Built says what happened.
			image = st.Image
		case err != nil:
			return notReady(st, fn, reason, msg, transient)
		default:
			// The Job's status changes wake this up again.
			return notReady(st, fn, reason, msg)
		}
	} else {
		st.Build = nil
		meta.RemoveStatusCondition(&st.Conditions, "Built")
	}
	st.Image = image

	ct, err := Compile(project, env, fn.Name, fn.Spec.Trigger)
	if err == nil {
		_, err = ParseRate(fn.Spec.Delivery.RateLimit)
	}
	if err != nil {
		st.Trigger = nil
		return notReady(st, fn, "InvalidTrigger", err.Error())
	}
	// Declared reads the schemas don't serve keep the running revision:
	// the Service is not changed until they match.
	if len(fn.Spec.Reads) == 0 {
		meta.RemoveStatusCondition(&st.Conditions, "ReadsValid")
	} else if err := v1alpha1.CheckReads(fn.Spec.Reads); err != nil {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: "ReadsValid", Status: metav1.ConditionFalse,
			Reason: "InvalidReads", Message: err.Error(), ObservedGeneration: fn.Generation})
		return notReady(st, fn, "InvalidReads", err.Error())
	} else {
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: "ReadsValid", Status: metav1.ConditionTrue,
			Reason: "ReadsValid", Message: fmt.Sprintf("%d declared reads match the event schemas", len(fn.Spec.Reads)),
			ObservedGeneration: fn.Generation})
	}
	if ct != nil {
		if prev := st.Trigger; prev != nil && prev.Since != nil && prev.Stream == ct.Stream &&
			prev.Filter == ct.Filter && slices.Equal(prev.Types, ct.Types) {
			ct.Since = prev.Since
		} else {
			now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
			ct.Since = &now
		}
	}
	st.Trigger = ct

	// What the namespace can't hold keeps the running revision, too.
	res, err := resources(fn.Spec.Resources)
	if err != nil {
		return notReady(st, fn, "InvalidResources", err.Error())
	}
	if over, err := r.overQuota(ctx, fn, res); err != nil {
		return notReady(st, fn, "ServiceFailed", err.Error(), transient)
	} else if over != "" {
		return notReady(st, fn, "QuotaExceeded", over)
	}

	timeout, err := revisionTimeout(fn.Spec, r.MaxTimeout)
	if err != nil {
		return notReady(st, fn, "InvalidTimeout", err.Error())
	}

	ksvc, err := r.applyService(ctx, fn, image, project, env, ns.Labels[RuntimeLabel], res, timeout)
	if err != nil {
		return notReady(st, fn, "ServiceFailed", err.Error(), transient)
	}
	url, _, _ := unstructured.NestedString(ksvc.Object, "status", "address", "url")
	rev, _, _ := unstructured.NestedString(ksvc.Object, "status", "latestReadyRevisionName")
	st.URL, st.LatestReadyRevision = url, rev
	ready, reason, msg := knativeReady(ksvc)
	if !ready || url == "" {
		if reason == "" {
			reason = "ServiceNotReady"
		}
		return notReady(st, fn, reason, msg)
	}
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue,
		Reason: "Ready", Message: "serving revision " + rev, ObservedGeneration: fn.Generation})
	return buildErr
}

const transient = true

func notReady(st *v1alpha1.FunctionStatus, fn *v1alpha1.Function, reason, msg string, retry ...bool) error {
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse,
		Reason: reason, Message: msg, ObservedGeneration: fn.Generation})
	err := fmt.Errorf("%s: %s", reason, msg)
	if len(retry) > 0 && retry[0] {
		return transientError{err}
	}
	return err
}

// TokenAudience is the audience of the projected service account token,
// the one the Auth API accepts for workloads.
const TokenAudience = "flyerbase-auth"

const tokenDir = "/var/run/secrets/flyerbase"

// reservedEnv are the variables the controller sets itself; a Function's
// own env can't override them. Other FLYERBASE_ settings, such as the Data
// and Auth API URLs, are the Function's to set.
var reservedEnv = map[string]bool{
	"FLYERBASE_PROJECT": true, "FLYERBASE_ENV": true,
	"FLYERBASE_FUNCTION": true, "FLYERBASE_SA_TOKEN_FILE": true,
}

// Reserved says whether a function's own env can't have a variable of this name:
// it is the controller's or Knative's.
func Reserved(name string) bool {
	return reservedEnv[name] || name == "PORT" || name == "K_SERVICE" || name == "K_CONFIGURATION" || name == "K_REVISION"
}

// applyService server-side applies the Knative Service, so fields Knative
// defaults are left alone and an unchanged spec is a no-op.
func (r *Reconciler) applyService(ctx context.Context, fn *v1alpha1.Function, image, project, env, runtimeClass string, res corev1.ResourceRequirements, timeout int64) (*unstructured.Unstructured, error) {
	envVars := []any{
		map[string]any{"name": "FLYERBASE_PROJECT", "value": project},
		map[string]any{"name": "FLYERBASE_ENV", "value": env},
		map[string]any{"name": "FLYERBASE_FUNCTION", "value": fn.Name},
	}
	for _, e := range fn.Spec.Env {
		if reservedEnv[e.Name] {
			continue
		}
		raw, err := json.Marshal(e)
		if err != nil {
			return nil, err
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		envVars = append(envVars, m)
	}
	annotations := map[string]any{}
	if s := fn.Spec.Scaling.MinScale; s != nil {
		annotations["autoscaling.knative.dev/min-scale"] = strconv.Itoa(int(*s))
	}
	if s := fn.Spec.Scaling.MaxScale; s != nil {
		annotations["autoscaling.knative.dev/max-scale"] = strconv.Itoa(int(*s))
	}
	if at := fn.Annotations[SecretsAnnotation]; at != "" {
		annotations[SecretsAnnotation] = at
	}
	envVars = append(envVars, map[string]any{"name": "FLYERBASE_SA_TOKEN_FILE", "value": tokenDir + "/token"})
	// Every function gets a service account token for the Auth API, which
	// exchanges it for the workload's Flyerbase token (docs/auth-api.md).
	container := map[string]any{
		"name": "function", "image": image, "env": envVars,
		"volumeMounts": []any{map[string]any{"name": "flyerbase-token", "mountPath": tokenDir, "readOnly": true}},
	}
	if m := amounts(res); len(m) > 0 {
		container["resources"] = m
	}
	for field, words := range map[string][]string{"command": fn.Spec.Command, "args": fn.Spec.Args} {
		if len(words) > 0 {
			list := make([]any, len(words))
			for i, w := range words {
				list[i] = w
			}
			container[field] = list
		}
	}
	podSpec := map[string]any{
		"containers": []any{container},
		"volumes": []any{map[string]any{"name": "flyerbase-token", "projected": map[string]any{
			"sources": []any{map[string]any{"serviceAccountToken": map[string]any{
				"audience": TokenAudience, "expirationSeconds": int64(3600), "path": "token",
			}}},
		}}},
	}
	if fn.Spec.ServiceAccountName != "" {
		podSpec["serviceAccountName"] = fn.Spec.ServiceAccountName
	}
	if runtimeClass != "" {
		// Knative refuses this field unless its feature flag is on, so a
		// function never runs unsandboxed by mistake.
		podSpec["runtimeClassName"] = runtimeClass
	}
	if c := fn.Spec.Scaling.Concurrency; c != nil {
		podSpec["containerConcurrency"] = *c
	}
	if timeout > 0 {
		// Knative has a second limit, for the first byte of the answer, with
		// a default of its own.
		podSpec["timeoutSeconds"], podSpec["responseStartTimeoutSeconds"] = timeout, timeout
	}
	labels := map[string]any{FunctionLabel: fn.Name}
	if fn.Spec.CloudIdentity {
		labels[CloudIdentityLabel] = "true"
	}
	tmplMeta := map[string]any{"labels": labels}
	if len(annotations) > 0 {
		tmplMeta["annotations"] = annotations
	}

	desired := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{
			"name": fn.Name, "namespace": fn.Namespace,
			"labels": map[string]any{
				FunctionLabel: fn.Name,
				// Not even a public function is reached here from the internet,
				// only through its route at the edge (public.go).
				"networking.knative.dev/visibility": "cluster-local",
			},
		},
		"spec": map[string]any{"template": map[string]any{"metadata": tmplMeta, "spec": podSpec}},
	}}
	desired.SetGroupVersionKind(KnativeService)
	if err := controllerutil.SetControllerReference(fn, desired, r.Scheme()); err != nil {
		return nil, err
	}
	//nolint:staticcheck // client.Apply with an unstructured object is the simplest SSA path here.
	if err := r.Patch(ctx, desired, client.Apply, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		return nil, err
	}
	return desired, nil
}

func knativeReady(ksvc *unstructured.Unstructured) (bool, string, string) {
	// Right after a change the status is still that of the revision before.
	if of, ok, _ := unstructured.NestedInt64(ksvc.Object, "status", "observedGeneration"); ok && of != ksvc.GetGeneration() {
		return false, "", "waiting for Knative to take the change"
	}
	conds, _, _ := unstructured.NestedSlice(ksvc.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != "Ready" {
			continue
		}
		reason, _ := m["reason"].(string)
		msg, _ := m["message"].(string)
		return m["status"] == "True", reason, msg
	}
	return false, "", "waiting for Knative"
}

// syncTriggers writes every ready, triggered Function in the namespace to the
// dispatcher's ConfigMap. Its content is deterministic, so an unchanged set
// is not rewritten.
func (r *Reconciler) syncTriggers(ctx context.Context, namespace string) error {
	var list v1alpha1.FunctionList
	if err := r.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return err
	}
	triggers := []dispatch.FileTrigger{}
	for _, f := range list.Items {
		if f.Status.Trigger == nil || f.Status.URL == "" || !f.DeletionTimestamp.IsZero() ||
			!meta.IsStatusConditionTrue(f.Status.Conditions, "Ready") {
			continue
		}
		triggers = append(triggers, FileTrigger(&f))
	}
	slices.SortFunc(triggers, func(a, b dispatch.FileTrigger) int { return strings.Compare(a.Name, b.Name) })
	raw, err := json.MarshalIndent(map[string]any{"triggers": triggers}, "", "  ")
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: TriggersConfigMap, Namespace: namespace}}
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		if cm.Labels == nil {
			cm.Labels = map[string]string{}
		}
		cm.Labels["app.kubernetes.io/managed-by"] = fieldOwner
		cm.Data = map[string]string{TriggersKey: string(raw)}
		return nil
	})
	if err == nil && result != controllerutil.OperationResultNone {
		// Else a new function waits a minute or more for its first event, and what comes for
		// a deleted one is given up on for as long, which raises an alert.
		remount.Pods(ctx, r.Client, namespace, dispatcherApp, cm.ResourceVersion)
	}
	return err
}

// FileTrigger is the dispatcher config for a ready Function.
func FileTrigger(f *v1alpha1.Function) dispatch.FileTrigger {
	d := f.Spec.Delivery
	ft := dispatch.FileTrigger{
		Name: TriggerName(f.Name), Stream: f.Status.Trigger.Stream, Filter: f.Status.Trigger.Filter,
		Types: f.Status.Trigger.Types, Fields: f.Status.Trigger.Fields, Path: f.Status.Trigger.Path, URL: f.Status.URL, MaxDeliver: d.MaxDeliver,
		Concurrency: d.Concurrency, MaxAckPending: d.MaxInFlight, Ordered: d.Ordered,
	}
	for _, b := range d.Backoff {
		ft.Backoff = append(ft.Backoff, b.Duration.String())
	}
	if t := cmp.Or(f.Spec.Timeout, d.Timeout); t != nil {
		ft.Timeout = t.Duration.String()
	}
	if s := f.Status.Trigger.Since; s != nil {
		t := s.Time
		ft.StartAt = &t
	}
	if s := f.Status.Trigger.Schedule; s != nil {
		ft.Schedule = &schedule.Spec{Cron: s.Cron, Every: s.Every, TimeZone: s.TimeZone}
	}
	ft.Queue = f.Status.Trigger.Queue
	ft.RateLimit, _ = ParseRate(d.RateLimit) // checked in Reconcile
	return ft
}

func equalStatus(a, b *v1alpha1.FunctionStatus) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return string(ra) == string(rb)
}
