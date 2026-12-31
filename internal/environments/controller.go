// Package environments makes the boundary of each project environment on a
// shared cluster: a namespace, a NATS account, network policies and a quota
// (ADR-0022). The flyerbase-env chart is installed inside it.
package environments

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/functions"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const finalizer = "flyerbase.dev/environment"

// NATSAccounts is what the controller needs from NATS. Accounts implements it.
type NATSAccounts interface {
	Set(ctx context.Context, name string, acc account) (time.Duration, error)
	Delete(ctx context.Context, name string) error
	Check(ctx context.Context, seed string) error
}

// Reconciler makes each Environment.
type Reconciler struct {
	client.Client
	NATS NATSAccounts
	// Databases gives each environment a database on a shared server. Nil
	// leaves the env chart to run a Postgres of the environment's own.
	Databases *Databases
	// NATSReplicas is reported in the status, for the chart.
	NATSReplicas int64
	// Defaults are the limits of an environment whose project sets none.
	Defaults v1alpha1.EnvironmentLimits
	Network  Network
	// FunctionRuntime is the RuntimeClass of functions and their builds.
	// Empty runs them like any other pod.
	FunctionRuntime string
	// Retry is how long to wait for NATS, or for a namespace to go.
	Retry time.Duration
}

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		// Not for each time that the environment is used, nor for its status.
		For(&v1alpha1.Environment{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&corev1.Namespace{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Owns(&corev1.ResourceQuota{}).
		Owns(&corev1.LimitRange{}).
		// A project's limits are its environments' defaults.
		Watches(&v1alpha1.Project{}, handler.EnqueueRequestsFromMapFunc(r.environmentsOf)).
		Complete(r)
}

func (r *Reconciler) environmentsOf(ctx context.Context, o client.Object) []ctrl.Request {
	var list v1alpha1.EnvironmentList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var out []ctrl.Request
	for _, e := range list.Items {
		if e.Spec.Project == o.GetName() {
			out = append(out, ctrl.Request{NamespacedName: types.NamespacedName{Name: e.Name}})
		}
	}
	return out
}

// The controller reads the Secrets it makes by name and lists none. The
// manager must not cache Secrets or ConfigMaps, which would list them
// (cmd/flyerbase-environments). Its rights in the NATS namespace are in
// deploy/environments/controller.yaml.

// +kubebuilder:rbac:groups=flyerbase.dev,resources=projects,verbs=get;list;watch
// +kubebuilder:rbac:groups=flyerbase.dev,resources=environments,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=flyerbase.dev,resources=environments/status;environments/finalizers,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=resourcequotas;limitranges,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,resourceNames=flyerbase-nats;flyerbase-nats-sys,verbs=get
// +kubebuilder:rbac:groups="",resources=secrets,resourceNames=flyerbase-postgres,verbs=get;update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=create

// Reconcile implements reconcile.Reconciler.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var env v1alpha1.Environment
	if err := r.Get(ctx, req.NamespacedName, &env); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !env.DeletionTimestamp.IsZero() {
		return r.delete(ctx, &env)
	}

	before := env.Status.DeepCopy()
	env.Status.ObservedGeneration = env.Generation
	var again time.Duration
	err := r.reconcile(ctx, &env, &again)
	cond := metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready",
		Message: "the namespace, NATS account, network policies and quota are in place", ObservedGeneration: env.Generation}
	var nr notReady
	switch {
	case errors.As(err, &nr):
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, nr.reason, nr.msg
	case err != nil:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, "Error", err.Error()
	}
	meta.SetStatusCondition(&env.Status.Conditions, cond)
	if !reflect.DeepEqual(before, &env.Status) {
		if uerr := r.Status().Update(ctx, &env); uerr != nil {
			return ctrl.Result{}, uerr
		}
	}
	if errors.As(err, &nr) {
		return ctrl.Result{RequeueAfter: r.Retry}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: again}, nil
}

// notReady is a state that waits for something outside the controller.
type notReady struct{ reason, msg string }

func (e notReady) Error() string { return e.reason + ": " + e.msg }

