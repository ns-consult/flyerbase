package environments

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/functions"
)

// Network says what an environment may talk to outside its namespace.
type Network struct {
	// From are the namespaces of cluster services that may connect to an
	// environment's pods: the gateway, Knative, the Postgres operator,
	// monitoring.
	From []string
	// FunctionsTo are the namespaces a function may connect to: NATS for
	// agents, sign-in, traces. Not Knative's: its gateway would forward a
	// request to any environment's functions.
	FunctionsTo []string
	// NotInternet are the address ranges a function may not reach as "the
	// internet": the cluster's own, and the cloud's metadata server.
	NotInternet []string
	// MetadataServer are the addresses, as IP:PORT, where the cloud's metadata
	// server gives a pod its service account's credentials. Only functions
	// with spec.cloudIdentity reach them. Empty means that none does: a
	// metadata server that knows no service accounts gives out the node's
	// credentials.
	MetadataServer []netip.AddrPort
}

// ParseMetadataServer reads such addresses, separated by commas.
func ParseMetadataServer(s string) ([]netip.AddrPort, error) {
	var out []netip.AddrPort
	for a := range strings.SplitSeq(s, ",") {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		p, err := netip.ParseAddrPort(a)
		if err != nil || !p.Addr().IsLinkLocalUnicast() || p.Port() == 0 {
			return nil, fmt.Errorf("%q isn't the IP:PORT of a metadata server, such as 169.254.169.254:80", a)
		}
		out = append(out, p)
	}
	return out, nil
}

// DefaultNetwork fits deploy/argocd on a cluster with private addresses.
func DefaultNetwork() Network {
	return Network{
		From: []string{"envoy-gateway-system", "knative-serving", "kourier-system", "cnpg-system",
			"observability", "flyerbase-system", "rollouts"},
		FunctionsTo: []string{"nats", "identity", "observability"},
		NotInternet: []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"},
	}
}

func inNamespaces(names []string) networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpIn, Values: names,
		}},
	}}
}

// networkPolicies are the environment's policies by name. NetworkPolicies
// only ever add up: another policy in the namespace can allow more, so the
// env chart leaves its own agents policy out on a shared cluster.
func networkPolicies(n Network) map[string]networkingv1.NetworkPolicySpec {
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := intstr.FromInt32(53)
	sameNamespace := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	// User code: functions, and the builds that run their install scripts.
	userCode := func(label string) metav1.LabelSelector {
		return metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: label, Operator: metav1.LabelSelectorOpExists,
		}}}
	}
	// Wherever the cluster runs it: a node's cache or the cloud's resolver
	// is in no namespace.
	resolve := networkingv1.NetworkPolicyEgressRule{
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
	}
	internet := networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{
		IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: n.NotInternet},
	}}}
	egress := []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}
	// An app's functions are code of people whom the operator doesn't know. They
	// reach the two services of their own app that check every caller, and web
	// servers: no mail, and no name server but the cluster's, whose addresses are
	// among those that aren't the internet.
	resolver, web := networkingv1.NetworkPolicyEgressRule{Ports: resolve.Ports}, networkingv1.NetworkPolicyEgressRule{To: internet.To}
	for _, cidr := range n.NotInternet {
		resolver.To = append(resolver.To, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	// Cilium, and so GKE's Dataplane V2, matches no pod by its address, and there the
	// name server is a pod: the cluster's, or the cache on each node.
	resolver.To = append(resolver.To, networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: metav1.NamespaceSystem}},
		PodSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: "k8s-app", Operator: metav1.LabelSelectorOpIn, Values: []string{"kube-dns", "node-local-dns"},
		}}},
	})
	for _, port := range []int32{80, 443} {
		web.Ports = append(web.Ports, networkingv1.NetworkPolicyPort{Protocol: &tcp, Port: ptr.To(intstr.FromInt32(port))})
	}
	own := networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: "app.kubernetes.io/name", Operator: metav1.LabelSelectorOpIn, Values: []string{"flyerbase-auth", "flyerbase-data"},
		}}}}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: ptr.To(intstr.FromInt32(8080))}},
	}
	var metadata []networkingv1.NetworkPolicyEgressRule
	for _, a := range n.MetadataServer {
		port := intstr.FromInt32(int32(a.Port()))
		metadata = append(metadata, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: netip.PrefixFrom(a.Addr(), a.Addr().BitLen()).String()}}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},
		})
	}
	return map[string]networkingv1.NetworkPolicySpec{
		// Every pod: connections only from its own namespace and the
		// cluster's services, never from another environment.
		"flyerbase-environment": {
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{sameNamespace, inNamespaces(n.From)}}},
		},
		"flyerbase-functions": {
			PodSelector: userCode(functions.FunctionLabel),
			PolicyTypes: egress,
			Egress: []networkingv1.NetworkPolicyEgressRule{resolve, internet,
				{To: []networkingv1.NetworkPolicyPeer{sameNamespace, inNamespaces(n.FunctionsTo)}}},
		},
		appFunctionsPolicy: {
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{AppFunctionsLabel: "true"}},
			PolicyTypes: egress,
			Egress:      []networkingv1.NetworkPolicyEgressRule{resolver, web, own},
		},
		// Runs of jobs are user code that calls what a function calls.
		"flyerbase-jobs": {
			PodSelector: userCode(functions.JobLabel),
			PolicyTypes: egress,
			Egress: []networkingv1.NetworkPolicyEgressRule{resolve, internet,
				{To: []networkingv1.NetworkPolicyPeer{sameNamespace, inNamespaces(n.FunctionsTo)}}},
		},
		"flyerbase-builds": {
			PodSelector: userCode(functions.BuildLabel),
			PolicyTypes: egress,
			Egress:      []networkingv1.NetworkPolicyEgressRule{resolve, internet, {To: []networkingv1.NetworkPolicyPeer{sameNamespace}}},
		},
		// Functions with spec.cloudIdentity. It is there without a metadata
		// server too, and allows nothing then.
		"flyerbase-cloud-identity": {
			PodSelector: metav1.LabelSelector{
				MatchLabels:      map[string]string{functions.CloudIdentityLabel: "true"},
				MatchExpressions: userCode(functions.FunctionLabel).MatchExpressions,
			},
			PolicyTypes: egress,
			Egress:      metadata,
		},
	}
}

func (r *Reconciler) policies(ctx context.Context, env *v1alpha1.Environment, ns string) error {
	for name, spec := range networkPolicies(r.Network) {
		p := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, p, func() error {
			setManagedBy(p)
			p.Spec = spec
			return controllerutil.SetControllerReference(env, p, r.Scheme())
		}); err != nil {
			return err
		}
	}
	return nil
}
