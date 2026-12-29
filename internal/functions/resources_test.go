package functions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// ask makes amounts of memory and CPU; "" leaves one out.
func ask(memory, cpu string) *v1alpha1.ResourceAmounts {
	out := &v1alpha1.ResourceAmounts{}
	if memory != "" {
		out.Memory = ptr.To(resource.MustParse(memory))
	}
	if cpu != "" {
		out.CPU = ptr.To(resource.MustParse(cpu))
	}
	return out
}

func TestResources(t *testing.T) {
	for _, c := range []struct {
		name string
		in   *v1alpha1.FunctionResources
		want string // as JSON, or the error
	}{
		{"nothing", nil, `{}`},
		{"empty", &v1alpha1.FunctionResources{Requests: ask("", ""), Limits: ask("", "")}, `{}`},
		{"a limit only", &v1alpha1.FunctionResources{Limits: ask("1Gi", "2")}, `{"limits":{"cpu":"2","memory":"1Gi"}}`},
		{"a memory request is the limit", &v1alpha1.FunctionResources{Requests: ask("1Gi", "500m")},
			`{"limits":{"memory":"1Gi"},"requests":{"cpu":"500m","memory":"1Gi"}}`},
		{"both", &v1alpha1.FunctionResources{Requests: ask("128Mi", ""), Limits: ask("1Gi", "")},
			`{"limits":{"memory":"1Gi"},"requests":{"memory":"128Mi"}}`},
		{"too little memory", &v1alpha1.FunctionResources{Requests: ask("2Gi", ""), Limits: ask("1Gi", "")}, "resources.requests.memory is 2Gi, more than the limit of 1Gi"},
		{"too little cpu", &v1alpha1.FunctionResources{Requests: ask("", "2"), Limits: ask("", "1")}, "resources.requests.cpu is 2, more than the limit of 1"},
		{"no memory", &v1alpha1.FunctionResources{Limits: ask("0", "")}, "resources.limits.memory must be more than 0"},
		{"negative", &v1alpha1.FunctionResources{Requests: ask("", "-1")}, "resources.requests.cpu is less than 0"},
	} {
		res, err := resources(c.in)
		got := ""
		if err != nil {
			got = err.Error()
		} else {
			b, _ := json.Marshal(amounts(res))
			got = string(b)
		}
		if got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestFunctionResources(t *testing.T) {
	c := setup(t)
	ctx := context.Background()
	ns := "fb-demo-dev"
	namespace(t, c, ns, map[string]string{ProjectLabel: "demo", EnvLabel: "dev"})
	quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "small", Namespace: ns}, Spec: corev1.ResourceQuotaSpec{
		Hard: corev1.ResourceList{corev1.ResourceLimitsMemory: resource.MustParse("4Gi"), corev1.ResourceRequestsCPU: resource.MustParse("2")}}}
	if err := c.Create(ctx, quota); err != nil {
		t.Fatal(err)
	}
	create := func(name string, res *v1alpha1.FunctionResources, minScale int32) {
		t.Helper()
		if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: v1alpha1.FunctionSpec{Image: "img", Resources: res, Scaling: v1alpha1.Scaling{MinScale: &minScale}}}); err != nil {
			t.Fatal(err)
		}
	}
	container := func(name string) (corev1.Container, bool) {
		ksvc := &unstructured.Unstructured{}
		ksvc.SetGroupVersionKind(KnativeService)
		if c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, ksvc) != nil {
			return corev1.Container{}, false
		}
		cs, _, _ := unstructured.NestedSlice(ksvc.Object, "spec", "template", "spec", "containers")
		raw, _ := json.Marshal(cs)
		var out []corev1.Container
		if json.Unmarshal(raw, &out) != nil || len(out) != 1 {
			t.Fatalf("containers %s", raw)
		}
		return out[0], true
	}
	memory := func(name, want string) {
		t.Helper()
		eventually(t, name+" with "+want, func() bool {
			got, ok := container(name)
			return ok && got.Resources.Limits.Memory().Cmp(resource.MustParse(want)) == 0
		})
	}
	refused := func(name, reason string, says ...string) {
		t.Helper()
		eventually(t, name+" "+reason, func() bool {
			cond := readyCondition(t, c, ns, name)
			return cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == reason
		})
		msg := readyCondition(t, c, ns, name).Message
		for _, s := range says {
			if !strings.Contains(msg, s) {
				t.Errorf("%s: %q doesn't say %q", name, msg, s)
			}
		}
	}

	create("parser", &v1alpha1.FunctionResources{Limits: ask("1Gi", "")}, 0)
	memory("parser", "1Gi")
	create("plain", nil, 0)
	eventually(t, "plain", func() bool { _, ok := container("plain"); return ok })
	if got, _ := container("plain"); len(got.Resources.Limits)+len(got.Resources.Requests) != 0 {
		t.Errorf("without resources: %+v", got.Resources)
	}

	// More than the quota holds, alone or with the instances that are kept warm.
	create("huge", &v1alpha1.FunctionResources{Limits: ask("5Gi", "")}, 0)
	refused("huge", "QuotaExceeded", "quota small", "5Gi memory", "4Gi of limits.memory")
	create("warm", &v1alpha1.FunctionResources{Limits: ask("2Gi", "")}, 3)
	refused("warm", "QuotaExceeded", "quota small", "3 instances")
	// The CPU limit is the request where none is set.
	create("busy", &v1alpha1.FunctionResources{Limits: ask("", "3")}, 0)
	refused("busy", "QuotaExceeded", "requests.cpu")
	create("wrong", &v1alpha1.FunctionResources{Requests: ask("2Gi", ""), Limits: ask("1Gi", "")}, 0)
	refused("wrong", "InvalidResources")
	for _, name := range []string{"huge", "warm", "busy", "wrong"} {
		if _, ok := container(name); ok {
			t.Errorf("%s has a Knative Service", name)
		}
	}

	// A change makes a new revision; one that is refused keeps the old.
	set := func(limit string) {
		t.Helper()
		eventually(t, "update of parser", func() bool {
			var fn v1alpha1.Function
			if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "parser"}, &fn); err != nil {
				t.Fatal(err)
			}
			fn.Spec.Resources.Limits = ask(limit, "")
			return c.Update(ctx, &fn) == nil
		})
	}
	set("2Gi")
	memory("parser", "2Gi")
	set("8Gi")
	refused("parser", "QuotaExceeded")
	memory("parser", "2Gi")

	// More room is noticed.
	eventually(t, "larger quota", func() bool {
		if err := c.Get(ctx, client.ObjectKeyFromObject(quota), quota); err != nil {
			t.Fatal(err)
		}
		quota.Spec.Hard[corev1.ResourceLimitsMemory] = resource.MustParse("16Gi")
		return c.Update(ctx, quota) == nil
	})
	memory("parser", "8Gi")
	memory("huge", "5Gi")
}
