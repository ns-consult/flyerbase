package standby

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	leasev1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	coordinationv1 "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
)

// cluster keeps the one Lease as an API server does: it refuses a change to
// a version of it that isn't the newest.
type cluster struct {
	t       *testing.T
	mu      sync.Mutex
	lease   *leasev1.Lease
	version int
	// refuse says what a pod gets instead of an answer, if anything.
	refuse func(pod, verb string) error

	// working is how many pods work now.
	working atomic.Int64
}

func (c *cluster) call(pod, verb, name string, f func() (*leasev1.Lease, error)) (*leasev1.Lease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if name != "checker" {
		c.t.Errorf("%s asks to %s the lease %q", pod, verb, name)
	}
	if c.refuse != nil {
		if err := c.refuse(pod, verb); err != nil {
			return nil, err
		}
	}
	l, err := f()
	return l.DeepCopy(), err
}

func (c *cluster) keep(l *leasev1.Lease) (*leasev1.Lease, error) {
	c.version++
	c.lease = l.DeepCopy()
	c.lease.ResourceVersion = strconv.Itoa(c.version)
	return c.lease, nil
}

// holder is the pod whose turn the Lease says it is, if any.
func (c *cluster) holder() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lease == nil || c.lease.Spec.HolderIdentity == nil {
		return ""
	}
	return *c.lease.Spec.HolderIdentity
}

func (c *cluster) set(refuse func(pod, verb string) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refuse = refuse
}

// leases is one pod's client.
type leases struct {
	coordinationv1.LeaseInterface
	*cluster
	pod string
}

func (l leases) Leases(namespace string) coordinationv1.LeaseInterface {
	if namespace != "checks" {
		l.t.Errorf("%s looks in the namespace %q", l.pod, namespace)
	}
	return l
}

func (l leases) Get(_ context.Context, name string, _ metav1.GetOptions) (*leasev1.Lease, error) {
	return l.call(l.pod, "get", name, func() (*leasev1.Lease, error) {
		if l.lease == nil {
			return nil, apierrors.NewNotFound(leasev1.Resource("leases"), name)
		}
		return l.lease, nil
	})
}

func (l leases) Create(_ context.Context, lease *leasev1.Lease, _ metav1.CreateOptions) (*leasev1.Lease, error) {
	return l.call(l.pod, "create", lease.Name, func() (*leasev1.Lease, error) {
		if l.lease != nil {
			return nil, apierrors.NewAlreadyExists(leasev1.Resource("leases"), lease.Name)
		}
		return l.keep(lease)
	})
}

func (l leases) Update(_ context.Context, lease *leasev1.Lease, _ metav1.UpdateOptions) (*leasev1.Lease, error) {
	return l.call(l.pod, "update", lease.Name, func() (*leasev1.Lease, error) {
		if l.lease == nil || l.lease.ResourceVersion != lease.ResourceVersion {
			return nil, apierrors.NewConflict(leasev1.Resource("leases"), lease.Name, errors.New("a newer version is there"))
		}
		return l.keep(lease)
	})
}

// pod is a pod that works in turns.
type pod struct {
	*Turns
	c *cluster
	// stop tells it to stop, and stopped says that it has.
	stop    context.CancelFunc
	stopped atomic.Bool
	// finish is how long its work goes on once its context has ended.
	finish time.Duration
	// turns is how many times it began to work, and works whether it does.
	turns atomic.Int64
	works atomic.Bool
}

func (c *cluster) start(ctx context.Context, name string, finish time.Duration) *pod {
	p := &pod{Turns: &Turns{leases: leases{cluster: c, pod: name}, namespace: "checks", name: "checker", pod: name}, c: c, finish: finish}
	ctx, p.stop = context.WithCancel(ctx)
	go func() {
		defer p.stopped.Store(true)
		p.Run(ctx, func(ctx context.Context) {
			if n := c.working.Add(1); n != 1 {
				c.t.Errorf("%d pods work at once", n)
			}
			p.turns.Add(1)
			p.works.Store(true)
			<-ctx.Done()
			time.Sleep(p.finish)
			p.works.Store(false)
			c.working.Add(-1)
		})
	}()
	synctest.Wait()
	return p
}

// is checks what the pod does now.
func (p *pod) is(ready, works, stopped bool, turns int64) {
	p.c.t.Helper()
	synctest.Wait()
	if p.Ready() != ready || p.works.Load() != works || p.stopped.Load() != stopped || p.turns.Load() != turns {
		p.c.t.Fatalf("%s: ready %t, works %t, stopped %t after %d turns; want ready %t, works %t, stopped %t after %d",
			p.pod, p.Ready(), p.works.Load(), p.stopped.Load(), p.turns.Load(), ready, works, stopped, turns)
	}
}

