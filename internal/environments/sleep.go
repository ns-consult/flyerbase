package environments

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const (
	// replicasAnnotation keeps a sleeping Deployment's number of replicas.
	replicasAnnotation = "flyerbase.dev/replicas"
	// knativeRevision labels the Deployments of functions, which Knative
	// stops by itself.
	knativeRevision = "serving.knative.dev/revision"
)

// Sleeper stops the services of an Environment that nobody uses, and starts
// them again. Whoever forwards requests to an environment says that it is in
// use by moving v1alpha1.LastActiveAnnotation forward.
//
// It is a controller of its own, so that waking doesn't wait for NATS.
type Sleeper struct {
	client.Client
	// Defaults are the SleepAfter and AwakeHours of an environment whose
	// project sets none. A nil or zero SleepAfter never sleeps.
	Defaults v1alpha1.EnvironmentLimits
	// MaxAwake is how many environments may be awake at once. 0 is no limit.
	MaxAwake int
	// Retry is how long an environment waits when MaxAwake others are awake.
	Retry time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// SetupWithManager registers the controller.
func (s *Sleeper) SetupWithManager(mgr ctrl.Manager) error {
	r := Reconciler{Client: s.Client}
	return ctrl.NewControllerManagedBy(mgr).
		Named("environment-sleep").
		For(&v1alpha1.Environment{}).
		Watches(&v1alpha1.Project{}, handler.EnqueueRequestsFromMapFunc(r.environmentsOf)).
		// One at a time, so that MaxAwake counts right.
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(s)
}

// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;patch

// Reconcile implements reconcile.Reconciler.
func (s *Sleeper) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var env v1alpha1.Environment
	if err := s.Get(ctx, req.NamespacedName, &env); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !env.DeletionTimestamp.IsZero() || env.Status.Namespace == "" {
		return ctrl.Result{}, nil
	}
	var project v1alpha1.Project
	if err := s.Get(ctx, client.ObjectKey{Name: env.Spec.Project}, &project); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	limits := merge(env.Spec.Limits, project.Spec.Limits, s.Defaults)
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}

	// The status is one writer's at a time: a stale copy is refused below,
	// before anything in the namespace has changed.
	old := env.DeepCopy()
	d := decide(&env, limits, now().UTC())
	if d.awake && env.Status.Usage.AwakeSince == nil && s.MaxAwake > 0 {
		n, err := s.awake(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		if n >= s.MaxAwake {
			d = decision{reason: v1alpha1.ReasonClusterBusy, message: "too many environments are awake; this one starts when another goes to sleep", again: s.Retry}
		}
	}
	if d.awake {
		if env.Status.Usage.AwakeSince == nil {
			env.Status.Usage.AwakeSince = ptr.To(metav1.NewTime(now().UTC().Truncate(time.Second)))
		}
	} else {
		env.Status.Usage.AwakeSince = nil
	}
	cond := metav1.Condition{Type: v1alpha1.ConditionAwake, Status: metav1.ConditionFalse, Reason: d.reason, Message: d.message, ObservedGeneration: env.Generation}
	if d.awake {
		cond.Status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&env.Status.Conditions, cond)
	if !reflect.DeepEqual(old.Status, env.Status) {
		if err := s.Status().Patch(ctx, &env, client.MergeFromWithOptions(old, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	if err := s.scale(ctx, subject.Account(env.Spec.Project, env.Spec.Environment), d.awake); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: d.again}, nil
}

type decision struct {
	awake           bool
	reason, message string
	// again is when to look again, if nothing changes before.
	again time.Duration
}

// decide brings the environment's usage up to now, and says whether its
// services should run.
func decide(env *v1alpha1.Environment, l v1alpha1.EnvironmentLimits, now time.Time) decision {
	u := &env.Status.Usage
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	next := month.AddDate(0, 1, 0).Sub(now)
	if m := month.Format("2006-01"); u.Month != m {
		// What was awake over midnight counts from there.
		u.Month, u.AwakeSeconds = m, 0
		if u.AwakeSince != nil && u.AwakeSince.Time.Before(month) {
			u.AwakeSince = ptr.To(metav1.NewTime(month))
		}
	}
	used := time.Duration(u.AwakeSeconds) * time.Second
	if u.AwakeSince != nil {
		used += max(now.Sub(u.AwakeSince.Time), 0)
	}
	asleep := func(reason, message string, again time.Duration) decision {
		u.AwakeSeconds = int64(used / time.Second)
		return decision{reason: reason, message: message, again: again}
	}
	if env.Spec.Paused {
		return asleep(v1alpha1.ReasonPaused, "spec.paused is set", 0)
	}
	d := decision{awake: true, reason: v1alpha1.ReasonInUse, message: "the environment's services run", again: next}
	if l.AwakeHours != nil {
		left := time.Duration(l.AwakeHours.AsApproximateFloat64()*float64(time.Hour)) - used
		if left <= 0 {
			return asleep(v1alpha1.ReasonAwakeHoursUsed, fmt.Sprintf("it was awake for its %s hours of %s", l.AwakeHours, u.Month), next)
		}
		d.again = min(d.again, left)
	}
	if l.SleepAfter == nil || l.SleepAfter.Duration <= 0 {
		return d
	}
	last := env.CreationTimestamp.Time
	if t, err := time.Parse(time.RFC3339, env.Annotations[v1alpha1.LastActiveAnnotation]); err == nil && t.After(last) {
		last = t
	}
	idle := now.Sub(last)
	if idle >= l.SleepAfter.Duration {
		return asleep(v1alpha1.ReasonIdle, "nobody has used it for "+l.SleepAfter.Duration.String()+"; the next request wakes it", 0)
	}
	d.again = min(d.again, l.SleepAfter.Duration-idle)
	return d
}

// awake counts the environments that are.
func (s *Sleeper) awake(ctx context.Context) (int, error) {
	var list v1alpha1.EnvironmentList
	if err := s.List(ctx, &list); err != nil {
		return 0, err
	}
	n := 0
	for _, e := range list.Items {
		if e.Status.Usage.AwakeSince != nil {
			n++
		}
	}
	return n, nil
}

// scale stops the namespace's Deployments, or gives them back the replicas
// that they had.
func (s *Sleeper) scale(ctx context.Context, ns string, awake bool) error {
	var list appsv1.DeploymentList
	if err := s.List(ctx, &list, client.InNamespace(ns)); err != nil {
		return err
	}
	for i := range list.Items {
		d := &list.Items[i]
		if _, ok := d.Labels[knativeRevision]; ok {
			continue
		}
		before := client.MergeFromWithOptions(d.DeepCopy(), client.MergeFromWithOptimisticLock{})
		saved, asleep := d.Annotations[replicasAnnotation]
		running := ptr.Deref(d.Spec.Replicas, 1)
		switch {
		case awake && asleep:
			// An upgrade may have started it already, with another number.
			if n, err := strconv.ParseInt(saved, 10, 32); err == nil && running == 0 {
				d.Spec.Replicas = ptr.To(int32(n))
			}
			delete(d.Annotations, replicasAnnotation)
		case !awake && running > 0:
			metav1.SetMetaDataAnnotation(&d.ObjectMeta, replicasAnnotation, strconv.Itoa(int(running)))
			d.Spec.Replicas = ptr.To(int32(0))
		default:
			continue
		}
		if err := s.Patch(ctx, d, before); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
