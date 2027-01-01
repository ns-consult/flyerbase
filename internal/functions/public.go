package functions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

const (
	// EdgeConfigMap says how the namespace's environment is reached from the
	// outside, under EdgeKey. The chart writes it when edge.enabled is set.
	EdgeConfigMap = "flyerbase-edge"
	// EdgeKey is the one key of EdgeConfigMap.
	EdgeKey = "edge.yaml"
	// PublicPath is where the edge serves public Functions, each under its
	// name.
	PublicPath = "/functions/"
	// tokenLabel on a route has the edge's token policy (api-jwt) check it.
	tokenLabel = "flyerbase.dev/edge-token"
	// edgeGrace is how much later than the function's own timeout the edge
	// gives up, so that the caller gets the function's answer.
	edgeGrace = 5 * time.Second
)

// What a public Function's route is made of.
var (
	httpRoute     = schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"}
	edgeBackend   = schema.GroupVersionKind{Group: "gateway.envoyproxy.io", Version: "v1alpha1", Kind: "Backend"}
	trafficPolicy = schema.GroupVersionKind{Group: "gateway.envoyproxy.io", Version: "v1alpha1", Kind: "BackendTrafficPolicy"}
)

// edgeConfig is the content of EdgeConfigMap.
type edgeConfig struct {
	// URL is the public address of the environment's APIs.
	URL string `json:"url"`
	// ParentRef is the Gateway or ListenerSet that routes attach to.
	ParentRef map[string]any `json:"parentRef"`
	// Limits are those of a Function that doesn't set its own.
	Limits edgeLimits `json:"limits"`
}

// edgeLimits are requests per second for each Envoy replica (docs/edge.md).
type edgeLimits struct {
	Caller  int64 `json:"caller"`
	Address int64 `json:"address"`
	Callers int64 `json:"callers"`
	Guests  int64 `json:"guests"`
}

// parseEdge reads and checks EdgeKey.
func parseEdge(raw string) (*edgeConfig, error) {
	var e edgeConfig
	if err := yaml.UnmarshalStrict([]byte(raw), &e); err != nil {
		return nil, err
	}
	if u, err := url.Parse(e.URL); err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("url %q is not an address such as https://api.example.com", e.URL)
	}
	if len(e.ParentRef) == 0 {
		return nil, errors.New("parentRef is missing")
	}
	if l := e.Limits; min(l.Caller, l.Address, l.Callers, l.Guests) < 1 {
		return nil, errors.New("limits needs caller, address, callers and guests, each at least 1")
	}
	return &e, nil
}

func isPublic(fn *v1alpha1.Function) bool { return fn.Spec.HTTP != nil && fn.Spec.HTTP.Public }

