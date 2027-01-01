package functions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/remount"
)

// setup starts an API server (envtest) with the Function CRD and a stand-in
// Knative Service CRD, and runs the controller against it. It needs
// KUBEBUILDER_ASSETS; see docs/functions.md.
func setup(t *testing.T, builder ...*Builder) client.Client {
	t.Helper()
	return setupWith(t, nil, builder...)
}

// setupWith is setup in a cluster that has more CRDs.
func setupWith(t *testing.T, crds []string, builder ...*Builder) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     append([]string{filepath.Join("..", "..", "deploy", "crds"), "testdata"}, crds...),
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"},
		// Each test starts its own manager in the same process.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: mgr.GetClient()}
	if len(builder) > 0 {
		r.Builder = builder[0]
	}
	if err := r.SetupWithManager(mgr); err != nil {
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
	return c
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func namespace(t *testing.T, c client.Client, name string, labels map[string]string) {
	t.Helper()
	if err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}); err != nil {
		t.Fatal(err)
	}
}

// knativeIsReady plays Knative: it marks the Service ready at an address.
func knativeIsReady(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	ksvc := &unstructured.Unstructured{}
	ksvc.SetGroupVersionKind(KnativeService)
	eventually(t, "Knative Service", func() bool {
		return c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, ksvc) == nil
	})
	ksvc.Object["status"] = map[string]any{
		"address":                 map[string]any{"url": "http://" + name + "." + ns + ".svc.cluster.local"},
		"latestReadyRevisionName": name + "-00001",
		"conditions":              []any{map[string]any{"type": "Ready", "status": "True"}},
	}
	if err := c.Status().Update(context.Background(), ksvc); err != nil {
		t.Fatal(err)
	}
}

func triggers(t *testing.T, c client.Client, ns string) []dispatch.Trigger {
	t.Helper()
	var cm corev1.ConfigMap
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: TriggersConfigMap}, &cm); err != nil {
		return nil
	}
	ts, err := dispatch.ParseConfig([]byte(cm.Data[TriggersKey]))
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func readyCondition(t *testing.T, c client.Client, ns, name string) *metav1.Condition {
	t.Helper()
	var fn v1alpha1.Function
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &fn); err != nil {
		t.Fatal(err)
	}
	return meta.FindStatusCondition(fn.Status.Conditions, "Ready")
}

