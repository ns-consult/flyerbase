package functions

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/jobs"
)

// batchSetup runs the controller of runs, and gives the cluster as the
// dispatcher sees it. Nothing here runs a Job: the tests say how one goes.
func batchSetup(t *testing.T, keep time.Duration) (client.Client, *jobs.Kubernetes) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "deploy", "crds")}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&BatchReconciler{Client: mgr.GetClient(), Keep: keep}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = mgr.Start(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app",
		Labels: map[string]string{ProjectLabel: "demo", EnvLabel: "dev", RuntimeLabel: "gvisor"}}}); err != nil {
		t.Fatal(err)
	}
	k, err := jobs.NewKubernetes(cfg, "app")
	if err != nil {
		t.Fatal(err)
	}
	return c, k
}

func exportJob() *v1alpha1.BatchJob {
	return &v1alpha1.BatchJob{ObjectMeta: metav1.ObjectMeta{Name: "export", Namespace: "app"}, Spec: v1alpha1.BatchJobSpec{
		Image: "example.com/export:v1", Args: []string{"-all"}, ServiceAccountName: "export", Retries: 2,
		Timeout:   &metav1.Duration{Duration: 6 * time.Hour},
		Resources: &v1alpha1.FunctionResources{Limits: &v1alpha1.ResourceAmounts{Memory: ptr.To(resource.MustParse("1Gi"))}},
		Env:       []corev1.EnvVar{{Name: "BUCKET", Value: "exports"}, {Name: "FLYERBASE_RUN", Value: "mine"}},
	}}
}

func place(t *testing.T, k *jobs.Kubernetes, id string, want jobs.State) jobs.Place {
	t.Helper()
	var last []jobs.Place
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		var err error
		if last, err = k.List(t.Context()); err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(last, func(p jobs.Place) bool { return p.ID == id && p.State == want }); i >= 0 {
			return last[i]
		}
	}
	t.Fatalf("run %s isn't %s: %+v", id, want, last)
	return jobs.Place{}
}

// jobOf waits for the Kubernetes Job of a run.
func jobOf(t *testing.T, c client.Client, id string) *batchv1.Job {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		var list batchv1.JobList
		if err := c.List(t.Context(), &list, client.InNamespace("app")); err != nil {
			t.Fatal(err)
		}
		for i := range list.Items {
			for _, e := range list.Items[i].Spec.Template.Spec.Containers[0].Env {
				if e.Name == "FLYERBASE_RUN" && e.Value == id {
					return &list.Items[i]
				}
			}
		}
	}
	t.Fatalf("run %s has no Job", id)
	return nil
}

func says(t *testing.T, c client.Client, job *batchv1.Job, change func(*batchv1.JobStatus)) {
	t.Helper()
	change(&job.Status)
	if err := c.Status().Update(t.Context(), job); err != nil {
		t.Fatal(err)
	}
}

func failedBecause(reason string) func(*batchv1.JobStatus) {
	now := metav1.Now()
	return func(s *batchv1.JobStatus) {
		s.Active, s.Ready, s.Failed = 0, ptr.To[int32](0), 1
		for _, typ := range []batchv1.JobConditionType{batchv1.JobFailureTarget, batchv1.JobFailed} {
			s.Conditions = append(s.Conditions, batchv1.JobCondition{Type: typ, Status: corev1.ConditionTrue, Reason: reason, Message: "said Kubernetes", LastTransitionTime: now})
		}
	}
}

