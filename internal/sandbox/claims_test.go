package sandbox

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
)

func fakeClient() *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ClaimResource: "SandboxClaimList"})
}

// controller plays Agent Sandbox: it marks every new claim Ready with the
// given pod IP after a short delay, and records what it saw.
func controller(t *testing.T, client *dynfake.FakeDynamicClient, ip string, ready bool) <-chan *unstructured.Unstructured {
	t.Helper()
	seen := make(chan *unstructured.Unstructured, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		ns := client.Resource(ClaimResource).Namespace("sandboxes")
		for ctx.Err() == nil {
			list, err := ns.List(ctx, metav1.ListOptions{})
			if err == nil && len(list.Items) > 0 {
				u := list.Items[0].DeepCopy()
				select {
				case seen <- u.DeepCopy():
				default:
				}
				status := "False"
				if ready {
					status = "True"
				}
				_ = unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": status, "reason": "Pending", "message": "warm pool empty"}}, "status", "conditions")
				_ = unstructured.SetNestedStringSlice(u.Object, []string{ip}, "status", "sandbox", "podIPs")
				_, _ = ns.UpdateStatus(ctx, u, metav1.UpdateOptions{})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return seen
}

func TestClaimsRun(t *testing.T) {
	need(t, "bash")
	exec := httptest.NewServer((&Runner{Dir: t.TempDir()}).Handler())
	defer exec.Close()
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(exec.URL, "http://"))
	pn, _ := strconv.Atoi(port)

	client := fakeClient()
	seen := controller(t, client, host, true)
	c := &Claims{Client: client, Namespace: "sandboxes", WarmPool: "python", Port: pn, Poll: 5 * time.Millisecond}
	p, _ := Limits{}.Check(Program{Language: Shell, Code: "echo from-the-pod"})
	res, err := c.Run(context.Background(), p)
	if err != nil || res.Stdout != "from-the-pod\n" {
		t.Fatalf("%+v %v", res, err)
	}
	claim := <-seen
	if ref, _, _ := unstructured.NestedString(claim.Object, "spec", "warmPoolRef", "name"); ref != "python" {
		t.Fatalf("warmPoolRef %q", ref)
	}
	if pol, _, _ := unstructured.NestedString(claim.Object, "spec", "lifecycle", "shutdownPolicy"); pol != "Delete" {
		t.Fatalf("shutdownPolicy %q", pol)
	}
	if claim.GetLabels()[LabelRun] != "true" || !strings.HasPrefix(claim.GetName(), "run-") {
		t.Fatalf("claim metadata %v %s", claim.GetLabels(), claim.GetName())
	}
	left, _ := client.Resource(ClaimResource).Namespace("sandboxes").List(context.Background(), metav1.ListOptions{})
	if len(left.Items) != 0 {
		t.Fatalf("claim not deleted after the run: %d left", len(left.Items))
	}
}

func TestClaimsNotReady(t *testing.T) {
	client := fakeClient()
	controller(t, client, "10.0.0.1", false)
	c := &Claims{Client: client, Namespace: "sandboxes", WarmPool: "python", ReadyTimeout: 100 * time.Millisecond, Poll: 5 * time.Millisecond}
	p, _ := Limits{}.Check(Program{Language: Shell, Code: "true"})
	_, err := c.Run(context.Background(), p)
	if !errors.Is(err, ErrNotReady) || !strings.Contains(err.Error(), "warm pool empty") {
		t.Fatalf("err %v", err)
	}
	left, _ := client.Resource(ClaimResource).Namespace("sandboxes").List(context.Background(), metav1.ListOptions{})
	if len(left.Items) != 0 {
		t.Fatal("claim left behind after a failed wait")
	}
}