func TestFunctionLifecycle(t *testing.T) {
	c := setup(t)
	ctx := context.Background()
	ns := "fb-demo-dev"
	namespace(t, c, ns, map[string]string{ProjectLabel: "demo", EnvLabel: "dev", RuntimeLabel: "gvisor"})

	fn := &v1alpha1.Function{
		ObjectMeta: metav1.ObjectMeta{Name: "publisher", Namespace: ns},
		Spec: v1alpha1.FunctionSpec{
			Image:    "ghcr.io/ns-consult/publisher@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Env:      []corev1.EnvVar{{Name: "SITE", Value: "flyer-base.com"}, {Name: "FLYERBASE_PROJECT", Value: "spoofed"}, {Name: "FLYERBASE_DATA_URL", Value: "http://data"}},
			Args:     []string{"-agent", "/agents/checker/agent.yaml"},
			Scaling:  v1alpha1.Scaling{MinScale: ptr.To[int32](1), Concurrency: ptr.To[int64](10)},
			Trigger:  &v1alpha1.FunctionTrigger{Document: &v1alpha1.DocumentTrigger{Path: "events/{id}", On: []v1alpha1.DocumentOp{"updated"}}},
			Delivery: v1alpha1.Delivery{Ordered: true, Timeout: &metav1.Duration{Duration: 15 * time.Second}},
		},
	}
	if err := c.Create(ctx, fn); err != nil {
		t.Fatal(err)
	}

	// The Knative Service is created, owned by the Function, cluster-local.
	ksvc := &unstructured.Unstructured{}
	ksvc.SetGroupVersionKind(KnativeService)
	eventually(t, "Knative Service", func() bool { return c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "publisher"}, ksvc) == nil })
	if ksvc.GetLabels()["networking.knative.dev/visibility"] != "cluster-local" || len(ksvc.GetOwnerReferences()) != 1 {
		t.Fatalf("ksvc metadata: %v %v", ksvc.GetLabels(), ksvc.GetOwnerReferences())
	}
	containers, _, _ := unstructured.NestedSlice(ksvc.Object, "spec", "template", "spec", "containers")
	raw, _ := json.Marshal(containers)
	var cs []corev1.Container
	_ = json.Unmarshal(raw, &cs)
	envs := map[string]string{}
	for _, e := range cs[0].Env {
		envs[e.Name] = e.Value
	}
	if cs[0].Image != fn.Spec.Image || envs["FLYERBASE_PROJECT"] != "demo" || envs["FLYERBASE_FUNCTION"] != "publisher" || envs["SITE"] != "flyer-base.com" || envs["FLYERBASE_DATA_URL"] != "http://data" ||
		strings.Join(cs[0].Args, " ") != "-agent /agents/checker/agent.yaml" {
		t.Fatalf("container %+v", cs[0])
	}
	if rc, _, _ := unstructured.NestedString(ksvc.Object, "spec", "template", "spec", "runtimeClassName"); rc != "gvisor" {
		t.Errorf("runtimeClassName %q, want the namespace's", rc)
	}
	// A projected token for the Auth API, where FLYERBASE_SA_TOKEN_FILE says.
	vols, _, _ := unstructured.NestedSlice(ksvc.Object, "spec", "template", "spec", "volumes")
	raw, _ = json.Marshal(vols)
	var vs []corev1.Volume
	_ = json.Unmarshal(raw, &vs)
	if len(vs) != 1 || vs[0].Projected == nil || vs[0].Projected.Sources[0].ServiceAccountToken.Audience != TokenAudience ||
		len(cs[0].VolumeMounts) != 1 || cs[0].VolumeMounts[0].MountPath+"/token" != envs["FLYERBASE_SA_TOKEN_FILE"] {
		t.Fatalf("token volume %+v mounts %+v env %q", vs, cs[0].VolumeMounts, envs["FLYERBASE_SA_TOKEN_FILE"])
	}
	if minScale, _, _ := unstructured.NestedString(ksvc.Object, "spec", "template", "metadata", "annotations", "autoscaling.knative.dev/min-scale"); minScale != "1" {
		t.Fatalf("min-scale %q", minScale)
	}
	// A new value of a secret starts it again, with a revision of its own.
	before := client.MergeFrom(fn.DeepCopy())
	metav1.SetMetaDataAnnotation(&fn.ObjectMeta, SecretsAnnotation, "2027-01-01T10:00:00Z")
	if err := c.Patch(ctx, fn, before); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a revision for the new value", func() bool {
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "publisher"}, ksvc); err != nil {
			return false
		}
		at, _, _ := unstructured.NestedString(ksvc.Object, "spec", "template", "metadata", "annotations", SecretsAnnotation)
		return at == "2027-01-01T10:00:00Z"
	})

	// A dispatcher's pod is told of each change of its triggers.
	dispatcher := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dispatcher-1", Namespace: ns, Labels: map[string]string{"app.kubernetes.io/name": dispatcherApp}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "dispatcher", Image: "dispatcher"}}}}
	if err := c.Create(ctx, dispatcher); err != nil {
		t.Fatal(err)
	}
	told := func() bool {
		var cm corev1.ConfigMap
		if c.Get(ctx, client.ObjectKey{Namespace: ns, Name: TriggersConfigMap}, &cm) != nil || c.Get(ctx, client.ObjectKeyFromObject(dispatcher), dispatcher) != nil {
			return false
		}
		return dispatcher.Annotations[remount.Annotation] == cm.ResourceVersion
	}

	// Not ready until Knative is; no trigger for the dispatcher yet.
	eventually(t, "not-ready condition", func() bool {
		cond := readyCondition(t, c, ns, "publisher")
		return cond != nil && cond.Status == metav1.ConditionFalse
	})
	if ts := triggers(t, c, ns); len(ts) != 0 {
		t.Fatalf("trigger before ready: %+v", ts)
	}

	knativeIsReady(t, c, ns, "publisher")
	eventually(t, "trigger", func() bool { return len(triggers(t, c, ns)) == 1 })
	eventually(t, "the dispatcher told of a trigger", told)
	tr := triggers(t, c, ns)[0]
	// Delivery starts when the trigger was declared, not when the
	// dispatcher reads its config, so early writes reach the function.
	if tr.StartAt.IsZero() || time.Since(tr.StartAt) > time.Minute {
		t.Fatalf("trigger start %v", tr.StartAt)
	}
	if tr.Name != "fn-publisher" || tr.Stream != "FB_DEMO_DEV_DB_DEFAULT" || tr.Filter != "fb.demo.dev.db.default.doc.events.*" ||
		tr.URL != "http://publisher.fb-demo-dev.svc.cluster.local" || !tr.Ordered || tr.Timeout != 15*time.Second ||
		len(tr.Types) != 1 || tr.Types[0] != event.DocumentUpdated {
		t.Fatalf("trigger %+v", tr)
	}
	if cond := readyCondition(t, c, ns, "publisher"); cond.Status != metav1.ConditionTrue {
		t.Fatalf("condition %+v", cond)
	}

	// Changing the trigger recompiles it.
	if err := c.Get(ctx, client.ObjectKeyFromObject(fn), fn); err != nil {
		t.Fatal(err)
	}
	fn.Spec.Trigger = &v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "uploads", Prefix: "users"}}
	if err := c.Update(ctx, fn); err != nil {
		t.Fatal(err)
	}
	eventually(t, "storage trigger", func() bool {
		ts := triggers(t, c, ns)
		return len(ts) == 1 && ts[0].Filter == "fb.demo.dev.bucket.uploads.obj.users.>"
	})

	// Deleting the Function removes its trigger.
	if err := c.Delete(ctx, fn); err != nil {
		t.Fatal(err)
	}
	eventually(t, "trigger removed", func() bool { return len(triggers(t, c, ns)) == 0 })
	eventually(t, "the dispatcher told that it is gone", told)
}