func TestBatchRuns(t *testing.T) {
	c, k := batchSetup(t, 0)
	ctx := t.Context()
	if err := c.Create(ctx, exportJob()); err != nil {
		t.Fatal(err)
	}
	data := `{"cost":"$(FLYERBASE_ENV) $$5"}`
	for range 2 { // twice is once
		if err := k.Run(ctx, "export", "Dec_2026", data); err != nil {
			t.Fatal(err)
		}
	}
	job := jobOf(t, c, "Dec_2026")
	place(t, k, "Dec_2026", jobs.Pending)
	pod := job.Spec.Template.Spec
	box := pod.Containers[0]
	env := map[string]string{}
	for _, e := range box.Env {
		env[e.Name] = e.Value
	}
	if *job.Spec.ActiveDeadlineSeconds != 6*3600 || *job.Spec.BackoffLimit != 2 || *job.Spec.PodReplacementPolicy != batchv1.Failed {
		t.Errorf("the Job's limits: %+v", job.Spec)
	}
	if box.Image != "example.com/export:v1" || !slices.Equal(box.Args, []string{"-all"}) || box.Resources.Limits.Memory().String() != "1Gi" ||
		pod.ServiceAccountName != "export" || *pod.RuntimeClassName != "gvisor" || *pod.AutomountServiceAccountToken || job.Spec.Template.Labels[JobLabel] != "export" {
		t.Errorf("the pod: %+v", job.Spec.Template)
	}
	if tok := pod.Volumes[0].Projected.Sources[0].ServiceAccountToken; tok.Audience != TokenAudience || env["FLYERBASE_SA_TOKEN_FILE"] != box.VolumeMounts[0].MountPath+"/"+tok.Path {
		t.Errorf("the token: %+v, %v", tok, env)
	}
	if env["FLYERBASE_RUN_DATA"] != `{"cost":"$$(FLYERBASE_ENV) $$$$5"}` || env["BUCKET"] != "exports" || env["FLYERBASE_JOB"] != "export" || env["FLYERBASE_PROJECT"] != "demo" {
		t.Errorf("the environment: %v", env)
	}

	now := metav1.Now()
	says(t, c, job, func(s *batchv1.JobStatus) { s.StartTime, s.Active, s.Ready = &now, 1, ptr.To[int32](1) })
	if p := place(t, k, "Dec_2026", jobs.Running); p.StartedAt == nil {
		t.Errorf("running: %+v", p)
	}
	says(t, c, job, func(s *batchv1.JobStatus) {
		s.Active, s.Ready, s.Succeeded, s.CompletionTime = 0, ptr.To[int32](0), 1, &now
		s.Conditions = []batchv1.JobCondition{{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now}}
	})
	if p := place(t, k, "Dec_2026", jobs.Succeeded); p.EndedAt == nil {
		t.Errorf("succeeded: %+v", p)
	}

	for id, c2 := range map[string]struct {
		reason string
		want   jobs.State
		says   string
	}{
		"slow":   {batchv1.JobReasonDeadlineExceeded, jobs.TimedOut, "it took longer than 6h0m0s"},
		"broken": {batchv1.JobReasonBackoffLimitExceeded, jobs.Failed, "its container ended with status 3"},
	} {
		if err := k.Run(ctx, "export", id, ""); err != nil {
			t.Fatal(err)
		}
		job := jobOf(t, c, id)
		if id == "broken" {
			p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: id, Namespace: "app", Labels: map[string]string{"batch.kubernetes.io/job-name": job.Name}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "job", Image: "x"}}}}
			if err := c.Create(ctx, p); err != nil {
				t.Fatal(err)
			}
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "job", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 3, FinishedAt: now}}}}
			if err := c.Status().Update(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		says(t, c, job, func(s *batchv1.JobStatus) { s.StartTime = &now; failedBecause(c2.reason)(s) })
		if p := place(t, k, id, c2.want); p.Reason != c2.says {
			t.Errorf("%s: %q, want %q", id, p.Reason, c2.says)
		}
	}

	// A canceled run is one only when its pods are gone.
	if err := k.Run(ctx, "export", "unwanted", ""); err != nil {
		t.Fatal(err)
	}
	job = jobOf(t, c, "unwanted")
	says(t, c, job, func(s *batchv1.JobStatus) { s.StartTime, s.Active, s.Ready = &now, 1, ptr.To[int32](1) })
	place(t, k, "unwanted", jobs.Running)
	if err := k.Cancel(ctx, "export", "unwanted"); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if err := c.Get(ctx, client.ObjectKeyFromObject(job), job); err != nil {
			t.Fatal(err)
		}
		if !job.DeletionTimestamp.IsZero() {
			break
		}
		if i > 300 {
			t.Fatal("the Job of a canceled run stays")
		}
		time.Sleep(30 * time.Millisecond)
	}
	place(t, k, "unwanted", jobs.Running)
	job.Finalizers = nil // what Kubernetes does once the pods are gone
	if err := c.Update(ctx, job); err != nil {
		t.Fatal(err)
	}
	place(t, k, "unwanted", jobs.Canceled)

	if err := k.Run(ctx, "import", "a", ""); err != nil {
		t.Fatal(err)
	}
	if p := place(t, k, "a", jobs.Failed); p.Reason != "there is no BatchJob import" {
		t.Errorf("a job that isn't there: %+v", p)
	}
}

