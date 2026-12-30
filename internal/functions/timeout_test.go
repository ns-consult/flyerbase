package functions

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

func dur(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }

func TestRevisionTimeout(t *testing.T) {
	for name, c := range map[string]struct {
		own, delivery *metav1.Duration
		most          time.Duration
		want          int64
		refused       string
	}{
		"none":                               {},
		"nine minutes":                       {own: dur(9 * time.Minute), want: 540},
		"the maximum":                        {own: dur(10 * time.Minute), want: 600},
		"over the maximum":                   {own: dur(10*time.Minute + time.Second), refused: "timeout 10m1s is over this cluster's maximum of 10m0s"},
		"over a lower maximum":               {own: dur(3 * time.Minute), most: 2 * time.Minute, refused: "maximum of 2m0s"},
		"under a higher maximum":             {own: dur(time.Hour), most: 2 * time.Hour, want: 3600},
		"part of a second":                   {own: dur(1500 * time.Millisecond), want: 2},
		"zero":                               {own: dur(0), refused: "longer than nothing"},
		"negative":                           {own: dur(-time.Second), refused: "longer than nothing"},
		"both, the same":                     {own: dur(time.Minute), delivery: dur(60 * time.Second), want: 60},
		"both, different":                    {own: dur(time.Minute), delivery: dur(15 * time.Second), refused: "timeout is 1m0s and delivery.timeout is 15s"},
		"delivery only, as before":           {delivery: dur(15 * time.Second)},
		"delivery only, Knative's":           {delivery: dur(5 * time.Minute)},
		"delivery only, longer":              {delivery: dur(9 * time.Minute), want: 540},
		"delivery only, over the maximum":    {delivery: dur(20 * time.Minute), want: 600},
		"delivery only, the dispatcher's 30": {delivery: dur(0)},
	} {
		got, err := revisionTimeout(v1alpha1.FunctionSpec{Timeout: c.own, Delivery: v1alpha1.Delivery{Timeout: c.delivery}}, c.most)
		if c.refused != "" {
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%s: %v, want an error with %q", name, err, c.refused)
			}
		} else if err != nil || got != c.want {
			t.Errorf("%s: %d %v, want %d", name, got, err, c.want)
		}
	}
}

// One timeout reaches the revision and the dispatcher.
func TestFunctionTimeout(t *testing.T) {
	c := setup(t)
	ctx := context.Background()
	const ns = "fb-demo-dev"
	namespace(t, c, ns, map[string]string{ProjectLabel: "demo", EnvLabel: "dev"})
	create := func(name string, timeout *metav1.Duration) {
		t.Helper()
		if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: v1alpha1.FunctionSpec{Image: "img", Timeout: timeout, Trigger: &v1alpha1.FunctionTrigger{Task: &v1alpha1.TaskTrigger{}}}}); err != nil {
			t.Fatal(err)
		}
	}
	podSpec := func(name string) map[string]any {
		t.Helper()
		ksvc := &unstructured.Unstructured{}
		ksvc.SetGroupVersionKind(KnativeService)
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, ksvc); err != nil {
			t.Fatal(err)
		}
		spec, _, _ := unstructured.NestedMap(ksvc.Object, "spec", "template", "spec")
		return spec
	}
	create("export", dur(9*time.Minute))
	create("plain", nil)
	knativeIsReady(t, c, ns, "export")
	knativeIsReady(t, c, ns, "plain")
	eventually(t, "triggers", func() bool { return len(triggers(t, c, ns)) == 2 })
	ts := triggers(t, c, ns)
	if ts[0].Timeout != 9*time.Minute || ts[1].Timeout != 0 {
		t.Errorf("the dispatcher's timeouts: %s and %s, want 9m0s and its default", ts[0].Timeout, ts[1].Timeout)
	}
	// Knative also limits the wait for the first byte, to 5 minutes unless told otherwise.
	if s := podSpec("export"); s["timeoutSeconds"] != int64(540) || s["responseStartTimeoutSeconds"] != int64(540) {
		t.Errorf("revision %v %v, want 540 for both", s["timeoutSeconds"], s["responseStartTimeoutSeconds"])
	}
	// Without a timeout nothing is asked for, so there is no new revision either.
	if s := podSpec("plain"); s["timeoutSeconds"] != nil || s["responseStartTimeoutSeconds"] != nil {
		t.Errorf("revision without a timeout: %v", s)
	}

	create("too-long", dur(11*time.Minute))
	var cond *metav1.Condition
	eventually(t, "refusal", func() bool { cond = readyCondition(t, c, ns, "too-long"); return cond != nil })
	if cond.Reason != "InvalidTimeout" || !strings.Contains(cond.Message, "maximum of 10m0s") {
		t.Errorf("a timeout over the maximum: %+v", cond)
	}
}