func TestNotReadyReasons(t *testing.T) {
	c := setup(t)
	ctx := context.Background()
	namespace(t, c, "plain", nil)
	namespace(t, c, "fb-demo-dev", map[string]string{ProjectLabel: "demo", EnvLabel: "dev"})

	create := func(ns, name string, spec v1alpha1.FunctionSpec) {
		t.Helper()
		if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec}); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(ns, name, reason string) {
		t.Helper()
		eventually(t, name+" "+reason, func() bool {
			cond := readyCondition(t, c, ns, name)
			return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == reason
		})
	}
	create("plain", "orphan", v1alpha1.FunctionSpec{Image: "img"})
	create("fb-demo-dev", "from-source", v1alpha1.FunctionSpec{Source: &v1alpha1.FunctionSource{Git: "https://github.com/ns-consult/flyerbase"}})
	create("fb-demo-dev", "bad-bucket", v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "Bad_Bucket"}}})
	expect("plain", "orphan", "NoProject")
	// No registry configured: source is refused.
	expect("fb-demo-dev", "from-source", "BuildFailed")
	expect("fb-demo-dev", "bad-bucket", "InvalidTrigger")

	// Labeling the namespace later is picked up.
	var plain corev1.Namespace
	_ = c.Get(ctx, client.ObjectKey{Name: "plain"}, &plain)
	plain.Labels = map[string]string{ProjectLabel: "demo", EnvLabel: "qa"}
	if err := c.Update(ctx, &plain); err != nil {
		t.Fatal(err)
	}
	expect("plain", "orphan", "ServiceNotReady")

	// The API server enforces the one-of rules.
	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "both", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Source: &v1alpha1.FunctionSource{Git: "x"}}}); err == nil {
		t.Fatal("image and source both accepted")
	}
	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "two-triggers", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{
			Document: &v1alpha1.DocumentTrigger{Path: "a/{id}"}, Storage: &v1alpha1.StorageTrigger{Bucket: "b"}}}}); err == nil {
		t.Fatal("two triggers accepted")
	}
	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "storage-event", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{
			Storage: &v1alpha1.StorageTrigger{Bucket: "b", On: []v1alpha1.ObjectOp{"created"}}}}}); err == nil {
		t.Fatal("an unknown storage event accepted")
	}
	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "schedule-and-storage", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{
			Schedule: &v1alpha1.ScheduleTrigger{Cron: "@daily"}, Storage: &v1alpha1.StorageTrigger{Bucket: "b"}}}}); err == nil {
		t.Fatal("a schedule and a storage trigger accepted")
	}
	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "cron-and-every", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{
			Schedule: &v1alpha1.ScheduleTrigger{Cron: "@daily", Every: "1m"}}}}); err == nil {
		t.Fatal("cron and every both accepted")
	}
	create("fb-demo-dev", "too-often", v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{
		Schedule: &v1alpha1.ScheduleTrigger{Every: "10ms"}}})
	expect("fb-demo-dev", "too-often", "InvalidTrigger")

	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "task-and-schedule", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{
			Task: &v1alpha1.TaskTrigger{}, Schedule: &v1alpha1.ScheduleTrigger{Cron: "@daily"}}}}); err == nil {
		t.Fatal("a task and a schedule trigger accepted")
	}
	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "bad-queue", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{
			Task: &v1alpha1.TaskTrigger{Queue: "Bad.Queue"}}}}); err == nil {
		t.Fatal("a bad queue name accepted")
	}
	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "bad-rate", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Delivery: v1alpha1.Delivery{RateLimit: "fast"}}}); err == nil {
		t.Fatal("rateLimit fast accepted")
	}
	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "config-and-task", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{
			Config: &v1alpha1.ConfigTrigger{}, Task: &v1alpha1.TaskTrigger{}}}}); err == nil {
		t.Fatal("a config and a task trigger accepted")
	}
	if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "bad-set", Namespace: "plain"},
		Spec: v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{
			Config: &v1alpha1.ConfigTrigger{Set: "Web!"}}}}); err == nil {
		t.Fatal("a bad set name accepted")
	}
	// A Function name with a dot is a valid object name but not a queue name.
	create("fb-demo-dev", "resize.v2", v1alpha1.FunctionSpec{Image: "img", Trigger: &v1alpha1.FunctionTrigger{Task: &v1alpha1.TaskTrigger{}}})
	expect("fb-demo-dev", "resize.v2", "InvalidTrigger")
	create("fb-demo-dev", "zero-rate", v1alpha1.FunctionSpec{Image: "img", Delivery: v1alpha1.Delivery{RateLimit: "0/s"},
		Trigger: &v1alpha1.FunctionTrigger{Task: &v1alpha1.TaskTrigger{}}})
	expect("fb-demo-dev", "zero-rate", "InvalidTrigger")

	// Declared reads must match the event schemas.
	create("fb-demo-dev", "bad-reads", v1alpha1.FunctionSpec{Image: "img", Reads: []v1alpha1.EventRead{
		{Type: "object.v1.finalized", Fields: []string{"bucket", "owner"}}}})
	expect("fb-demo-dev", "bad-reads", "InvalidReads")
	eventually(t, "bad-reads ReadsValid false", func() bool {
		var f v1alpha1.Function
		_ = c.Get(ctx, client.ObjectKey{Namespace: "fb-demo-dev", Name: "bad-reads"}, &f)
		cond := meta.FindStatusCondition(f.Status.Conditions, "ReadsValid")
		return cond != nil && cond.Status == metav1.ConditionFalse && strings.Contains(cond.Message, "no field owner")
	})
	create("fb-demo-dev", "good-reads", v1alpha1.FunctionSpec{Image: "img", Reads: []v1alpha1.EventRead{
		{Type: "object.v1.finalized", Fields: []string{"bucket", "name"}}}})
	expect("fb-demo-dev", "good-reads", "ServiceNotReady")
}