func TestBatchRunGoesAfterItsEnd(t *testing.T) {
	c, k := batchSetup(t, 500*time.Millisecond)
	if err := k.Run(t.Context(), "import", "a", ""); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		var list v1alpha1.BatchRunList
		if err := c.List(t.Context(), &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Items) == 0 {
			return
		}
	}
	t.Fatal("the run stays")
}

func TestBatchJobIsChecked(t *testing.T) {
	c, _ := batchSetup(t, 0)
	for name, change := range map[string]func(*v1alpha1.BatchJob){
		"":                   func(*v1alpha1.BatchJob) {},
		"between 1s and 24h": func(j *v1alpha1.BatchJob) { j.Spec.Timeout = &metav1.Duration{Duration: 25 * time.Hour} },
		"at most 50":         func(j *v1alpha1.BatchJob) { j.Name = strings.Repeat("a", 51) },
		"spec.retries":       func(j *v1alpha1.BatchJob) { j.Spec.Retries = 11 },
		"spec.image":         func(j *v1alpha1.BatchJob) { j.Spec.Image = "" },
	} {
		j := exportJob()
		change(j)
		err := c.Create(t.Context(), j)
		if name == "" && err != nil || name != "" && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), name)) {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// behind is a cache that hasn't seen any Job yet.
type behind struct{ client.Client }

func (b behind) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*batchv1.Job); ok {
		return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
	}
	return b.Client.Get(ctx, key, obj, opts...)
}

// A run doesn't end because the cache hasn't seen its Job.
func TestBatchRunWithAJobThatTheCacheLacks(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	for _, c := range []struct {
		name          string
		there, cancel bool
		phase         string
		jobLeft       bool
	}{
		{"goes on", true, false, v1alpha1.BatchPending, true},
		{"deleted", false, false, v1alpha1.BatchFailed, false},
		{"canceled", true, true, v1alpha1.BatchPending, false}, // until its Job is gone
		{"canceled and gone", false, true, v1alpha1.BatchCanceled, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := &v1alpha1.BatchRun{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "app", UID: "u1"},
				Spec: v1alpha1.BatchRunSpec{Job: "export", Run: "r", Cancel: c.cancel}, Status: v1alpha1.BatchRunStatus{Phase: v1alpha1.BatchPending, JobName: "r"}}
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "app"}}
			if err := ctrl.SetControllerReference(run, job, scheme); err != nil {
				t.Fatal(err)
			}
			b := fake.NewClientBuilder().WithScheme(scheme).WithObjects(run).WithStatusSubresource(run)
			if c.there {
				b = b.WithObjects(job)
			}
			live := b.Build()
			r := &BatchReconciler{Client: behind{live}, Live: live}
			key := client.ObjectKeyFromObject(run)
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			if err := live.Get(t.Context(), key, run); err != nil || string(run.Status.Phase) != c.phase {
				t.Errorf("%+v %v", run.Status, err)
			}
			if err := live.Get(t.Context(), key, job); (err == nil) != c.jobLeft {
				t.Errorf("its Job: %v", err)
			}
		})
	}
}
