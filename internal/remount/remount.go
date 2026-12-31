// Package remount has pods see a changed ConfigMap or Secret within seconds.
package remount

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Annotation has the version of the files that a pod was last told to read.
const Annotation = "flyerbase.dev/remount"

// Pods has the pods of an app see what changed in their files. The kubelet looks at a
// pod's files again when the pod changes, else about once a minute. An error is only
// logged, since it only takes longer then.
func Pods(ctx context.Context, c client.Client, ns, app, version string) {
	var pods corev1.PodList
	err := c.List(ctx, &pods, client.InNamespace(ns), client.MatchingLabels{"app.kubernetes.io/name": app})
	for i := range pods.Items {
		p := &pods.Items[i]
		before := client.MergeFrom(p.DeepCopy())
		metav1.SetMetaDataAnnotation(&p.ObjectMeta, Annotation, version)
		err = errors.Join(err, client.IgnoreNotFound(c.Patch(ctx, p, before)))
	}
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "remount", "namespace", ns, "app", app)
	}
}
