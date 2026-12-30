package environments

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/ns-consult/flyerbase/internal/functions"
)

// Only functions with spec.cloudIdentity reach the metadata server, and only where the
// operator named one.
func TestCloudIdentityPolicy(t *testing.T) {
	servers, err := ParseMetadataServer("169.254.169.254:80, 169.254.169.252:988,")
	if err != nil {
		t.Fatal(err)
	}
	n := DefaultNetwork()
	n.MetadataServer = servers
	p := networkPolicies(n)["flyerbase-cloud-identity"]
	var got []string
	for _, e := range p.Egress {
		if len(e.To) != 1 || len(e.Ports) != 1 {
			t.Fatalf("rule %+v", e)
		}
		got = append(got, e.To[0].IPBlock.CIDR+" "+string(*e.Ports[0].Protocol)+" "+e.Ports[0].Port.String())
	}
	if s := strings.Join(got, ", "); s != "169.254.169.254/32 TCP 80, 169.254.169.252/32 TCP 988" {
		t.Error(s)
	}
	sel, err := metav1.LabelSelectorAsSelector(&p.PodSelector)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		labels labels.Set
		want   bool
	}{
		"opted in":     {labels.Set{functions.FunctionLabel: "f", functions.CloudIdentityLabel: "true"}, true},
		"a function":   {labels.Set{functions.FunctionLabel: "f"}, false},
		"a build":      {labels.Set{functions.BuildLabel: "f", functions.CloudIdentityLabel: "true"}, false},
		"another pod":  {labels.Set{"app": "x"}, false},
		"not the word": {labels.Set{functions.FunctionLabel: "f", functions.CloudIdentityLabel: "false"}, false},
	} {
		if sel.Matches(c.labels) != c.want {
			t.Errorf("%s: selected %v, want %v", name, !c.want, c.want)
		}
	}
	if e := networkPolicies(DefaultNetwork())["flyerbase-cloud-identity"].Egress; len(e) != 0 {
		t.Errorf("without a metadata server the policy allows %+v", e)
	}
	for _, bad := range []string{"169.254.169.254", "10.0.0.1:443", "metadata:80", "0.0.0.0:80", "169.254.169.254:0"} {
		if _, err := ParseMetadataServer(bad); err == nil {
			t.Errorf("%s is accepted", bad)
		}
	}
}
