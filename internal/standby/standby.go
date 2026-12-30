// Package standby has a program's pods take turns: one works while the
// others stand by. So a rollout can start the new version's pod before it
// stops the old one's. A version that can't start then leaves the old one at
// work, and still no two pods do the same work.
//
// Whose turn it is stands in a Lease of the cluster (coordination.k8s.io),
// by client-go's leader election.
package standby

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationv1 "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

const (
	// every is how often the pod whose turn it is says that it is still
	// there. The others look up to half as often.
	every = 5 * time.Second
	// silence is how long a pod may say nothing before another takes its
	// turn. A pod that stops gives its turn up, so this is for one that is
	// gone without it, or that can't reach the cluster.
	silence = time.Minute
	// unreached is how long a pod tries to reach the cluster before it
	// takes its turn for lost, which is before another has it.
	unreached = 40 * time.Second
	// answer is how long the cluster has for each answer.
	answer = 10 * time.Second
)

// Turns are the turns that the pods of one program take. Nil is for a
// program that runs only once: it is always its turn.
type Turns struct {
	leases          coordinationv1.LeasesGetter
	namespace, name string
	pod             string
	ready           atomic.Bool
}

// New returns the turns that the Lease of this name stands for. The first
// pod to look for the Lease creates it. Pod is the name of this pod, which
// no other has.
func New(cluster *rest.Config, namespace, name, pod string) (*Turns, error) {
	if namespace == "" || name == "" || pod == "" {
		return nil, errors.New("pods take turns by a lease, which needs a namespace, a name and the pod's name")
	}
	cluster = rest.CopyConfig(cluster)
	cluster.Timeout = answer
	leases, err := coordinationv1.NewForConfig(cluster)
	if err != nil {
		return nil, err
	}
	return &Turns{leases: leases, namespace: namespace, name: name, pod: pod}, nil
}

// Ready says that the pod could take a turn: it has seen whose turn it is.
// A pod that can't reach the cluster, or may not read the Lease or take it
// when it is free, isn't ready, so a rollout doesn't stop the old pod for it.
func (t *Turns) Ready() bool { return t == nil || t.ready.Load() }

func (t *Turns) log() *slog.Logger { return slog.With("lease", t.name, "pod", t.pod) }

// Run calls work when it is this pod's turn, with a context that ends when
// ctx does. The turn lasts until work returns, so work can finish what it
// has begun. When the pod can't reach the cluster for too long, the turn is
// lost: work's context ends then too, since another pod may work now, and
// Run waits for the next turn once work has returned. Run returns when ctx
// has ended and work has returned.
func (t *Turns) Run(ctx context.Context, work func(context.Context)) {
	if t == nil {
		work(ctx)
		return
	}
	for ctx.Err() == nil {
		t.wait(ctx, work)
	}
}

// wait waits for one turn and has work use it.
func (t *Turns) wait(ctx context.Context, work func(context.Context)) {
	mine := make(chan context.Context, 1)
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Name: t.name,
		Lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Namespace: t.namespace, Name: t.name},
			Client:     t.leases,
			LockConfig: resourcelock.ResourceLockConfig{Identity: t.pod},
		},
		LeaseDuration:   silence,
		RenewDeadline:   unreached,
		RetryPeriod:     every,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(turn context.Context) { mine <- turn },
			OnStoppedLeading: func() {},
			OnNewLeader: func(pod string) {
				t.ready.Store(true)
				if pod != "" && pod != t.pod {
					t.log().InfoContext(ctx, "standing by: it is another pod's turn", "holder", pod)
				}
			},
		},
	})
	if err != nil {
		// New and the constants above leave nothing that could be wrong.
		panic(err)
	}
	// The turn outlasts ctx, by what work still has to finish.
	turns, giveUp := context.WithCancel(context.WithoutCancel(ctx))
	defer giveUp()
	given := make(chan struct{})
	go func() { defer close(given); elector.Run(turns) }()
	select {
	case <-ctx.Done():
	case turn := <-mine:
		t.use(ctx, turn, work)
	}
	giveUp()
	<-given
}

// use has work do its part until ctx or the turn ends.
func (t *Turns) use(ctx, turn context.Context, work func(context.Context)) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer context.AfterFunc(turn, func() {
		t.log().WarnContext(turn, "this pod lost its turn: it couldn't reach the cluster for too long")
		stop()
	})()
	// The elector says who the leader is in a goroutine of its own, which may
	// come after this.
	t.ready.Store(true)
	t.log().InfoContext(turn, "it is this pod's turn")
	work(ctx)
}
