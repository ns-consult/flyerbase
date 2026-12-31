package functions

import (
	"context"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

const (
	// JobLabel is on the pods of a BatchJob's runs. The Environment controller's
	// network policy goes by it.
	JobLabel = "flyerbase.dev/job"
	// RunLabel is on them too, with the name of the BatchRun.
	RunLabel = "flyerbase.dev/run"
	// keepRun is how long a run that has ended stays in the cluster, with the logs
	// of its pods. The Data API answers for longer.
	keepRun = 24 * time.Hour
	// defaultRunTimeout is for a BatchJob without a timeout.
	defaultRunTimeout = time.Hour
)

// BatchReconciler makes a Kubernetes Job of each BatchRun.
type BatchReconciler struct {
	client.Client
	// Live reads from the cluster itself and not from Client's cache, which is a
	// little behind. SetupWithManager sets it.
	Live client.Reader
	// Keep is how long a run stays after its end; 0 means a day.
	Keep time.Duration
}

// SetupWithManager registers the controller. In a cluster that doesn't have the
// kinds of jobs yet, as while it is upgraded, it does nothing until the next
// start: functions go on without them.
func (r *BatchReconciler) SetupWithManager(mgr ctrl.Manager) error {
	kind := v1alpha1.GroupVersion.WithKind("BatchRun")
	if _, err := mgr.GetRESTMapper().RESTMapping(kind.GroupKind(), kind.Version); meta.IsNoMatchError(err) {
		mgr.GetLogger().Info("no jobs: the cluster has no BatchRun kind. Apply deploy/crds and restart this controller")
		return nil
	} else if err != nil {
		return err
	}
	if r.Live == nil {
		r.Live = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).For(&v1alpha1.BatchRun{}).Owns(&batchv1.Job{}).Complete(r)
}

// +kubebuilder:rbac:groups=flyerbase.dev,resources=batchjobs,verbs=get;list;watch
// +kubebuilder:rbac:groups=flyerbase.dev,resources=batchruns,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=flyerbase.dev,resources=batchruns/status,verbs=get;update;patch

// Reconcile implements reconcile.Reconciler.
func (r *BatchReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var run v1alpha1.BatchRun
	if err := r.Get(ctx, req.NamespacedName, &run); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !run.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // its Job goes with it
	}
	if v1alpha1.BatchFinal(run.Status.Phase) {
		keep := r.Keep
		if keep == 0 {
			keep = keepRun
		}
		if left := time.Until(run.Status.EndedAt.Add(keep)); left > 0 {
			return ctrl.Result{RequeueAfter: left}, nil
		}
		return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, &run, client.PropagationPolicy(metav1.DeletePropagationBackground)))
	}
	st := run.Status.DeepCopy()
	if err := r.reconcile(ctx, &run, st); err != nil {
		return ctrl.Result{}, err
	}
	if v1alpha1.BatchFinal(st.Phase) && st.EndedAt == nil {
		st.EndedAt = ptr.To(metav1.Now())
	}
	if equality.Semantic.DeepEqual(&run.Status, st) {
		return ctrl.Result{}, nil
	}
	run.Status = *st
	return ctrl.Result{}, r.Status().Update(ctx, &run)
}

func (r *BatchReconciler) reconcile(ctx context.Context, run *v1alpha1.BatchRun, st *v1alpha1.BatchRunStatus) error {
	var job batchv1.Job
	err := r.Get(ctx, client.ObjectKeyFromObject(run), &job)
	if apierrors.IsNotFound(err) && (run.Spec.Cancel || st.JobName != "") {
		// The cache may not have seen a Job that was made a moment ago. The run must
		// not end while its Job goes on.
		err = r.Live.Get(ctx, client.ObjectKeyFromObject(run), &job)
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if apierrors.IsNotFound(err) {
		switch {
		case run.Spec.Cancel:
			st.Phase, st.Reason = v1alpha1.BatchCanceled, ""
		case st.JobName != "":
			st.Phase, st.Reason = v1alpha1.BatchFailed, "its Kubernetes Job was deleted"
		default:
			return r.begin(ctx, run, st)
		}
		return nil
	}
	if !metav1.IsControlledBy(&job, run) {
		st.Phase, st.Reason = v1alpha1.BatchFailed, "there is another Kubernetes Job of this name"
		return nil
	}
	st.JobName, st.StartedAt = job.Name, job.Status.StartTime
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type { //nolint:exhaustive // the others say nothing of its end
		case batchv1.JobComplete:
			st.Phase, st.Reason, st.EndedAt = v1alpha1.BatchSucceeded, "", ptr.To(c.LastTransitionTime)
			return nil
		case batchv1.JobFailed:
			st.Phase, st.EndedAt = v1alpha1.BatchFailed, ptr.To(c.LastTransitionTime)
			if c.Reason == batchv1.JobReasonDeadlineExceeded {
				st.Phase, st.Reason = v1alpha1.BatchTimedOut, "it took longer than "+(time.Duration(ptr.Deref(job.Spec.ActiveDeadlineSeconds, 0))*time.Second).String()
				return nil
			}
			st.Reason = c.Message
			if why, err := r.lastExit(ctx, &job); err != nil {
				return err
			} else if why != "" {
				st.Reason = why
			}
			return nil
		}
	}
	if run.Spec.Cancel {
		// The Job stays until its pods are gone, and only then is the run canceled.
		if job.DeletionTimestamp.IsZero() {
			return client.IgnoreNotFound(r.Delete(ctx, &job, client.PropagationPolicy(metav1.DeletePropagationForeground)))
		}
		return nil
	}
	st.Phase, st.Reason = v1alpha1.BatchPending, ""
	if ptr.Deref(job.Status.Ready, 0) > 0 {
		st.Phase = v1alpha1.BatchRunning
	} else if job.Status.Failed > 0 {
		st.Reason = fmt.Sprintf("%d of its tries failed; the next one is about to start", job.Status.Failed)
	}
	return nil
}