const (
	// look is the longest that a pod that stands by waits before it looks
	// again.
	look = 11 * time.Second
	// gone is how long a turn lasts that nobody gives up, soon how much later
	// another pod has it at the latest, and cut how long a pod keeps its turn
	// without the cluster. Docs/problems.md says so.
	gone = time.Minute
	soon = 30 * time.Second
	cut  = 40 * time.Second
)

// A new pod stands by, ready, until the old one was told to stop and has
// finished what it had begun.
func TestTurns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &cluster{t: t}
		old := c.start(t.Context(), "old", 30*time.Minute)
		old.is(true, true, false, 1)
		time.Sleep(time.Hour)
		next := c.start(t.Context(), "new", 0)
		next.is(true, false, false, 0)
		time.Sleep(time.Hour)
		old.is(true, true, false, 1)
		next.is(true, false, false, 0)

		old.stop()
		time.Sleep(30*time.Minute - time.Second)
		old.is(true, true, false, 1)
		next.is(true, false, false, 0)
		if h := c.holder(); h != "old" {
			t.Fatalf("while the old pod finishes its work it is the turn of %q", h)
		}
		time.Sleep(time.Second)
		old.is(true, false, true, 1)
		time.Sleep(look)
		next.is(true, true, false, 1)
		if h := c.holder(); h != "new" {
			t.Fatalf("it is the turn of %q", h)
		}
		next.stop()
		next.is(true, false, true, 1)
		if h := c.holder(); h != "" {
			t.Fatalf("with no pod left it is the turn of %q", h)
		}
	})
}

// A pod that is told to stop while it stands by stops at once, and leaves
// the other's turn alone.
func TestStopStandingBy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &cluster{t: t}
		old, next := c.start(t.Context(), "old", 0), c.start(t.Context(), "new", 0)
		time.Sleep(time.Minute)
		next.stop()
		next.is(true, false, true, 0)
		time.Sleep(time.Hour)
		old.is(true, true, false, 1)
		old.stop()
		old.is(true, false, true, 1)
	})
	// So does one that is told before it has begun.
	synctest.Test(t, func(t *testing.T) {
		c := &cluster{t: t}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		c.start(ctx, "new", 0).is(false, false, true, 0)
		if c.lease != nil {
			t.Fatalf("it took the lease: %+v", c.lease)
		}
	})
}

// A pod that is gone without giving up its turn keeps it for a minute, except
// from itself: a container that starts again goes on at once.
func TestGone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &cluster{t: t}
		old := c.start(t.Context(), "old", 0)
		c.set(func(pod, _ string) error {
			if pod == "old" {
				return errors.New("its node is gone")
			}
			return nil
		})
		old.stop()
		next := c.start(t.Context(), "new", 0)
		time.Sleep(gone - time.Second)
		next.is(true, false, false, 0)
		time.Sleep(time.Second + look)
		next.is(true, true, false, 1)

		// The same pod, whose first container is gone.
		c.set(func(string, string) error { return errors.New("the first container is gone") })
		next.stop()
		time.Sleep(time.Minute)
		if h := c.holder(); h != "new" {
			t.Fatalf("it is the turn of %q", h)
		}
		c.set(nil)
		next = c.start(t.Context(), "new", 0)
		next.is(true, true, false, 1)
		next.stop()
		synctest.Wait()
	})
}

// A pod that can't reach the cluster stops before another has its turn, and
// stands by once it can reach it again.
func TestLost(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &cluster{t: t}
		old, next := c.start(t.Context(), "old", 0), c.start(t.Context(), "new", 0)
		time.Sleep(time.Hour)
		c.set(func(pod, _ string) error {
			if pod == "old" {
				return errors.New("no route to host")
			}
			return nil
		})
		time.Sleep(cut - time.Second)
		old.is(true, true, false, 1)
		time.Sleep(every + time.Second)
		old.is(true, false, false, 1)
		next.is(true, false, false, 0)
		// It sees the old pod's last word up to one look late, and that this
		// is too long ago up to one look after that.
		time.Sleep(gone + soon - cut - every)
		old.is(true, false, false, 1)
		next.is(true, true, false, 1)

		c.set(nil)
		time.Sleep(time.Hour)
		old.is(true, false, false, 1)
		next.is(true, true, false, 1)
		next.stop()
		next.is(true, false, true, 1)
		time.Sleep(look)
		old.is(true, true, false, 2)
		old.stop()
		old.is(true, false, true, 2)
	})
	// A short outage costs nobody the turn.
	synctest.Test(t, func(t *testing.T) {
		c := &cluster{t: t}
		old := c.start(t.Context(), "old", 0)
		next := c.start(t.Context(), "new", 0)
		c.set(func(string, string) error { return errors.New("connection refused") })
		time.Sleep(cut - every)
		c.set(nil)
		time.Sleep(time.Hour)
		old.is(true, true, false, 1)
		next.is(true, false, false, 0)
		next.stop()
		old.stop()
		synctest.Wait()
	})
}

