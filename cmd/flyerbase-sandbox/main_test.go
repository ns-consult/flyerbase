package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/sandbox"
)

func TestParse(t *testing.T) {
	c, err := parse([]string{"-executor", "http://localhost:8888", "-max-timeout", "10s"})
	if err != nil || c.limits.MaxTimeout != 10*time.Second || c.addr != ":8080" {
		t.Fatalf("%+v %v", c, err)
	}
	if c, err := parse([]string{"-warm-pool", "python"}); err != nil || c.warmPool != "python" {
		t.Fatalf("%+v %v", c, err)
	}
	for _, args := range [][]string{nil, {"-executor", "localhost:8888"}, {"-executor", "http://x", "-warm-pool", "p"}} {
		if _, err := parse(args); err == nil || !strings.Contains(err.Error(), "-executor") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestBackend(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:6443"}}]
users: [{name: u, user: {token: t}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := config{warmPool: "python", kubecfg: kubeconfig, namespace: "sandboxes", readyTimeout: 30 * time.Second}
	b, err := c.backend()
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := b.(*sandbox.Claims); !ok || p.Namespace != "sandboxes" || p.WarmPool != "python" || p.ReadyTimeout != 30*time.Second ||
		p.Port != 0 || p.Client == nil {
		t.Fatalf("backend %+v", b)
	}
	// Outside a pod, the namespace has to be named, and so does the cluster.
	c.namespace = ""
	if b, err := c.backend(); err == nil || !strings.Contains(err.Error(), "set -namespace") || b != nil {
		t.Errorf("no namespace: %+v, %v", b, err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	c.kubecfg = ""
	if b, err := c.backend(); err == nil || !strings.Contains(err.Error(), "kubernetes config") || b != nil {
		t.Errorf("no cluster: %+v, %v", b, err)
	}
	if b, err := (config{executor: "http://localhost:8888"}).backend(); err != nil || b != (sandbox.Executor{URL: "http://localhost:8888"}) {
		t.Errorf("an executor: %+v, %v", b, err)
	}
}
