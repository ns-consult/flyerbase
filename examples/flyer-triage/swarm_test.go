package flyertriage

import (
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// The example swarm names the demo's real agents.
func TestSwarmManifest(t *testing.T) {
	sw, err := v1alpha1.LoadSwarm("swarm.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"agents/extractor/agent.yaml", "agents/checker/agent.yaml"} {
		a, err := v1alpha1.LoadAgent(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := sw.Member(a.Metadata.Name); !ok {
			t.Errorf("agent %s is not in the swarm", a.Metadata.Name)
		}
	}
}