// reconcile makes the environment. It sets again to when it has to be called again though
// nothing changes, if it has to.
func (r *Reconciler) reconcile(ctx context.Context, env *v1alpha1.Environment, again *time.Duration) error {
	var project v1alpha1.Project
	if err := r.Get(ctx, client.ObjectKey{Name: env.Spec.Project}, &project); err != nil {
		if apierrors.IsNotFound(err) {
			return notReady{"NoProject", "there is no Project " + env.Spec.Project}
		}
		return err
	}
	// Owned by its project, so deleting the project deletes it; and never
	// without the finalizer once anything exists in NATS.
	patch := client.MergeFromWithOptions(env.DeepCopy(), client.MergeFromWithOptimisticLock{})
	changed := controllerutil.AddFinalizer(env, finalizer)
	if owned, err := controllerutil.HasOwnerReference(env.OwnerReferences, &project, r.Scheme()); err != nil {
		return err
	} else if !owned {
		if err := controllerutil.SetOwnerReference(&project, env, r.Scheme()); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		status := env.Status
		if err := r.Patch(ctx, env, patch); err != nil {
			return err
		}
		env.Status = status // the patch answers with the stored one
	}

	name := subject.Account(env.Spec.Project, env.Spec.Environment)
	limits := merge(env.Spec.Limits, project.Spec.Limits, r.Defaults)
	if err := r.namespace(ctx, env, name); err != nil {
		return err
	}
	env.Status.Namespace = name
	// The policies and quota come before anything that could use the
	// namespace, and before its key exists.
	if err := r.policies(ctx, env, name); err != nil {
		return err
	}
	if err := r.quota(ctx, env, name, limits); err != nil {
		return err
	}
	k, err := ensureKey(ctx, r.Client, client.ObjectKey{Namespace: name, Name: SeedSecret}, func(o client.Object) error {
		return controllerutil.SetControllerReference(env, o, r.Scheme())
	})
	if err != nil {
		return err
	}
	if *again, err = r.NATS.Set(ctx, name, account{PublicKey: k.public, EventLog: limits.EventLog.Value()}); err != nil {
		if errors.Is(err, errNoCapacity) {
			return notReady{"NoCapacity", err.Error()}
		}
		return err
	}
	env.Status.NATSAccount, env.Status.NATSReplicas = name, r.NATSReplicas
	env.Status.PostgresSecret, env.Status.PostgresCASecret = "", ""
	if r.Databases != nil {
		if err := r.Databases.ensure(ctx, r.Client, name, func(o client.Object) error {
			return controllerutil.SetControllerReference(env, o, r.Scheme())
		}); err != nil {
			return err
		}
		env.Status.PostgresSecret = PostgresSecret
		if r.Databases.CAFile != "" {
			env.Status.PostgresCASecret = PostgresSecret
		}
	}
	if err := r.NATS.Check(ctx, k.seed); err != nil {
		return notReady{"WaitingForNATS", "NATS does not accept the environment's key yet: " + err.Error()}
	}
	return nil
}

func (r *Reconciler) namespace(ctx context.Context, env *v1alpha1.Environment, name string) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	err := r.Get(ctx, client.ObjectKeyFromObject(ns), ns)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	case !metav1.IsControlledBy(ns, env):
		// Never take over a namespace someone else made: deleting the
		// environment would delete it.
		return notReady{"NamespaceExists", "namespace " + name + " exists and is not this environment's"}
	case !ns.DeletionTimestamp.IsZero():
		return notReady{"NamespaceTerminating", "namespace " + name + " is being deleted"}
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, ns, func() error {
		setManagedBy(ns)
		ns.Labels[functions.ProjectLabel] = env.Spec.Project
		ns.Labels[functions.EnvLabel] = env.Spec.Environment
		// The edge accepts routes from labeled namespaces only.
		ns.Labels["flyerbase.dev/edge"] = "enabled"
		if r.FunctionRuntime != "" {
			ns.Labels[functions.RuntimeLabel] = r.FunctionRuntime
		} else {
			delete(ns.Labels, functions.RuntimeLabel)
		}
		return controllerutil.SetControllerReference(env, ns, r.Scheme())
	})
	return err
}

