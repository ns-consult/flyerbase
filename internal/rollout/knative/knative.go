// Package knative is the rollout router for functions: it writes the traffic
// block of a Knative Service so stable and candidate revisions share traffic
// by percentage, with the candidate tagged for a preview URL.
//
// It talks to the Kubernetes API with plain HTTP and a JSON merge patch, so
// Flyerbase does not need client-go for this one call.
package knative

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/rollout"
)

// Tags on the traffic block. Knative serves a tagged revision at
// {tag}-{service}.{namespace}.{domain}, so the candidate is always reachable
// for previews and smoke tests, even at 0 percent.
const (
	TagCurrent   = "current"
	TagCandidate = "candidate"
)

// Target is one entry of a Knative Service's spec.traffic.
type Target struct {
	RevisionName   string `json:"revisionName,omitempty"`
	LatestRevision *bool  `json:"latestRevision,omitempty"`
	Percent        *int64 `json:"percent,omitempty"`
	Tag            string `json:"tag,omitempty"`
}

// Plan turns a rollout split into a traffic block. Revisions are always
// pinned by name (latestRevision false), so a new build never takes traffic
// until a rollout gives it some.
func Plan(t rollout.Traffic) []Target {
	pin := false
	pct := func(n int) *int64 { v := int64(n); return &v }
	switch {
	case t.Weight >= 100:
		return []Target{{RevisionName: t.Candidate, LatestRevision: &pin, Percent: pct(100), Tag: TagCurrent}}
	case t.Idle():
		return []Target{{RevisionName: t.Stable, LatestRevision: &pin, Percent: pct(100), Tag: TagCurrent}}
	}
	return []Target{
		{RevisionName: t.Stable, LatestRevision: &pin, Percent: pct(100 - t.Weight), Tag: TagCurrent},
		{RevisionName: t.Candidate, LatestRevision: &pin, Percent: pct(t.Weight), Tag: TagCandidate},
	}
}

// Client sets a Knative Service's traffic block.
type Client interface {
	SetTraffic(ctx context.Context, namespace, name string, traffic []Target) error
}

// Router is the rollout router for kind "function". The rollout's Target is
// "namespace/service"; its revisions are Knative revision names.
//
// Mirror (shadow) is not something Knative can do: a mirrored step keeps the
// candidate at 0 percent with its preview tag. Event functions get mirrored
// deliveries from the dispatcher instead (#76); HTTP mirroring belongs in
// the Gateway API route.
type Router struct{ Client Client }

// Route implements rollout.Router.
func (r Router) Route(ctx context.Context, spec rollout.Spec, t rollout.Traffic) error {
	ns, name, ok := strings.Cut(spec.Target, "/")
	if !ok || ns == "" || name == "" {
		return fmt.Errorf("knative: target %q is not namespace/service", spec.Target)
	}
	return r.Client.SetTraffic(ctx, ns, name, Plan(t))
}

// REST is a Client over the Kubernetes API.
type REST struct {
	Host  string // e.g. https://10.0.0.1:443
	Token func() (string, error)
	HTTP  *http.Client
}

// InCluster returns a REST client using the pod's service account.
func InCluster() (*REST, error) {
	const sa = "/var/run/secrets/kubernetes.io/serviceaccount/"
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("knative: not running in a cluster")
	}
	ca, err := os.ReadFile(sa + "ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("knative: bad service account CA")
	}
	return &REST{
		Host: "https://" + strings.Trim(host, "[]") + ":" + port,
		// Bound tokens rotate, so read the file on every call.
		Token: func() (string, error) {
			b, err := os.ReadFile(sa + "token")
			return strings.TrimSpace(string(b)), err
		},
		HTTP: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	}, nil
}

// SetTraffic implements Client with a JSON merge patch, which replaces the
// whole traffic list.
func (c *REST) SetTraffic(ctx context.Context, namespace, name string, traffic []Target) error {
	path := fmt.Sprintf("/apis/serving.knative.dev/v1/namespaces/%s/services/%s", url.PathEscape(namespace), url.PathEscape(name))
	err := c.Do(ctx, http.MethodPatch, path, "application/merge-patch+json", map[string]any{"spec": map[string]any{"traffic": traffic}}, nil)
	if err != nil {
		return fmt.Errorf("knative: patch %s/%s: %w", namespace, name, err)
	}
	return nil
}

// Do sends body, if it isn't nil, as JSON of the given type to the Kubernetes
// API, and reads the answer into out, if that isn't nil.
func (c *REST) Do(ctx context.Context, method, path, contentType string, body, out any) error {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.Host, "/")+path, in)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	if c.Token != nil {
		tok, err := c.Token()
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
