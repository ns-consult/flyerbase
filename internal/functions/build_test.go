package functions

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestJobName(t *testing.T) {
	long := strings.Repeat("a", 60)
	if n := jobName(long, "0123456789ab"); len(n) > 63 || !strings.HasSuffix(n, "-build-0123456789ab") {
		t.Fatalf("job name %q (%d)", n, len(n))
	}
	a := SourceKey(&v1alpha1.FunctionSource{Git: "g", Revision: "v1"})
	b := SourceKey(&v1alpha1.FunctionSource{Git: "g", Revision: "v2"})
	if a == b || len(a) != 12 {
		t.Fatalf("keys %q %q", a, b)
	}
}

// finishJob plays the Job controller, which envtest does not run.
func finishJob(t *testing.T, c client.Client, ns, name string, ok bool) {
	t.Helper()
	var job batchv1.Job
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &job); err != nil {
		t.Fatal(err)
	}
	now := metav1.NewTime(time.Now())
	job.Status.StartTime = &now
	if ok {
		job.Status.Succeeded = 1
		job.Status.CompletionTime = &now
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
	} else {
		job.Status.Failed = 2
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", LastTransitionTime: now},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit", LastTransitionTime: now},
		}
	}
	if err := c.Status().Update(context.Background(), &job); err != nil {
		t.Fatal(err)
	}
}

func condition(t *testing.T, c client.Client, ns, name, typ string) *metav1.Condition {
	t.Helper()
	var fn v1alpha1.Function
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &fn); err != nil {
		t.Fatal(err)
	}
	return meta.FindStatusCondition(fn.Status.Conditions, typ)
}

func ksvcImage(t *testing.T, c client.Client, ns, name string) string {
	t.Helper()
	ksvc := &unstructured.Unstructured{}
	ksvc.SetGroupVersionKind(KnativeService)
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, ksvc); err != nil {
		return ""
	}
	cs, _, _ := unstructured.NestedSlice(ksvc.Object, "spec", "template", "spec", "containers")
	img, _ := cs[0].(map[string]any)["image"].(string)
	return img
}

func TestBuildFromSource(t *testing.T) {
	c := setup(t, &Builder{
		Registry: "kind-registry:5000/functions", Insecure: true,
		BuilderImage: DefaultBuilderImage, FetchImage: DefaultFetchImage,
		Digest: func(context.Context, client.Client, *batchv1.Job) (string, error) { return testDigest, nil },
	})
	ctx := context.Background()
	const ns = "fb-demo-dev"
	namespace(t, c, ns, map[string]string{ProjectLabel: "demo", EnvLabel: "dev", RuntimeLabel: "gvisor"})
	src := &v1alpha1.FunctionSource{
		Git: "https://github.com/ns-consult/flyerbase", Revision: "v1", GitSecretName: "github",
		Path: "examples/flyer-triage/functions/publisher",
		Env:  []v1alpha1.BuildEnv{{Name: "BP_NODE_RUN_SCRIPTS", Value: "build"}},
	}
	fn := &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "publisher", Namespace: ns}, Spec: v1alpha1.FunctionSpec{Source: src}}
	if err := c.Create(ctx, fn); err != nil {
		t.Fatal(err)
	}

	// A build Job, owned by the Function, fetching the source and running
	// the lifecycle against the registry.
	job1 := jobName("publisher", SourceKey(src))
	eventually(t, "Building", func() bool {
		cond := readyCondition(t, c, ns, "publisher")
		return cond != nil && cond.Reason == "Building"
	})
	var job batchv1.Job
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: job1}, &job); err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if pod.RuntimeClassName == nil || *pod.RuntimeClassName != "gvisor" {
		t.Errorf("the build's runtime class is %v, want the namespace's", pod.RuntimeClassName)
	}
	fetch := strings.Join(pod.InitContainers[0].Command, " ")
	build := strings.Join(pod.Containers[0].Command, " ")
	for _, want := range []string{"git clone", "/platform/env/BP_NODE_RUN_SCRIPTS", "GIT_USERNAME"} {
		if !strings.Contains(fetch, want) {
			t.Errorf("fetch script lacks %q:\n%s", want, fetch)
		}
	}
	if e := pod.Containers[0].Env; len(e) < 2 || e[1].Name != "CNB_INSECURE_REGISTRIES" || e[1].Value != "kind-registry:5000" {
		t.Errorf("build env %+v", e)
	}
	for _, want := range []string{"/cnb/lifecycle/creator",
		"kind-registry:5000/functions/fb-demo-dev-publisher:" + SourceKey(src), "/dev/termination-log"} {
		if !strings.Contains(build, want) {
			t.Errorf("build command lacks %q: %s", want, build)
		}
	}
	envs := map[string]corev1.EnvVar{}
	for _, e := range pod.InitContainers[0].Env {
		envs[e.Name] = e
	}
	if envs["SOURCE_PATH"].Value != "/examples/flyer-triage/functions/publisher" || envs["GIT_PASSWORD"].ValueFrom.SecretKeyRef.Name != "github" {
		t.Errorf("fetch env %+v", envs)
	}
	if len(job.OwnerReferences) != 1 || ksvcImage(t, c, ns, "publisher") != "" {
		t.Fatalf("owner %v, or a Service before the build finished", job.OwnerReferences)
	}

	// The build finishes: the Service runs the image pinned by digest.
	finishJob(t, c, ns, job1, true)
	want := "kind-registry:5000/functions/fb-demo-dev-publisher@" + testDigest
	eventually(t, "Service with the built image", func() bool { return ksvcImage(t, c, ns, "publisher") == want })
	// The Service is applied before the status update lands, so wait for it.
	eventually(t, "Built", func() bool {
		cond := condition(t, c, ns, "publisher", "Built")
		return cond != nil && cond.Status == metav1.ConditionTrue
	})
	knativeIsReady(t, c, ns, "publisher")
	eventually(t, "Ready", func() bool { return readyCondition(t, c, ns, "publisher").Status == metav1.ConditionTrue })

	// A new revision builds again; a failed build keeps the last image serving.
	_ = c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "publisher"}, fn)
	fn.Spec.Source.Revision = "v2"
	if err := c.Update(ctx, fn); err != nil {
		t.Fatal(err)
	}
	job2 := jobName("publisher", SourceKey(fn.Spec.Source))
	eventually(t, "second build", func() bool {
		cond := condition(t, c, ns, "publisher", "Built")
		return cond != nil && cond.Reason == "Building" && strings.Contains(cond.Message, job2)
	})
	finishJob(t, c, ns, job2, false)
	eventually(t, "BuildFailed", func() bool {
		cond := condition(t, c, ns, "publisher", "Built")
		return cond != nil && cond.Reason == "BuildFailed"
	})
	if got := ksvcImage(t, c, ns, "publisher"); got != want {
		t.Fatalf("image after a failed build %q", got)
	}
	if cond := readyCondition(t, c, ns, "publisher"); cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready after a failed build %+v", cond)
	}
}