func (r *Reconciler) quota(ctx context.Context, env *v1alpha1.Environment, ns string, l v1alpha1.EnvironmentLimits) error {
	q := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "flyerbase-environment", Namespace: ns}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, q, func() error {
		setManagedBy(q)
		q.Spec.Hard = corev1.ResourceList{
			corev1.ResourceRequestsCPU:     *l.CPU,
			corev1.ResourceLimitsMemory:    *l.Memory,
			corev1.ResourceRequestsStorage: *l.Storage,
			corev1.ResourcePods:            *l.Pods,
			// A tenant's traffic comes through the shared gateway.
			corev1.ResourceServicesLoadBalancers: resource.MustParse("0"),
			corev1.ResourceServicesNodePorts:     resource.MustParse("0"),
		}
		return controllerutil.SetControllerReference(env, q, r.Scheme())
	}); err != nil {
		return err
	}
	// The quota refuses pods that don't say what they need, and not every
	// pod does (builds, Knative's sidecar, Postgres).
	lr := &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: "flyerbase-environment", Namespace: ns}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, lr, func() error {
		setManagedBy(lr)
		lr.Spec.Limits = []corev1.LimitRangeItem{{
			Type:           corev1.LimitTypeContainer,
			DefaultRequest: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("25m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			Default:        corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		}}
		return controllerutil.SetControllerReference(env, lr, r.Scheme())
	})
	return err
}

// delete removes the environment in an order that leaves nothing behind: the
// pods first, so nothing writes to the log any more, then the database, the log
// and the account.
func (r *Reconciler) delete(ctx context.Context, env *v1alpha1.Environment) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(env, finalizer) {
		return ctrl.Result{}, nil
	}
	name := subject.Account(env.Spec.Project, env.Spec.Environment)
	var ns corev1.Namespace
	err := r.Get(ctx, client.ObjectKey{Name: name}, &ns)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	if err == nil && metav1.IsControlledBy(&ns, env) {
		if ns.DeletionTimestamp.IsZero() {
			uid := ns.UID
			if err := r.Delete(ctx, &ns, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: r.Retry}, nil
	}
	if r.Databases != nil {
		if err := r.Databases.drop(ctx, name); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.NATS.Delete(ctx, name); err != nil {
		return ctrl.Result{}, err
	}
	controllerutil.RemoveFinalizer(env, finalizer)
	return ctrl.Result{}, r.Update(ctx, env)
}

// merge takes each limit from the first that sets it.
func merge(ls ...v1alpha1.EnvironmentLimits) v1alpha1.EnvironmentLimits {
	var out v1alpha1.EnvironmentLimits
	for _, l := range ls {
		for _, f := range []struct{ dst, src **resource.Quantity }{
			{&out.CPU, &l.CPU}, {&out.Memory, &l.Memory}, {&out.Storage, &l.Storage}, {&out.Pods, &l.Pods}, {&out.EventLog, &l.EventLog}, {&out.AwakeHours, &l.AwakeHours},
		} {
			if *f.dst == nil && *f.src != nil {
				q := (*f.src).DeepCopy()
				*f.dst = &q
			}
		}
		if out.SleepAfter == nil && l.SleepAfter != nil {
			out.SleepAfter = &metav1.Duration{Duration: l.SleepAfter.Duration}
		}
	}
	return out
}

// DefaultLimits fit the minimal profile and a few functions.
func DefaultLimits() v1alpha1.EnvironmentLimits {
	q := func(s string) *resource.Quantity { v := resource.MustParse(s); return &v }
	return v1alpha1.EnvironmentLimits{CPU: q("2"), Memory: q("8Gi"), Storage: q("10Gi"), Pods: q("30"), EventLog: q("1Gi")}
}

// Validate refuses limits that leave one out.
func Validate(l v1alpha1.EnvironmentLimits) error {
	for name, q := range map[string]*resource.Quantity{"cpu": l.CPU, "memory": l.Memory, "storage": l.Storage, "pods": l.Pods, "eventLog": l.EventLog} {
		if q == nil || q.Sign() <= 0 {
			return fmt.Errorf("the default limit %s must be more than 0", name)
		}
	}
	return nil
}
