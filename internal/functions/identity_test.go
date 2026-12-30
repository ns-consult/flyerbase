package functions

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// The service account and the wish for a cloud identity reach the revision's pods.
func TestFunctionIdentity(t *testing.T) {
	c := setup(t)
	ctx := context.Background()
	const ns = "fb-demo-dev"
	namespace(t, c, ns, map[string]string{ProjectLabel: "demo", EnvLabel: "dev"})
	for name, spec := range map[string]v1alpha1.FunctionSpec{
		"plain": {Image: "img"},
		"cloud": {Image: "img", ServiceAccountName: "exporter", CloudIdentity: true},
	} {
		if err := c.Create(ctx, &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec}); err != nil {
			t.Fatal(err)
		}
		knativeIsReady(t, c, ns, name)
		ksvc := &unstructured.Unstructured{}
		ksvc.SetGroupVersionKind(KnativeService)
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, ksvc); err != nil {
			t.Fatal(err)
		}
		account, _, _ := unstructured.NestedString(ksvc.Object, "spec", "template", "spec", "serviceAccountName")
		label, has, _ := unstructured.NestedString(ksvc.Object, "spec", "template", "metadata", "labels", CloudIdentityLabel)
		if account != spec.ServiceAccountName || has != spec.CloudIdentity || has && label != "true" {
			t.Errorf("%s: service account %q, label %q (there: %v)", name, account, label, has)
		}
	}
}