// syncPublic gives a public Function its route at the edge, and takes it from
// one that isn't public. It doesn't touch the Ready condition: a Function
// whose route is missing still serves the cluster.
func (r *Reconciler) syncPublic(ctx context.Context, fn *v1alpha1.Function, st *v1alpha1.FunctionStatus) error {
	if !isPublic(fn) {
		st.PublicURL = ""
		meta.RemoveStatusCondition(&st.Conditions, "Public")
		return r.withdraw(ctx, fn)
	}
	not := func(reason, msg string) {
		st.PublicURL = ""
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: "Public", Status: metav1.ConditionFalse,
			Reason: reason, Message: msg, ObservedGeneration: fn.Generation})
	}
	if !r.edge {
		not("NoEdge", "this cluster has no Envoy Gateway, or got it after the Function controller started")
		return nil
	}
	var cm corev1.ConfigMap
	switch err := r.Get(ctx, client.ObjectKey{Namespace: fn.Namespace, Name: EdgeConfigMap}, &cm); {
	case apierrors.IsNotFound(err):
		not("NoEdge", "this environment is not served at the edge: set edge.enabled in its values")
		return r.withdraw(ctx, fn)
	case err != nil:
		return err
	}
	edge, err := parseEdge(cm.Data[EdgeKey])
	if err != nil {
		not("InvalidEdge", fmt.Sprintf("ConfigMap %s: %v", EdgeConfigMap, err))
		return nil
	}
	timeout, err := revisionTimeout(fn.Spec, r.MaxTimeout)
	if err != nil {
		// Ready says so. The running revision keeps the route that it has.
		return nil
	}
	if st.URL == "" {
		not("ServiceNotReady", "the function has no address in the cluster yet")
		return nil
	}
	holder, err := r.holderOfName(ctx, fn)
	if err != nil {
		return err
	}
	name := callersName(fn)
	if holder != "" {
		name = fn.Name
	}
	objs, err := publicObjects(fn, name, st.URL, edge, time.Duration(timeout)*time.Second)
	if err != nil {
		not("NoRoute", err.Error())
		return nil
	}
	for _, o := range objs {
		if err := controllerutil.SetControllerReference(fn, o, r.Scheme()); err != nil {
			return err
		}
		//nolint:staticcheck // As in applyService.
		if err := r.Patch(ctx, o, client.Apply, client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
			not("RouteFailed", err.Error())
			return err
		}
	}
	for _, o := range objs {
		if ok, reason, msg := accepted(o); !ok {
			not(reason, msg)
			return nil
		}
	}
	if holder != "" {
		not("NameTaken", fmt.Sprintf("the function %s has the name %s already; this one is served at %s only",
			holder, fn.Spec.HTTP.Name, edge.URL+PublicPath+fn.Name))
		st.PublicURL = edge.URL + PublicPath + fn.Name
		return nil
	}
	st.PublicURL = edge.URL + PublicPath + name
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: "Public", Status: metav1.ConditionTrue,
		Reason: "Public", Message: "anyone can call " + st.PublicURL, ObservedGeneration: fn.Generation})
	return nil
}

func publicName(fn *v1alpha1.Function) string { return "function-" + fn.Name }

// callersName is the last part of a public Function's address.
func callersName(fn *v1alpha1.Function) string {
	if isPublic(fn) && fn.Spec.HTTP.Name != "" {
		return fn.Spec.HTTP.Name
	}
	return fn.Name
}

// holderOfName is the Function of the namespace that has fn's http.name
// before it: the one that is called so itself, or else the oldest one that
// asks for it. It is empty when that is fn.
func (r *Reconciler) holderOfName(ctx context.Context, fn *v1alpha1.Function) (string, error) {
	name := callersName(fn)
	if name == fn.Name {
		return "", nil
	}
	var all v1alpha1.FunctionList
	if err := r.List(ctx, &all, client.InNamespace(fn.Namespace)); err != nil {
		return "", err
	}
	holder := fn
	for i := range all.Items {
		other := &all.Items[i]
		if other.UID == fn.UID || !isPublic(other) || !other.DeletionTimestamp.IsZero() {
			continue
		}
		if other.Name == name {
			return other.Name, nil
		}
		if callersName(other) == name && older(other, holder) {
			holder = other
		}
	}
	if holder == fn {
		return "", nil
	}
	return holder.Name, nil
}

func older(a, b *v1alpha1.Function) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// ofName are the other Functions that want the name that a changed one has or
// had, since it may be theirs now.
func (r *Reconciler) ofName(ctx context.Context, o client.Object) []ctrl.Request {
	fn, ok := o.(*v1alpha1.Function)
	if !ok || fn.Spec.HTTP == nil {
		return nil
	}
	var all v1alpha1.FunctionList
	if err := r.List(ctx, &all, client.InNamespace(fn.Namespace)); err != nil {
		return nil
	}
	var out []ctrl.Request
	for i := range all.Items {
		other := &all.Items[i]
		if name := callersName(other); other.Name != fn.Name && name != other.Name && (name == fn.Name || name == fn.Spec.HTTP.Name) {
			out = append(out, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(other)})
		}
	}
	return out
}