// begin makes the run's Job.
func (r *BatchReconciler) begin(ctx context.Context, run *v1alpha1.BatchRun, st *v1alpha1.BatchRunStatus) error {
	failed := func(reason string) error {
		st.Phase, st.Reason = v1alpha1.BatchFailed, reason
		return nil
	}
	var def v1alpha1.BatchJob
	if err := r.Get(ctx, client.ObjectKey{Namespace: run.Namespace, Name: run.Spec.Job}, &def); apierrors.IsNotFound(err) {
		return failed(fmt.Sprintf("there is no BatchJob %s", run.Spec.Job))
	} else if err != nil {
		return err
	}
	var ns corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: run.Namespace}, &ns); err != nil {
		return err
	}
	project, env := ns.Labels[ProjectLabel], ns.Labels[EnvLabel]
	if project == "" || env == "" {
		return failed(fmt.Sprintf("namespace %s needs labels %s and %s", run.Namespace, ProjectLabel, EnvLabel))
	}
	res, err := resources(def.Spec.Resources)
	if err != nil {
		return failed(err.Error())
	}
	job := runJob(&def, run, project, env, ns.Labels[RuntimeLabel], res)
	if err := controllerutil.SetControllerReference(run, job, r.Scheme()); err != nil {
		return err
	}
	switch err := r.Create(ctx, job); {
	case apierrors.IsInvalid(err), apierrors.IsForbidden(err):
		return failed(err.Error())
	case err != nil && !apierrors.IsAlreadyExists(err):
		return err
	}
	st.Phase, st.JobName = v1alpha1.BatchPending, job.Name
	return nil
}

// reservedRunEnv are the variables that every run gets.
var reservedRunEnv = map[string]bool{
	"FLYERBASE_PROJECT": true, "FLYERBASE_ENV": true, "FLYERBASE_JOB": true, "FLYERBASE_RUN": true,
	"FLYERBASE_RUN_DATA": true, "FLYERBASE_SA_TOKEN_FILE": true,
}

func runJob(def *v1alpha1.BatchJob, run *v1alpha1.BatchRun, project, env, runtimeClass string, res corev1.ResourceRequirements) *batchv1.Job {
	labels := map[string]string{JobLabel: def.Name, RunLabel: run.Name}
	vars := []corev1.EnvVar{
		{Name: "FLYERBASE_PROJECT", Value: project}, {Name: "FLYERBASE_ENV", Value: env},
		{Name: "FLYERBASE_JOB", Value: def.Name}, {Name: "FLYERBASE_RUN", Value: run.Spec.Run},
		// Kubernetes puts $(NAME) in the place of another variable, and $$ is a $.
		{Name: "FLYERBASE_RUN_DATA", Value: escapeEnv(run.Spec.Data)},
		{Name: "FLYERBASE_SA_TOKEN_FILE", Value: tokenDir + "/token"},
	}
	for _, e := range def.Spec.Env {
		if !reservedRunEnv[e.Name] {
			vars = append(vars, e)
		}
	}
	timeout := defaultRunTimeout
	if def.Spec.Timeout != nil {
		timeout = def.Spec.Timeout.Duration
	}
	pod := corev1.PodSpec{
		RestartPolicy:      corev1.RestartPolicyNever,
		ServiceAccountName: def.Spec.ServiceAccountName,
		// A run has no way into the cluster's own API.
		AutomountServiceAccountToken: ptr.To(false),
		EnableServiceLinks:           ptr.To(false),
		Containers: []corev1.Container{{
			Name: "job", Image: def.Spec.Image, Args: def.Spec.Args, Env: vars, Resources: res,
			VolumeMounts: []corev1.VolumeMount{{Name: "flyerbase-token", MountPath: tokenDir, ReadOnly: true}},
		}},
		Volumes: []corev1.Volume{{Name: "flyerbase-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
				Audience: TokenAudience, ExpirationSeconds: ptr.To[int64](3600), Path: "token",
			}}},
		}}}},
	}
	if runtimeClass != "" {
		pod.RuntimeClassName = &runtimeClass
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: run.Name, Namespace: run.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptr.To(def.Spec.Retries),
			ActiveDeadlineSeconds: ptr.To(int64((timeout + time.Second - 1) / time.Second)),
			// Not two tries at once: the next one waits until the last has ended.
			PodReplacementPolicy: ptr.To(batchv1.Failed),
			Template:             corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod},
		},
	}
}

// lastExit says how the last try ended, or nothing.
func (r *BatchReconciler) lastExit(ctx context.Context, job *batchv1.Job) (string, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{"batch.kubernetes.io/job-name": job.Name}); err != nil {
		return "", err
	}
	var last *corev1.ContainerStateTerminated
	for _, p := range pods.Items {
		for _, s := range p.Status.ContainerStatuses {
			if t := s.State.Terminated; t != nil && (last == nil || last.FinishedAt.Before(&t.FinishedAt)) {
				last = t
			}
		}
	}
	switch {
	case last == nil:
		return "", nil
	case last.Reason == "OOMKilled":
		return "it used more memory than its limit", nil
	}
	return fmt.Sprintf("its container ended with status %d", last.ExitCode), nil
}

func escapeEnv(s string) string { return strings.ReplaceAll(s, "$", "$$") }
