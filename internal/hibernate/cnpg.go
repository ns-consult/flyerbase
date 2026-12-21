package hibernate

import (
	"context"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// CNPG declarative hibernation: the annotation asks for it, the condition
// reports it done (https://cloudnative-pg.io/docs/1.30/declarative_hibernation).
const (
	Annotation = "cnpg.io/hibernation"
	Condition  = "cnpg.io/hibernation"
)

// ClusterResource is CloudNativePG's Cluster.
var ClusterResource = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}

// CNPGCluster is a CloudNativePG Cluster. It needs get and patch on
// clusters.postgresql.cnpg.io in Namespace.
type CNPGCluster struct {
	Client    dynamic.Interface
	Namespace string
	Name      string
}

func (c CNPGCluster) get(ctx context.Context) (*unstructured.Unstructured, error) {
	u, err := c.Client.Resource(ClusterResource).Namespace(c.Namespace).Get(ctx, c.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("cluster %s/%s: %w", c.Namespace, c.Name, err)
	}
	return u, nil
}

// Hibernating reports whether the annotation asks for hibernation.
func (c CNPGCluster) Hibernating(ctx context.Context) (bool, error) {
	u, err := c.get(ctx)
	if err != nil {
		return false, err
	}
	return u.GetAnnotations()[Annotation] == "on", nil
}

// FieldManager owns the hibernation annotation once the controller has set
// it. A server-side apply that sets it too (helm upgrade turning
// hibernation off) must pass --force-conflicts to take it back.
const FieldManager = "flyerbase-hibernate"

// SetHibernating sets the annotation to on or off.
func (c CNPGCluster) SetHibernating(ctx context.Context, on bool) error {
	v := "off"
	if on {
		v = "on"
	}
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{Annotation: v}}})
	_, err := c.Client.Resource(ClusterResource).Namespace(c.Namespace).Patch(ctx, c.Name, types.MergePatchType, patch,
		metav1.PatchOptions{FieldManager: FieldManager})
	if err != nil {
		return fmt.Errorf("cluster %s/%s: %w", c.Namespace, c.Name, err)
	}
	return nil
}

// Asleep reports whether the operator has finished hibernating the Cluster:
// its pods are gone and only the volumes are left.
func (c CNPGCluster) Asleep(ctx context.Context) (bool, error) {
	u, err := c.get(ctx)
	if err != nil {
		return false, err
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, x := range conds {
		m, _ := x.(map[string]any)
		if m["type"] == Condition {
			return m["status"] == "True", nil
		}
	}
	return false, nil
}