// publicObjects are the route of a public Function, last, and what it needs.
// address is the function's in the cluster. Knative's own Service leads there
// by name only (ExternalName), which a route can't have as its backend, so an
// Envoy Gateway Backend names the host. The route leads to it from its own name
// and from callers, the name that callers use.
func publicObjects(fn *v1alpha1.Function, callers, address string, edge *edgeConfig, timeout time.Duration) ([]*unstructured.Unstructured, error) {
	to, err := url.Parse(address)
	if err != nil || to.Hostname() == "" {
		return nil, fmt.Errorf("the function's address %q has no host", address)
	}
	if to.Scheme != "http" {
		return nil, fmt.Errorf("the edge can't reach %s: only http is supported inside the cluster", address)
	}
	public, err := url.Parse(edge.URL)
	if err != nil {
		return nil, err
	}
	if timeout == 0 {
		timeout = knativeTimeout
	}
	name := publicName(fn)
	object := func(kind schema.GroupVersionKind, spec map[string]any) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": name, "namespace": fn.Namespace,
				"labels": map[string]any{FunctionLabel: fn.Name, tokenLabel: "verified"}},
			"spec": spec,
		}}
		o.SetGroupVersionKind(kind)
		return o
	}
	limits := edge.Limits
	if l := fn.Spec.HTTP.Limits; l != nil {
		for _, x := range []struct {
			own *int32
			to  *int64
		}{{l.Caller, &limits.Caller}, {l.Address, &limits.Address}, {l.Callers, &limits.Callers}, {l.Guests, &limits.Guests}} {
			if x.own != nil {
				*x.to = int64(*x.own)
			}
		}
	}
	wait := (timeout + edgeGrace).String()
	// A rule for each name: a prefix can be replaced only where the rule has
	// one match.
	var rules []any
	for _, last := range slices.Compact([]string{callers, fn.Name}) {
		path := PublicPath + last
		rules = append(rules, map[string]any{
			"matches": []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": path}}},
			"filters": []any{
				// Knative finds the function by the host.
				map[string]any{"type": "URLRewrite", "urlRewrite": map[string]any{
					"hostname": to.Hostname(),
					"path":     map[string]any{"type": "ReplacePrefixMatch", "replacePrefixMatch": "/"},
				}},
				map[string]any{"type": "RequestHeaderModifier", "requestHeaderModifier": map[string]any{
					"remove": []any{"X-Jwt-Payload"},
					"set": []any{
						map[string]any{"name": "X-Forwarded-Host", "value": public.Host},
						map[string]any{"name": "X-Forwarded-Prefix", "value": path},
					},
				}},
			},
			"backendRefs": []any{map[string]any{"group": edgeBackend.Group, "kind": edgeBackend.Kind, "name": name, "port": int64(80)}},
		})
	}
	return []*unstructured.Unstructured{
		object(edgeBackend, map[string]any{
			"endpoints": []any{map[string]any{"fqdn": map[string]any{"hostname": to.Hostname(), "port": int64(80)}}},
		}),
		object(trafficPolicy, map[string]any{
			"targetRefs": []any{map[string]any{"group": httpRoute.Group, "kind": httpRoute.Kind, "name": name}},
			"rateLimit":  map[string]any{"type": "Local", "local": map[string]any{"rules": limitRules(limits)}},
			"timeout":    map[string]any{"http": map[string]any{"requestTimeout": wait, "streamIdleTimeout": wait}},
			// Only when the request never reached the function, so it isn't
			// called twice for one request.
			"retry": map[string]any{"numRetries": int64(2), "retryOn": map[string]any{
				"triggers": []any{"connect-failure", "refused-stream"}}},
			// Envoy gives up on such a retry with a 507 in plain text if it no
			// longer has all of a large request (the chart's edge/traffic.yaml).
			"responseOverride": []any{map[string]any{
				"match": map[string]any{
					"statusCodes":     []any{map[string]any{"type": "Value", "value": int64(http.StatusInsufficientStorage)}},
					"responseHeaders": []any{map[string]any{"name": "content-type", "value": map[string]any{"type": "Exact", "value": "text/plain"}}},
				},
				"response": map[string]any{
					"statusCode":  int64(http.StatusServiceUnavailable),
					"contentType": "application/json",
					"body":        map[string]any{"type": "Inline", "inline": `{"error":"the request reached no server, so it can be sent again"}`},
				},
			}},
		}),
		object(httpRoute, map[string]any{
			"parentRefs": []any{edge.ParentRef},
			"hostnames":  []any{public.Hostname()},
			"rules":      rules,
		}),
	}, nil
}

