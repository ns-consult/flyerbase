// Package v1alpha1 holds the first version of the Flyerbase Kubernetes API.
//
// Resource types (Project, Environment, Database, RuleSet, Function and the
// rest listed in docs/architecture/spec.md section 13) are added here as they
// are built. The API group and version are fixed by ADR and by this package.
//
// +kubebuilder:object:generate=true
// +groupName=flyerbase.dev
package v1alpha1

const (
	// GroupName is the Kubernetes API group for every Flyerbase resource.
	GroupName = "flyerbase.dev"
	// Version is the current API version.
	Version = "v1alpha1"
	// APIVersion is the value of apiVersion in manifests.
	APIVersion = GroupName + "/" + Version
)
