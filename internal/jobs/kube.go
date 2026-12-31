package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// Kubernetes is a namespace whose Function controller runs BatchRuns.
type Kubernetes struct {
	Client    client.Client
	Namespace string
}

// NewKubernetes connects to a cluster.
func NewKubernetes(cfg *rest.Config, namespace string) (*Kubernetes, error) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	return &Kubernetes{Client: c, Namespace: namespace}, nil
}

// objectName is the name of a run's BatchRun: its id can have letters that
// Kubernetes doesn't take, and be too long.
func objectName(job, id string) string {
	sum := sha256.Sum256([]byte(id))
	return job + "-" + hex.EncodeToString(sum[:6])
}

var states = map[string]State{
	v1alpha1.BatchRunning: Running, v1alpha1.BatchSucceeded: Succeeded, v1alpha1.BatchFailed: Failed,
	v1alpha1.BatchTimedOut: TimedOut, v1alpha1.BatchCanceled: Canceled,
}

// List implements Cluster.
func (k *Kubernetes) List(ctx context.Context) ([]Place, error) {
	var list v1alpha1.BatchRunList
	if err := k.Client.List(ctx, &list, client.InNamespace(k.Namespace)); err != nil {
		return nil, err
	}
	out := make([]Place, 0, len(list.Items))
	for _, b := range list.Items {
		p := Place{Job: b.Spec.Job, ID: b.Spec.Run, State: Pending, Reason: b.Status.Reason, Cancel: b.Spec.Cancel,
			StartedAt: at(b.Status.StartedAt), EndedAt: at(b.Status.EndedAt)}
		if s, ok := states[b.Status.Phase]; ok {
			p.State = s
		}
		out = append(out, p)
	}
	return out, nil
}

func at(t *metav1.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// Run implements Cluster.
func (k *Kubernetes) Run(ctx context.Context, job, id, data string) error {
	b := &v1alpha1.BatchRun{ObjectMeta: metav1.ObjectMeta{Name: objectName(job, id), Namespace: k.Namespace},
		Spec: v1alpha1.BatchRunSpec{Job: job, Run: id, Data: data}}
	err := k.Client.Create(ctx, b)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	if err := k.Client.Get(ctx, client.ObjectKeyFromObject(b), b); err != nil {
		return err
	}
	if b.Spec.Job != job || b.Spec.Run != id {
		return fmt.Errorf("%s is the run %s of %s", b.Name, b.Spec.Run, b.Spec.Job)
	}
	return nil
}

// Cancel implements Cluster.
func (k *Kubernetes) Cancel(ctx context.Context, job, id string) error {
	b := &v1alpha1.BatchRun{ObjectMeta: metav1.ObjectMeta{Name: objectName(job, id), Namespace: k.Namespace}}
	return client.IgnoreNotFound(k.Client.Patch(ctx, b, client.RawPatch("application/merge-patch+json", []byte(`{"spec":{"cancel":true}}`))))
}
