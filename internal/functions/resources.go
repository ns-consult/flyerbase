package functions

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// resources are what the function's container asks for. A memory request
// without a limit is the limit too: otherwise a namespace's default limit
// would apply, and a request above that is refused.
func resources(r *v1alpha1.FunctionResources) (corev1.ResourceRequirements, error) {
	var out corev1.ResourceRequirements
	if r == nil {
		return out, nil
	}
	out.Requests, out.Limits = list(r.Requests), list(r.Limits)
	if m, ok := out.Requests[corev1.ResourceMemory]; ok {
		if _, ok := out.Limits[corev1.ResourceMemory]; !ok {
			out.Limits[corev1.ResourceMemory] = m
		}
	}
	for _, name := range []corev1.ResourceName{corev1.ResourceMemory, corev1.ResourceCPU} {
		req, hasReq := out.Requests[name]
		limit, hasLimit := out.Limits[name]
		if hasReq && req.Sign() < 0 {
			return out, fmt.Errorf("resources.requests.%s is less than 0", name)
		}
		if hasLimit && limit.Sign() <= 0 {
			return out, fmt.Errorf("resources.limits.%s must be more than 0", name)
		}
		if hasReq && hasLimit && req.Cmp(limit) > 0 {
			return out, fmt.Errorf("resources.requests.%s is %s, more than the limit of %s", name, req.String(), limit.String())
		}
	}
	return out, nil
}

func list(a *v1alpha1.ResourceAmounts) corev1.ResourceList {
	out := corev1.ResourceList{}
	if a == nil {
		return out
	}
	if a.Memory != nil {
		out[corev1.ResourceMemory] = *a.Memory
	}
	if a.CPU != nil {
		out[corev1.ResourceCPU] = *a.CPU
	}
	return out
}

// amounts is r as part of an unstructured container, without what isn't set.
func amounts(r corev1.ResourceRequirements) map[string]any {
	out := map[string]any{}
	for kind, l := range map[string]corev1.ResourceList{"requests": r.Requests, "limits": r.Limits} {
		m := map[string]any{}
		for name, q := range l {
			m[string(name)] = q.String()
		}
		if len(m) > 0 {
			out[kind] = m
		}
	}
	return out
}

// overQuota names the quota that can't hold the function's instances even
// with nothing else in the namespace, or is "". Knative would retry such a
// revision without end. What else runs changes all the time, so whether there
// is room beside it is left to Kubernetes.
func (r *Reconciler) overQuota(ctx context.Context, fn *v1alpha1.Function, res corev1.ResourceRequirements) (string, error) {
	if len(res.Requests)+len(res.Limits) == 0 {
		return "", nil
	}
	var quotas corev1.ResourceQuotaList
	if err := r.List(ctx, &quotas, client.InNamespace(fn.Namespace)); err != nil {
		return "", err
	}
	slices.SortFunc(quotas.Items, func(a, b corev1.ResourceQuota) int { return cmp.Compare(a.Name, b.Name) })
	instances := int64(1)
	if s := fn.Spec.Scaling.MinScale; s != nil && *s > 1 {
		instances = int64(*s)
	}
	request := func(name corev1.ResourceName) (resource.Quantity, bool) {
		q, ok := res.Requests[name]
		if !ok { // Kubernetes takes the limit
			q, ok = res.Limits[name]
		}
		return q, ok
	}
	limit := func(name corev1.ResourceName) (resource.Quantity, bool) {
		q, ok := res.Limits[name]
		return q, ok
	}
	for _, quota := range quotas.Items {
		if quota.Spec.Scopes != nil || quota.Spec.ScopeSelector != nil {
			continue // it may not count these pods
		}
		for _, c := range []struct {
			counted corev1.ResourceName
			asks    func(corev1.ResourceName) (resource.Quantity, bool)
			name    corev1.ResourceName
		}{
			{corev1.ResourceLimitsMemory, limit, corev1.ResourceMemory},
			{corev1.ResourceRequestsMemory, request, corev1.ResourceMemory},
			{corev1.ResourceMemory, request, corev1.ResourceMemory},
			{corev1.ResourceLimitsCPU, limit, corev1.ResourceCPU},
			{corev1.ResourceRequestsCPU, request, corev1.ResourceCPU},
			{corev1.ResourceCPU, request, corev1.ResourceCPU},
		} {
			hard, counted := quota.Spec.Hard[c.counted]
			q, asked := c.asks(c.name)
			if !counted || !asked {
				continue
			}
			total := q.DeepCopy()
			total.Mul(instances)
			if total.Cmp(hard) > 0 {
				msg := fmt.Sprintf("asks for %s %s", q.String(), c.name)
				if instances > 1 {
					msg += fmt.Sprintf(" for each of %d instances", instances)
				}
				return fmt.Sprintf("%s; quota %s allows %s of %s in the namespace", msg, quota.Name, hard.String(), c.counted), nil
			}
		}
	}
	return "", nil
}

// quotaChanged passes a quota whose limits changed. Its status changes with
// every pod.
var quotaChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	old, ok1 := e.ObjectOld.(*corev1.ResourceQuota)
	now, ok2 := e.ObjectNew.(*corev1.ResourceQuota)
	return !ok1 || !ok2 || !equality.Semantic.DeepEqual(old.Spec, now.Spec)
}}
