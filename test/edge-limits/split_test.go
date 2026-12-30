package edgelimits

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rollout/httproute"
	"github.com/ns-consult/flyerbase/internal/rollout/knative"
)

const (
	onFirebase  = "httproute/fb-demo-dev/checkout/rule/0/backend/0"
	onFlyerbase = "httproute/fb-demo-dev/checkout/rule/0/backend/1"
)

// side stands in for one of the two places where a function runs.
type side struct {
	*httptest.Server
	mu     sync.Mutex
	calls  int
	last   *http.Request
	body   []byte
	status int
}

func newSide(t *testing.T) *side {
	s := &side{status: http.StatusOK}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls, s.last, s.body = s.calls+1, r, b
		w.WriteHeader(s.status)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *side) take() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.calls
	s.calls = 0
	return n
}

// split starts the edge of deploy/gateway/function-split with the two sides.
func split(t *testing.T, firebase, flyerbase *side, share int, admin string) func(ip, path, sub string) caller {
	return edgeWith(t, http.NotFound, setup{
		to:      map[string]string{onFirebase: firebase.Listener.Addr().String(), onFlyerbase: flyerbase.Listener.Addr().String()},
		weights: map[string]int{onFirebase: 100 - share, onFlyerbase: share}, admin: admin,
	})
}

func TestFunctionSplit(t *testing.T) {
	firebase, flyerbase := newSide(t), newSide(t)
	const requests, tolerance = 1000, 80 // 8 points, five standard deviations at one half
	for _, share := range []int{0, 50, 100} {
		from := split(t, firebase, flyerbase, share, "")
		c := from("127.0.0.2", "/checkout/orders", "alice")
		for range requests {
			if res := c.get(t); res.StatusCode != http.StatusOK {
				t.Fatalf("at %d percent: %d", share, res.StatusCode)
			}
		}
		there, here := firebase.take(), flyerbase.take()
		t.Logf("at %d percent: %d of %d requests to Flyerbase", share, here, requests)
		off := here - requests*share/100
		if there+here != requests || off > tolerance || off < -tolerance || share%100 == 0 && off != 0 {
			t.Errorf("at %d percent: %d to Firebase, %d to Flyerbase", share, there, here)
		}
	}

	body := make([]byte, 5<<20)
	_, _ = rand.Read(body)
	for share, want := range map[int]struct {
		s    *side
		host string
	}{0: {firebase, "checkout-abc123-ue.a.run.app"}, 100: {flyerbase, "hello.fb-demo-dev.svc.cluster.local"}} {
		c := split(t, firebase, flyerbase, share, "")("127.0.0.2", "/checkout/orders/a%20b?c=d%2Fe", "alice")
		req, _ := http.NewRequest(http.MethodPut, c.url, bytes.NewReader(body))
		req.Host, req.Header = host, c.header
		req.Header.Set("X-Jwt-Payload", "made up")
		res, err := c.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		got := want.s.last
		if got.Method != http.MethodPut || got.RequestURI != "/orders/a%20b?c=d%2Fe" || got.Host != want.host || !bytes.Equal(want.s.body, body) {
			t.Errorf("at %d percent: %s %s for %s with %d bytes", share, got.Method, got.RequestURI, got.Host, len(want.s.body))
		}
		for k, v := range map[string]string{"Authorization": c.header.Get("Authorization"), "X-Forwarded-Host": host, "X-Jwt-Payload": ""} {
			if got.Header.Get(k) != v {
				t.Errorf("at %d percent: %s is %q, want %q", share, k, got.Header.Get(k), v)
			}
		}
	}
}

// api stands in for the Kubernetes API with the route in it.
type api struct {
	mu    sync.Mutex
	route object
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.URL.Path != "/apis/gateway.networking.k8s.io/v1/namespaces/fb-demo-dev/httproutes/checkout" {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPatch {
		var ops []struct {
			Op, Path string
			Value    any
		}
		_ = json.NewDecoder(r.Body).Decode(&ops)
		for _, o := range ops {
			var i int
			if _, err := fmt.Sscanf(o.Path, "/spec/rules/0/backendRefs/%d/weight", &i); err == nil && o.Op == "add" {
				a.ref(i)["weight"] = o.Value
			}
		}
	}
	_ = json.NewEncoder(w).Encode(a.route)
}

func (a *api) ref(i int) object {
	rule := a.route["spec"].(object)["rules"].([]any)[0].(object)
	return rule["backendRefs"].([]any)[i].(object)
}

// share is what the route gives to Flyerbase.
func (a *api) share(t *testing.T) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	there, here := a.ref(0)["weight"].(float64), a.ref(1)["weight"].(float64)
	if there+here != 100 {
		t.Fatalf("weights %v and %v", there, here)
	}
	return int(here)
}

