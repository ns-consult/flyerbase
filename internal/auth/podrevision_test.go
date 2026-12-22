package auth_test

import (
	"context"
	"errors"
	"net/url"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

func TestWorkloadTokenCarriesPodRevision(t *testing.T) {
	e := setup(t)
	kc := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "publisher-00007-deployment-abc", Namespace: "flyers", UID: "uid-7",
		Labels: map[string]string{auth.RevisionLabel: "publisher-00007"},
	}})
	e.svc.Pods = &auth.KubePods{Client: kc}
	exchange := func(want int, pod map[string]any) *auth.Token {
		var extra map[string]any
		if pod != nil {
			extra = map[string]any{"kubernetes.io": map[string]any{"namespace": "flyers", "pod": pod}}
		}
		return e.call("/v1/token", want, url.Values{
			"grant_type": {auth.GrantTokenExchange}, "subject_token_type": {auth.TokenTypeJWT},
			"subject_token": {e.cluster.token(t, sa3, "flyerbase-auth", extra)},
		}, "", "")
	}
	tok := exchange(200, map[string]any{"name": "publisher-00007-deployment-abc", "uid": "uid-7"})
	if p := principal(t, tok.AccessToken); p.AuthType != event.AuthWorkload || p.FunctionRev != "publisher-00007" {
		t.Fatalf("principal %+v", p)
	}
	// The same pod name with another uid is a pod that was replaced.
	exchange(401, map[string]any{"name": "publisher-00007-deployment-abc", "uid": "uid-other"})
	exchange(401, map[string]any{"name": "gone", "uid": "uid-9"})
	// A token with no pod claim (not a projected token) gets no revision.
	if p := principal(t, exchange(200, nil).AccessToken); p.FunctionRev != "" {
		t.Fatalf("revision without a pod: %+v", p)
	}
}

func TestKubePodsCachesByUID(t *testing.T) {
	kc := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns", UID: "u1",
		Labels: map[string]string{auth.RevisionLabel: "r1"}}})
	k := &auth.KubePods{Client: kc}
	ctx := context.Background()
	if rev, err := k.Revision(ctx, "ns", "p", "u1"); err != nil || rev != "r1" {
		t.Fatal(rev, err)
	}
	_ = kc.CoreV1().Pods("ns").Delete(ctx, "p", metav1.DeleteOptions{})
	if rev, err := k.Revision(ctx, "ns", "p", "u1"); err != nil || rev != "r1" {
		t.Fatalf("cached: %q %v", rev, err)
	}
	if _, err := k.Revision(ctx, "ns", "p", "u2"); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("gone: %v", err)
	}
}
