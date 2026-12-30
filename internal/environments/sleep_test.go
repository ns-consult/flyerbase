package environments

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

func TestDecide(t *testing.T) {
	now := time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *metav1.Time { return ptr.To(metav1.NewTime(now.Add(-d))) }
	limits := v1alpha1.EnvironmentLimits{SleepAfter: &metav1.Duration{Duration: 15 * time.Minute}, AwakeHours: ptr.To(resource.MustParse("10"))}
	tests := []struct {
		name       string
		paused     bool
		lastActive time.Duration // before now
		usage      v1alpha1.EnvironmentUsage
		limits     v1alpha1.EnvironmentLimits
		reason     string
		seconds    int64
		again      time.Duration
	}{
		{name: "used just now", lastActive: time.Minute, limits: limits, reason: "InUse", again: 14 * time.Minute},
		{name: "idle", lastActive: 15 * time.Minute, limits: limits, reason: "Idle",
			usage: v1alpha1.EnvironmentUsage{Month: "2027-01", AwakeSeconds: 100, AwakeSince: ago(20 * time.Minute)}, seconds: 1300},
		{name: "idle without a limit", lastActive: 90 * time.Minute, reason: "InUse", again: 21*24*time.Hour + 12*time.Hour},
		{name: "paused", paused: true, limits: limits, reason: "Paused",
			usage: v1alpha1.EnvironmentUsage{Month: "2027-01", AwakeSince: ago(time.Minute)}, seconds: 60},
		{name: "five minutes left", limits: limits, reason: "InUse", again: 5 * time.Minute, seconds: 9 * 3600,
			usage: v1alpha1.EnvironmentUsage{Month: "2027-01", AwakeSeconds: 9 * 3600, AwakeSince: ago(55 * time.Minute)}},
		{name: "hours used", limits: limits, reason: "AwakeHoursUsed", again: 21*24*time.Hour + 12*time.Hour, seconds: 10 * 3600,
			usage: v1alpha1.EnvironmentUsage{Month: "2027-01", AwakeSeconds: 9 * 3600, AwakeSince: ago(time.Hour)}},
		{name: "a new month", limits: limits, reason: "InUse", again: 15 * time.Minute,
			usage: v1alpha1.EnvironmentUsage{Month: "2026-12", AwakeSeconds: 10 * 3600}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := environment("shop", "dev")
			env.CreationTimestamp = *ago(100 * 24 * time.Hour)
			env.Annotations = map[string]string{v1alpha1.LastActiveAnnotation: now.Add(-tt.lastActive).Format(time.RFC3339)}
			env.Spec.Paused, env.Status.Usage = tt.paused, tt.usage
			d := decide(env, tt.limits, now)
			if d.reason != tt.reason || d.awake != (tt.reason == "InUse") || d.again != tt.again {
				t.Errorf("decided %+v, want %s, again in %s", d, tt.reason, tt.again)
			}
			if u := env.Status.Usage; u.Month != "2027-01" || u.AwakeSeconds != tt.seconds {
				t.Errorf("usage = %+v, want %d s in 2027-01", u, tt.seconds)
			}
		})
	}
	// Awake over the end of the month: only the new month's part counts.
	env := environment("shop", "dev")
	env.Status.Usage = v1alpha1.EnvironmentUsage{Month: "2026-12", AwakeSeconds: 5, AwakeSince: ago(20 * 24 * time.Hour)}
	env.Spec.Paused = true
	decide(env, limits, now)
	if want := int64((9*24 + 12) * 3600); env.Status.Usage.AwakeSeconds != want {
		t.Errorf("%d s since the month began, want %d", env.Status.Usage.AwakeSeconds, want)
	}
}

func TestSleepAndWake(t *testing.T) {
	ctx := context.Background()
	c, _ := setup(t)
	for _, name := range []string{"shop", "rival"} {
		create(t, c, project(name))
		env := environment(name, "dev")
		env.Spec.Limits.SleepAfter = &metav1.Duration{Duration: 2 * time.Second}
		create(t, c, env)
		create(t, c, deployment(waitNamespace(t, c, "fb-"+name+"-dev"), "data", 2, nil))
	}
	fn := deployment("fb-shop-dev", "hello-00001", 1, map[string]string{knativeRevision: "hello-00001"})
	create(t, c, fn)
	replicas := func(ns, name string) int32 {
		var d appsv1.Deployment
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &d); err != nil {
			t.Fatal(err)
		}
		return *d.Spec.Replicas
	}
	reason := func(name string) string {
		var env v1alpha1.Environment
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &env); err != nil {
			t.Fatal(err)
		}
		if cond := meta.FindStatusCondition(env.Status.Conditions, v1alpha1.ConditionAwake); cond != nil {
			return cond.Reason
		}
		return ""
	}
	use := func(name string) {
		t.Helper()
		if err := update(c, environment(name, "dev"), func(e *v1alpha1.Environment) {
			// Used in an hour, so that it doesn't fall asleep during the test.
			metav1.SetMetaDataAnnotation(&e.ObjectMeta, v1alpha1.LastActiveAnnotation, time.Now().Add(time.Hour).Format(time.RFC3339))
		}); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "both to sleep", func() bool { return replicas("fb-shop-dev", "data") == 0 && replicas("fb-rival-dev", "data") == 0 })
	if n := replicas("fb-shop-dev", "hello-00001"); n != 1 {
		t.Errorf("a function's Deployment has %d replicas; Knative scales it", n)
	}
	if r := reason("shop-dev"); r != "Idle" {
		t.Errorf("reason = %s, want Idle", r)
	}

	// setup lets one environment be awake at a time.
	use("shop")
	eventually(t, "the shop to wake up", func() bool { return replicas("fb-shop-dev", "data") == 2 })
	use("rival")
	eventually(t, "the rival to be told to wait", func() bool { return reason("rival-dev") == "ClusterBusy" })
	if n := replicas("fb-rival-dev", "data"); n != 0 {
		t.Errorf("the rival woke up with %d replicas, although the cluster is full", n)
	}

	if err := update(c, environment("shop", "dev"), func(e *v1alpha1.Environment) { e.Spec.Paused = true }); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the pause", func() bool { return replicas("fb-shop-dev", "data") == 0 && reason("shop-dev") == "Paused" })
	eventually(t, "the rival's turn", func() bool { return replicas("fb-rival-dev", "data") == 2 })
	var d appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: "fb-rival-dev", Name: "data"}, &d); err != nil {
		t.Fatal(err)
	}
	if v, ok := d.Annotations[replicasAnnotation]; ok {
		t.Errorf("awake, and still annotated with %s replicas", v)
	}
	if env := waitReason(t, c, "shop-dev", "Ready"); env.Status.Usage.AwakeSince != nil || !strings.HasPrefix(env.Status.Usage.Month, "20") {
		t.Errorf("usage = %+v", env.Status.Usage)
	}
}

func waitNamespace(t *testing.T, c client.Client, name string) string {
	t.Helper()
	eventually(t, "the namespace "+name, func() bool {
		return c.Get(context.Background(), client.ObjectKey{Name: name}, &corev1.Namespace{}) == nil
	})
	return name
}

func deployment(ns, name string, replicas int32, labels map[string]string) *appsv1.Deployment {
	app := map[string]string{"app": name}
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels},
		Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: app},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: app},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "none"}}}}}}
}
