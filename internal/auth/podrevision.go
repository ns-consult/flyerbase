package auth

import (
	"context"
	"fmt"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// KubernetesClaims is the kubernetes.io claim of a projected service
// account token: which pod the token was issued to.
type KubernetesClaims struct {
	Namespace string   `json:"namespace"`
	Pod       *KubeRef `json:"pod,omitempty"`
}

// KubeRef names one object in a kubernetes.io claim.
type KubeRef struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// RevisionLabel is the label Knative Serving puts on every pod of a
// revision.
const RevisionLabel = "serving.knative.dev/revision"

// PodRevisions finds the function revision a pod runs. The Auth API asks it
// when it issues a workload token, so the revision in the token (and on
// every event the workload writes) comes from the cluster, not from
// anything the function says about itself.
type PodRevisions interface {
	// Revision returns the revision of the pod, "" when it is not a
	// function revision. It fails when the pod with that uid is gone.
	Revision(ctx context.Context, namespace, name, uid string) (string, error)
}

// KubePods reads the revision label of pods from the Kubernetes API. The
// Auth API's service account needs get on pods in function namespaces. A
// pod's labels identify its revision for its whole life, so answers are
// cached by uid.
type KubePods struct {
	Client kubernetes.Interface

	cache sync.Map // uid -> revision
}

// Revision implements PodRevisions.
func (k *KubePods) Revision(ctx context.Context, namespace, name, uid string) (string, error) {
	if v, ok := k.cache.Load(uid); ok {
		return v.(string), nil
	}
	pod, err := k.Client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", fmt.Errorf("%w: pod %s/%s is gone", ErrInvalidToken, namespace, name)
	}
	if err != nil {
		return "", fmt.Errorf("pod %s/%s: %w", namespace, name, err)
	}
	if string(pod.UID) != uid {
		return "", fmt.Errorf("%w: pod %s/%s was replaced", ErrInvalidToken, namespace, name)
	}
	rev := pod.Labels[RevisionLabel]
	k.cache.Store(uid, rev)
	return rev, nil
}

// functionRevision is the revision of the pod a verified service account
// token names, when the service resolves revisions.
func (s *Service) functionRevision(ctx context.Context, c *UpstreamClaims) (string, error) {
	if s.Pods == nil || c.Kubernetes == nil || c.Kubernetes.Pod == nil {
		return "", nil
	}
	return s.Pods.Revision(ctx, c.Kubernetes.Namespace, c.Kubernetes.Pod.Name, c.Kubernetes.Pod.UID)
}
