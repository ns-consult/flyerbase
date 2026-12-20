package hibernate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeCluster struct{ on bool }

func (f *fakeCluster) Hibernating(context.Context) (bool, error) { return f.on, nil }
func (f *fakeCluster) SetHibernating(_ context.Context, on bool) error {
	f.on = on
	return nil
}

func TestTrackerThrottles(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	kv, err := Ensure(ctx, js, "demo", "dev", 1)
	if err != nil {
		t.Fatal(err)
	}
	if kv.Bucket() != "FB_DEMO_DEV_HIBERNATE" {
		t.Fatalf("bucket %s", kv.Bucket())
	}
	if _, ok, _ := LastActivity(ctx, kv); ok {
		t.Fatal("activity before any touch")
	}
	clk := &clock{t: time.Unix(1_000_000, 0)}
	tr := &Tracker{KV: kv, Every: 10 * time.Second, Now: clk.now}
	tr.Touch(ctx)
	first := clk.now()
	clk.add(5 * time.Second)
	tr.Touch(ctx) // throttled
	if at, _, _ := LastActivity(ctx, kv); !at.Equal(first) {
		t.Fatalf("throttled touch wrote: %v", at)
	}
	clk.add(6 * time.Second)
	tr.Touch(ctx)
	if at, _, _ := LastActivity(ctx, kv); !at.Equal(clk.now()) {
		t.Fatalf("touch after Every: %v, want %v", at, clk.now())
	}
}

func TestController(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	kv, err := Ensure(ctx, js, "demo", "dev", 1)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Unix(2_000_000, 0)}
	// Activity from long before the controller started still gets a grace
	// period from the start.
	if _, err := kv.Put(ctx, ActivityKey, []byte("1")); err != nil {
		t.Fatal(err)
	}
	cl := &fakeCluster{}
	c := &Controller{KV: kv, Cluster: cl, Idle: 30 * time.Minute, Now: clk.now}
	tr := &Tracker{KV: kv, Every: time.Second, Now: clk.now}
	step := func(want Decision) {
		t.Helper()
		got, err := c.Step(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("at %v: %s, want %s", clk.now(), got, want)
		}
	}
	step(Kept)
	clk.add(29 * time.Minute)
	step(Kept)
	clk.add(time.Minute)
	step(Hibernate)
	if !cl.on {
		t.Fatal("not hibernating")
	}
	clk.add(time.Hour)
	step(Kept) // still idle, still asleep
	tr.Touch(ctx)
	step(Wake)
	if cl.on {
		t.Fatal("still hibernating after activity")
	}
	clk.add(10 * time.Minute)
	step(Kept)
	clk.add(20 * time.Minute)
	step(Hibernate)

	// A restarted controller must not wake a sleeping env on its own.
	c2 := &Controller{KV: kv, Cluster: cl, Idle: 30 * time.Minute, Now: clk.now}
	if d, _ := c2.Step(ctx); d != Kept || !cl.on {
		t.Fatalf("restart: %s, hibernating %v", d, cl.on)
	}
}

func TestControllerNoActivityWhileAsleep(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	kv, _ := Ensure(ctx, js, "demo", "dev", 1)
	cl := &fakeCluster{on: true}
	c := &Controller{KV: kv, Cluster: cl, Idle: time.Minute}
	if d, err := c.Step(ctx); err != nil || d != Kept || !cl.on {
		t.Fatalf("%s %v, hibernating %v", d, err, cl.on)
	}
}

func TestCNPGCluster(t *testing.T) {
	ctx := context.Background()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]any{"name": "demo-dev-pg", "namespace": "fb-demo-dev"},
	}}
	client := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{ClusterResource: "ClusterList"}, u)
	c := CNPGCluster{Client: client, Namespace: "fb-demo-dev", Name: "demo-dev-pg"}
	if on, err := c.Hibernating(ctx); err != nil || on {
		t.Fatalf("fresh cluster: %v %v", on, err)
	}
	if err := c.SetHibernating(ctx, true); err != nil {
		t.Fatal(err)
	}
	if on, _ := c.Hibernating(ctx); !on {
		t.Fatal("annotation not set")
	}
	if asleep, _ := c.Asleep(ctx); asleep {
		t.Fatal("asleep before the operator reported it")
	}
	got, _ := c.get(ctx)
	_ = unstructured.SetNestedSlice(got.Object, []any{map[string]any{"type": Condition, "status": "True"}}, "status", "conditions")
	if _, err := client.Resource(ClusterResource).Namespace("fb-demo-dev").UpdateStatus(ctx, got, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if asleep, _ := c.Asleep(ctx); !asleep {
		t.Fatal("condition not read")
	}
	if err := c.SetHibernating(ctx, false); err != nil {
		t.Fatal(err)
	}
	if on, _ := c.Hibernating(ctx); on {
		t.Fatal("still on")
	}
	if _, err := (CNPGCluster{Client: client, Namespace: "fb-demo-dev", Name: "nope"}).Hibernating(ctx); err == nil {
		t.Fatal("missing cluster")
	}
}

func TestMiddleware(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	kv, _ := Ensure(ctx, js, "demo", "dev", 1)
	h := Middleware(&Tracker{KV: kv}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	for _, path := range []string{"/healthz", "/metrics"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusTeapot {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
	if _, ok, _ := LastActivity(ctx, kv); ok {
		t.Fatal("health check counted as activity")
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/listen", nil))
	if _, ok, _ := LastActivity(ctx, kv); !ok {
		t.Fatal("API request not counted")
	}
}