// A pod that couldn't take a turn isn't ready.
func TestNotAllowed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, verb string
		free       bool // the lease is there, and nobody's
	}{
		{"can't read", "get", true},
		{"can't create", "create", false},
		{"can't take", "update", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := &cluster{t: t}
				if tc.free {
					if _, err := c.keep(&leasev1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "checker"}}); err != nil {
						t.Fatal(err)
					}
				}
				c.set(func(_, verb string) error {
					if verb == tc.verb {
						return apierrors.NewForbidden(leasev1.Resource("leases"), "checker", errors.New("no "+tc.verb))
					}
					return nil
				})
				p := c.start(t.Context(), "new", 0)
				time.Sleep(time.Hour)
				p.is(false, false, false, 0)
				c.set(nil)
				time.Sleep(look)
				p.is(true, true, false, 1)
				p.stop()
				p.is(true, false, true, 1)
			})
		})
	}
}

// A program that runs only once needs no turns.
func TestNoTurns(t *testing.T) {
	t.Parallel()
	var none *Turns
	worked := 0
	none.Run(t.Context(), func(ctx context.Context) {
		worked++
		if ctx != t.Context() {
			t.Error("work got another context")
		}
	})
	if worked != 1 || !none.Ready() {
		t.Fatalf("worked %d times, ready %t", worked, none.Ready())
	}
}

// The turns stand in a Lease on the cluster's API server.
func TestNew(t *testing.T) {
	t.Parallel()
	c := &cluster{t: t}
	server := leases{cluster: c, pod: "server"}
	var calls []string
	var mu sync.Mutex
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path+" "+r.URL.Query().Get("timeout"))
		var l *leasev1.Lease
		var err error
		switch r.Method {
		case http.MethodGet:
			l, err = server.Get(r.Context(), "checker", metav1.GetOptions{})
		default:
			l = &leasev1.Lease{}
			b, _ := io.ReadAll(r.Body)
			if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(b, nil, l); err != nil {
				t.Errorf("%s: %v", r.Method, err)
			}
			if r.Method == http.MethodPost {
				l, err = server.Create(r.Context(), l, metav1.CreateOptions{})
			} else {
				l, err = server.Update(r.Context(), l, metav1.UpdateOptions{})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		var no *apierrors.StatusError
		if errors.As(err, &no) {
			w.WriteHeader(int(no.ErrStatus.Code))
			_ = json.NewEncoder(w).Encode(no.ErrStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(l)
	}))
	t.Cleanup(api.Close)
	cfg := &rest.Config{Host: api.URL}
	turns, err := New(cfg, "checks", "checker", "new")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Timeout != 0 {
		t.Errorf("it changed the caller's config: %+v", cfg)
	}
	if turns.Ready() {
		t.Error("it is ready before it has looked")
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	turns.Run(ctx, func(context.Context) {
		if h := c.holder(); h != "new" {
			t.Errorf("it works in the turn of %q", h)
		}
		stop()
	})
	// Told to stop while it says that it is still there, it doesn't wait for
	// the answer. The server may hear that word before it gives its turn up,
	// between the two calls that this takes, which it then makes again, or
	// after them. Closing the server waits for it.
	api.Close()
	if h := c.holder(); h != "" {
		t.Errorf("it keeps its turn: %q", h)
	}
	const all = "/apis/coordination.k8s.io/v1/namespaces/checks/leases"
	want := []string{"GET " + all + "/checker 10s", "POST " + all + " 10s", "PUT " + all + "/checker 10s"}
	slices.Sort(calls)
	if calls := slices.Compact(calls); !slices.Equal(calls, want) {
		t.Errorf("calls %q, want %q", calls, want)
	}
	for _, a := range [][3]string{{"", "checker", "new"}, {"checks", "", "new"}, {"checks", "checker", ""}} {
		if turns, err := New(cfg, a[0], a[1], a[2]); err == nil || turns != nil {
			t.Errorf("New with %q: %v, no error", a, turns)
		}
	}
	if turns, err := New(&rest.Config{Host: "http://[::1"}, "checks", "checker", "new"); err == nil || turns != nil {
		t.Errorf("a cluster with no address: %v, no error", turns)
	}
}
