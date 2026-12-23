package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// ClaimResource is Agent Sandbox's SandboxClaim (sigs.k8s.io/agent-sandbox).
var ClaimResource = schema.GroupVersionResource{Group: "extensions.agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxclaims"}

// LabelRun marks the claims this broker made, so leftovers can be found.
const LabelRun = "flyerbase.dev/sandbox-run"

// Claims is the cluster Backend (ADR-0012): every run claims a fresh pod
// from a SandboxWarmPool, sends the program to the executor in it, and
// deletes the claim, which deletes the pod. Nothing survives a run.
type Claims struct {
	Client    dynamic.Interface
	Namespace string
	// WarmPool is the SandboxWarmPool to claim from.
	WarmPool string
	// Port is the executor's port in the pod; 0 means 8888.
	Port int
	// ReadyTimeout bounds the wait for a claimed pod; 0 means one minute.
	ReadyTimeout time.Duration
	// Poll is how often the claim is read while waiting; 0 means 100ms.
	Poll time.Duration
	// HTTP calls the executor; nil means a client with no proxy.
	HTTP *http.Client
}

// ErrNotReady means no sandbox became ready in time.
var ErrNotReady = errors.New("no sandbox became ready")

// Run implements Backend.
func (c *Claims) Run(ctx context.Context, p Program) (Result, error) {
	url, release, err := c.claim(ctx, p.Timeout, map[string]any{"flyerbase.dev/sandbox-language": string(p.Language)})
	if err != nil {
		return Result{}, err
	}
	defer release()
	return Executor{URL: url, HTTP: c.httpClient()}.Run(ctx, p)
}

// Claim claims a fresh pod from the warm pool for a caller that talks to
// the pod's executor itself, as the checker does with its own: it waits
// for the pod and returns the executor's base URL, and release, which
// deletes the claim and with it the pod. If release never runs, the claim
// goes at lifetime plus two minutes.
func (c *Claims) Claim(ctx context.Context, lifetime time.Duration) (url string, release func(), err error) {
	return c.claim(ctx, lifetime, nil)
}

func (c *Claims) claim(ctx context.Context, lifetime time.Duration, labels map[string]any) (string, func(), error) {
	ns := c.Client.Resource(ClaimResource).Namespace(c.Namespace)
	created, err := ns.Create(ctx, c.claimFor(lifetime, labels), metav1.CreateOptions{})
	if err != nil {
		return "", nil, fmt.Errorf("claim a sandbox from %s/%s: %w", c.Namespace, c.WarmPool, err)
	}
	name := created.GetName()
	release := func() {
		// Delete even when the caller gave up, and wait for nobody: the
		// controller removes the pod.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		bg := metav1.DeletePropagationBackground
		if err := ns.Delete(dctx, name, metav1.DeleteOptions{PropagationPolicy: &bg}); err != nil && !apierrors.IsNotFound(err) {
			// The claim's shutdownTime still removes it.
			slog.WarnContext(ctx, "delete sandbox claim", "claim", name, "err", err)
		}
	}
	ip, err := c.waitReady(ctx, name)
	if err != nil {
		release()
		return "", nil, err
	}
	port := c.Port
	if port == 0 {
		port = 8888
	}
	return "http://" + net.JoinHostPort(ip, strconv.Itoa(port)), release, nil
}

// httpClient calls the pods' executors: Claims.HTTP, or a client that
// ignores any proxy, since the pods are on the cluster's own network.
func (c *Claims) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Transport: &http.Transport{Proxy: nil}}
}

func (c *Claims) claimFor(lifetime time.Duration, labels map[string]any) *unstructured.Unstructured {
	// A safety net if the broker dies mid-run: the controller deletes the
	// claim and its pod at shutdownTime.
	shutdown := time.Now().Add(lifetime + 2*time.Minute).UTC().Format(time.RFC3339)
	all := map[string]any{LabelRun: "true"}
	for k, v := range labels {
		all[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": ClaimResource.GroupVersion().String(),
		"kind":       "SandboxClaim",
		"metadata": map[string]any{
			"name":      "run-" + newRunID(),
			"namespace": c.Namespace,
			"labels":    all,
		},
		"spec": map[string]any{
			"warmPoolRef": map[string]any{"name": c.WarmPool},
			"lifecycle":   map[string]any{"shutdownTime": shutdown, "shutdownPolicy": "Delete"},
		},
	}}
}

// waitReady polls the claim until its Ready condition is True and it has
// a pod IP, and returns the IP.
func (c *Claims) waitReady(ctx context.Context, name string) (string, error) {
	rt := c.ReadyTimeout
	if rt == 0 {
		rt = time.Minute
	}
	poll := c.Poll
	if poll == 0 {
		poll = 100 * time.Millisecond
	}
	wctx, cancel := context.WithTimeout(ctx, rt)
	defer cancel()
	ns := c.Client.Resource(ClaimResource).Namespace(c.Namespace)
	last := "no status yet"
	for {
		u, err := ns.Get(wctx, name, metav1.GetOptions{})
		switch {
		case err == nil:
			ip, why := readyIP(u)
			if ip != "" {
				return ip, nil
			}
			last = why
		case wctx.Err() == nil:
			last = err.Error()
		}
		select {
		case <-wctx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf("%w within %s: claim %s: %s", ErrNotReady, rt, name, last)
		case <-time.After(poll):
		}
	}
}

func readyIP(u *unstructured.Unstructured) (ip, why string) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	ready := false
	why = "no Ready condition"
	for _, raw := range conds {
		m, _ := raw.(map[string]any)
		if m["type"] != "Ready" {
			continue
		}
		ready = m["status"] == "True"
		why = fmt.Sprintf("Ready=%v %v: %v", m["status"], m["reason"], m["message"])
	}
	if !ready {
		return "", why
	}
	ips, _, _ := unstructured.NestedStringSlice(u.Object, "status", "sandbox", "podIPs")
	if len(ips) == 0 || ips[0] == "" {
		return "", "ready but no pod IP yet"
	}
	return ips[0], ""
}

func newRunID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
