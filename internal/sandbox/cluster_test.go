package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClusterClaims(t *testing.T) {
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "config")
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:6443"}}]
users: [{name: u, user: {token: t}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`), 0o600); err != nil {
		t.Fatal(err)
	}
	inPod := namespaceFile
	t.Cleanup(func() { namespaceFile = inPod })
	namespaceFile = filepath.Join(dir, "namespace")

	c := Cluster{Kubeconfig: kubeconfig, Namespace: "sandboxes", WarmPool: "checks", Port: 9000, ReadyTimeout: 30 * time.Second}
	claims, err := c.Claims()
	if err != nil {
		t.Fatal(err)
	}
	if claims.Client == nil || claims.Namespace != "sandboxes" || claims.WarmPool != "checks" || claims.Port != 9000 || claims.ReadyTimeout != 30*time.Second {
		t.Fatalf("claims %+v", claims)
	}

	// With no namespace named, it is the pod's; outside a pod there is none.
	c.Namespace = ""
	if claims, err := c.Claims(); !errors.Is(err, ErrNoNamespace) || claims != nil {
		t.Fatalf("outside a pod: %+v, %v", claims, err)
	}
	if err := os.WriteFile(namespaceFile, []byte("fb-demo-dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if claims, err = c.Claims(); err != nil || claims.Namespace != "fb-demo-dev" {
		t.Fatalf("in a pod: %+v, %v", claims, err)
	}

	// With no kubeconfig, it is the pod's cluster.
	c.Kubeconfig = ""
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if claims, err := c.Claims(); err == nil || !strings.Contains(err.Error(), "kubernetes config") || claims != nil {
		t.Fatalf("no cluster: %+v, %v", claims, err)
	}
	c.Kubeconfig = filepath.Join(dir, "missing")
	if claims, err := c.Claims(); err == nil || !strings.Contains(err.Error(), "missing") || claims != nil {
		t.Fatalf("a kubeconfig that isn't there: %+v, %v", claims, err)
	}
}