// limitRules are the rules that deploy/charts/flyerbase-env/edge/traffic.yaml
// has for the other routes.
func limitRules(l edgeLimits) []any {
	const caller = "x-flyerbase-caller"
	known := map[string]any{"name": caller, "type": "RegularExpression", "value": ".+"}
	guest := map[string]any{"name": caller, "type": "RegularExpression", "value": ".+", "invert": true}
	rule := func(n int64, header, cidr map[string]any) any {
		sel := map[string]any{"headers": []any{header}}
		if cidr != nil {
			sel["sourceCIDR"] = cidr
		}
		return map[string]any{"clientSelectors": []any{sel}, "limit": map[string]any{"requests": n, "unit": "Second"}}
	}
	return []any{
		rule(l.Caller, map[string]any{"name": caller, "type": "Distinct"}, nil),
		rule(l.Address, guest, map[string]any{"type": "Distinct", "value": "0.0.0.0/0"}),
		rule(l.Address, guest, map[string]any{"value": "0.0.0.0/0", "invert": true}),
		rule(l.Callers, known, nil),
		rule(l.Guests, guest, nil),
	}
}

// accepted says whether the gateway took a route or a policy as it is now. A
// Backend has nothing to say: a route that can't use it does.
func accepted(o *unstructured.Unstructured) (bool, string, string) {
	field := map[string]string{httpRoute.Kind: "parents", trafficPolicy.Kind: "ancestors"}[o.GetKind()]
	if field == "" {
		return true, "", ""
	}
	in, _, _ := unstructured.NestedSlice(o.Object, "status", field)
	took := false
	for _, p := range in {
		m, _ := p.(map[string]any)
		raw, err := json.Marshal(m["conditions"])
		if err != nil {
			continue
		}
		var conds []metav1.Condition
		_ = json.Unmarshal(raw, &conds)
		for _, c := range conds {
			if c.ObservedGeneration != o.GetGeneration() {
				continue
			}
			if c.Status != metav1.ConditionTrue && (c.Type == "Accepted" || c.Type == "ResolvedRefs") {
				return false, c.Reason, c.Message
			}
			took = took || c.Type == "Accepted"
		}
	}
	if !took {
		return false, "Pending", "waiting for the gateway to take the " + o.GetKind()
	}
	return true, "", ""
}

// withdraw removes a Function's route first, then what it used.
func (r *Reconciler) withdraw(ctx context.Context, fn *v1alpha1.Function) error {
	if !r.edge {
		return nil
	}
	for _, kind := range []schema.GroupVersionKind{httpRoute, trafficPolicy, edgeBackend} {
		o := &unstructured.Unstructured{}
		o.SetGroupVersionKind(kind)
		err := r.Get(ctx, client.ObjectKey{Namespace: fn.Namespace, Name: publicName(fn)}, o)
		if err == nil && metav1.IsControlledBy(o, fn) {
			err = r.Delete(ctx, o)
		}
		if client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// hasEdge says whether the cluster knows every kind of a public route.
func hasEdge(m meta.RESTMapper) (bool, error) {
	for _, k := range []schema.GroupVersionKind{httpRoute, trafficPolicy, edgeBackend} {
		if _, err := m.RESTMapping(k.GroupKind(), k.Version); meta.IsNoMatchError(err) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	return true, nil
}
