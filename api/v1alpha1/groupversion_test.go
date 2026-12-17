package v1alpha1

import "testing"

func TestAPIVersion(t *testing.T) {
	if APIVersion != "flyerbase.dev/v1alpha1" {
		t.Fatalf("APIVersion = %q", APIVersion)
	}
}
