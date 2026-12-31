package functions

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A changed service has the old revision's status until Knative has seen the change.
// Who deploys must not take that for the new one's.
func TestKnativeReadyIsOfThisGeneration(t *testing.T) {
	ksvc := func(generation, observed int64, status string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"generation": generation},
			"status": map[string]any{"observedGeneration": observed,
				"conditions": []any{map[string]any{"type": "Ready", "status": status, "reason": "R", "message": "m"}}},
		}}
	}
	if ready, _, msg := knativeReady(ksvc(2, 1, "True")); ready || msg == "m" {
		t.Errorf("before Knative has seen the change: %v %q", ready, msg)
	}
	if ready, _, _ := knativeReady(ksvc(2, 2, "True")); !ready {
		t.Error("the new revision is ready")
	}
	if ready, reason, msg := knativeReady(ksvc(2, 2, "False")); ready || reason != "R" || msg != "m" {
		t.Errorf("the new revision can't start: %v %q %q", ready, reason, msg)
	}
}