// exampleRoute is the HTTPRoute in a file.
func exampleRoute(t *testing.T, file string) object {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var o object
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatal(err)
		}
		if o["kind"] == "HTTPRoute" {
			return o
		}
	}
	t.Fatalf("no route in %s", file)
	return nil
}

// envoyMetrics answers the check of rollout.json from the page that Prometheus
// reads. The query divides one sum by another.
type envoyMetrics struct{ admin string }

var selector = regexp.MustCompile(`(\w+)\{([^}]*)\}`)

func (m *envoyMetrics) Value(_ context.Context, query string) (float64, bool, error) {
	res, err := http.Get("http://" + m.admin + "/stats/prometheus")
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = res.Body.Close() }()
	page, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, false, err
	}
	parts := selector.FindAllStringSubmatch(query, -1)
	if len(parts) != 2 {
		return 0, false, fmt.Errorf("%d selectors in %s", len(parts), query)
	}
	var sums [2]float64
	var found [2]bool
	for _, line := range strings.Split(string(page), "\n") {
		sample := selector.FindStringSubmatch(line)
		for i, p := range parts {
			if sample == nil || sample[1] != p[1] {
				continue
			}
			has := true
			for _, label := range strings.Split(p[2], ",") {
				has = has && strings.Contains(","+sample[2]+",", ","+label+",")
			}
			if v, err := strconv.ParseFloat(line[strings.LastIndex(line, " ")+1:], 64); has && err == nil {
				sums[i], found[i] = sums[i]+v, true
			}
		}
	}
	return sums[0] / sums[1], found[0] && found[1], nil
}

// The rollout in deploy/gateway/function-split moves the route's weights. It
// gives everything back to Cloud Functions once the function on Flyerbase fails.
func TestFunctionSplitRollout(t *testing.T) {
	const dir = "../../deploy/gateway/function-split/"
	raw, err := os.ReadFile(dir + "rollout.json")
	if err != nil {
		t.Fatal(err)
	}
	var wire rollout.SpecJSON
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	spec, err := wire.Spec()
	if err != nil {
		t.Fatal(err)
	}
	for _, fault := range []string{"", "answers 500", "is gone"} {
		firebase, flyerbase := newSide(t), newSide(t)
		kube := &api{route: exampleRoute(t, dir+"split.yaml")}
		srv := httptest.NewServer(kube)
		now := time.Now()
		metrics := &envoyMetrics{}
		ctl := &rollout.Controller{
			Routers: map[rollout.Kind]rollout.Router{rollout.KindFunction: httproute.Router{API: &knative.REST{Host: srv.URL}}},
			Metrics: metrics, Now: func() time.Time { return now },
		}
		ro := &rollout.Rollout{Spec: spec, Status: rollout.Status{Phase: rollout.Pending}}
		var shares []int
		for range 20 {
			if _, err := ctl.Reconcile(t.Context(), ro); err != nil {
				t.Fatal(err)
			}
			share := kube.share(t)
			if len(shares) == 0 || shares[len(shares)-1] != share {
				shares = append(shares, share)
				if ro.Status.Phase.Terminal() {
					break
				}
				// The gateway has the new weights.
				if share == 50 && fault == "answers 500" {
					flyerbase.status = http.StatusInternalServerError
				}
				if share == 50 && fault == "is gone" {
					flyerbase.Close()
				}
				metrics.admin = net.JoinHostPort("127.0.0.1", strconv.Itoa(freePort(t)))
				c := split(t, firebase, flyerbase, share, metrics.admin)("127.0.0.2", "/checkout", "")
				for range 100 {
					c.get(t)
				}
			}
			if ro.Status.Phase == rollout.Paused {
				ctl.Resume(ro)
			}
			now = now.Add(25 * time.Hour)
		}
		srv.Close()
		want, phase := "[1 10 50 100]", rollout.Promoted
		if fault != "" {
			want, phase = "[1 10 50 0]", rollout.RolledBack
		}
		if fmt.Sprint(shares) != want || ro.Status.Phase != phase {
			t.Errorf("function %q: shares %v, want %s; %+v", fault, shares, want, ro.Status)
		}
		if fault != "" && !strings.Contains(ro.Status.Message, "error-rate failed: 1 > max 0.01") {
			t.Errorf("rolled back since %q", ro.Status.Message)
		}
	}
}