func TestOneBuildForACodebase(t *testing.T) {
	c := setup(t, &Builder{
		Registry: "kind-registry:5000/functions", BuilderImage: DefaultBuilderImage, FetchImage: DefaultFetchImage,
		Digest: func(context.Context, client.Client, *batchv1.Job) (string, error) { return testDigest, nil },
	})
	ctx := context.Background()
	const ns = "fb-codebase-dev"
	namespace(t, c, ns, map[string]string{ProjectLabel: "codebase", EnvLabel: "dev"})
	src := v1alpha1.FunctionSource{Git: "https://github.com/acme/shop", Revision: "3f2c1e0", Codebase: "shop",
		Env: []v1alpha1.BuildEnv{{Name: "BP_NODE_PROJECT_PATH", Value: "functions"}}}
	deploy := func(name string, src v1alpha1.FunctionSource) {
		t.Helper()
		if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: v1alpha1.FunctionSpec{
			Source: &src, Command: []string{"/cnb/lifecycle/launcher"}, Args: []string{"node", "run.js", name}}}); err != nil {
			t.Fatal(err)
		}
	}
	builds := func() []batchv1.Job {
		t.Helper()
		var jobs batchv1.JobList
		if err := c.List(ctx, &jobs, client.InNamespace(ns)); err != nil {
			t.Fatal(err)
		}
		return jobs.Items
	}
	names := []string{"place-order", "send-mail", "clean-up"}
	for _, n := range names {
		deploy(n, src)
	}
	job := jobName("shop", SourceKey(&src))
	for _, n := range names {
		eventually(t, n+" waits for the build", func() bool {
			cond := condition(t, c, ns, n, "Built")
			return cond != nil && cond.Reason == "Building" && strings.Contains(cond.Message, job)
		})
	}
	all := builds()
	if len(all) != 1 || all[0].Name != job {
		t.Fatalf("%d builds for one codebase: %+v", len(all), all)
	}
	// It goes on when the function that started it is deleted.
	if len(all[0].OwnerReferences) != 0 || all[0].Labels[BuildLabel] != "shop" {
		t.Errorf("owner %v, labels %v", all[0].OwnerReferences, all[0].Labels)
	}
	finishJob(t, c, ns, job, true)
	want := "kind-registry:5000/functions/" + ns + "-shop@" + testDigest
	for _, n := range names {
		eventually(t, n+" runs the image", func() bool { return ksvcImage(t, c, ns, n) == want })
		eventually(t, n+" knows its build", func() bool {
			cond := condition(t, c, ns, n, "Built")
			return cond != nil && cond.Status == metav1.ConditionTrue
		})
	}
	ksvc := &unstructured.Unstructured{}
	ksvc.SetGroupVersionKind(KnativeService)
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "send-mail"}, ksvc); err != nil {
		t.Fatal(err)
	}
	cs, _, _ := unstructured.NestedSlice(ksvc.Object, "spec", "template", "spec", "containers")
	if got := fmt.Sprint(cs[0].(map[string]any)["command"], cs[0].(map[string]any)["args"]); got != "[/cnb/lifecycle/launcher] [node run.js send-mail]" {
		t.Errorf("command and args %s", got)
	}

	// One that joins when the Job is long gone takes the image that is there.
	if err := c.Delete(ctx, &all[0], client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the Job is gone", func() bool { return len(builds()) == 0 })
	deploy("late", src)
	eventually(t, "late runs the image", func() bool { return ksvcImage(t, c, ns, "late") == want })

	// Another commit is another build, and so is a function outside the codebase.
	next, own := src, src
	next.Revision, own.Codebase = "aaaaaaa", ""
	deploy("next", next)
	deploy("own", own)
	eventually(t, "two more builds", func() bool { return len(builds()) == 2 })
	for _, j := range builds() {
		if j.Name != jobName("shop", SourceKey(&next)) && j.Name != jobName("own", SourceKey(&own)) {
			t.Errorf("the build %s", j.Name)
		}
	}
}
