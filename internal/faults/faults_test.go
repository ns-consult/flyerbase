package faults

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// A node's port is still its own when it comes back: the kernel gives none of these to a
// connection or to whoever asks for any port, here nor where the checker runs these tests.
func TestNobodyElseGetsANodesPorts(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	for range 500 {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
		for _, a := range []net.Addr{l.Addr(), c.LocalAddr()} {
			if p := a.(*net.TCPAddr).Port; firstPort <= p && p <= lastPort {
				t.Fatalf("the kernel gives away port %d, and a node's ports are from %d to %d", p, firstPort, lastPort)
			}
		}
	}
}

func ops(steps ...porcupine.Operation) []porcupine.Operation { return steps }

func op(client int, call, ret int64, in RegisterInput, out RegisterOutput) porcupine.Operation {
	return porcupine.Operation{ClientId: client, Call: call, Return: ret, Input: in, Output: out}
}

// The checker is only worth something if it rejects the bugs it is meant to
// catch.
func TestRegisterModelRejectsAnomalies(t *testing.T) {
	cases := []struct {
		name string
		h    []porcupine.Operation
		ok   bool
	}{
		{"sequential writes", ops(
			op(0, 0, 1, RegisterInput{Key: "a", Expect: 0, Value: "x"}, RegisterOutput{Version: 5}),
			op(1, 2, 3, RegisterInput{Key: "a", Expect: 5, Value: "y"}, RegisterOutput{Version: 9}),
			op(0, 4, 5, RegisterInput{Key: "a", Read: true}, RegisterOutput{Version: 9, Value: "y"}),
		), true},
		{"lost update: two writes both win from v5", ops(
			op(0, 0, 1, RegisterInput{Key: "a", Expect: 0, Value: "x"}, RegisterOutput{Version: 5}),
			op(1, 2, 3, RegisterInput{Key: "a", Expect: 5, Value: "y"}, RegisterOutput{Version: 9}),
			op(2, 4, 5, RegisterInput{Key: "a", Expect: 5, Value: "z"}, RegisterOutput{Version: 11}),
		), false},
		{"stale read after a write returned", ops(
			op(0, 0, 1, RegisterInput{Key: "a", Expect: 0, Value: "x"}, RegisterOutput{Version: 5}),
			op(1, 2, 3, RegisterInput{Key: "a", Expect: 5, Value: "y"}, RegisterOutput{Version: 9}),
			op(0, 4, 5, RegisterInput{Key: "a", Read: true}, RegisterOutput{Version: 5, Value: "x"}),
		), false},
		{"conflict reported but the version matched", ops(
			op(0, 0, 1, RegisterInput{Key: "a", Expect: 0, Value: "x"}, RegisterOutput{Version: 5}),
			op(1, 2, 3, RegisterInput{Key: "a", Expect: 5, Value: "y"}, RegisterOutput{Conflict: true}),
		), false},
		{"version went down", ops(
			op(0, 0, 1, RegisterInput{Key: "a", Expect: AnyVersion, Value: "x"}, RegisterOutput{Version: 5}),
			op(1, 2, 3, RegisterInput{Key: "a", Expect: AnyVersion, Value: "y"}, RegisterOutput{Version: 4}),
		), false},
		{"concurrent writes may land in either order", ops(
			op(0, 0, 10, RegisterInput{Key: "a", Expect: AnyVersion, Value: "x"}, RegisterOutput{Version: 7}),
			op(1, 1, 9, RegisterInput{Key: "a", Expect: AnyVersion, Value: "y"}, RegisterOutput{Version: 6}),
			op(2, 11, 12, RegisterInput{Key: "a", Read: true}, RegisterOutput{Version: 7, Value: "x"}),
		), true},
		{"keys are independent", ops(
			op(0, 0, 1, RegisterInput{Key: "a", Expect: 0, Value: "x"}, RegisterOutput{Version: 5}),
			op(1, 2, 3, RegisterInput{Key: "b", Expect: 0, Value: "y"}, RegisterOutput{Version: 6}),
			op(0, 4, 5, RegisterInput{Key: "a", Read: true}, RegisterOutput{Version: 5, Value: "x"}),
		), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := porcupine.CheckOperations(RegisterModel, c.h); got != c.ok {
				t.Fatalf("linearizable = %v, want %v", got, c.ok)
			}
		})
	}
}

func TestHistoryResolvesUnknownWrites(t *testing.T) {
	h := NewHistory()
	w := h.Invoke(0, RegisterInput{Key: "a", Expect: 0, Value: "x"})
	w.Indeterminate()
	r := h.Invoke(1, RegisterInput{Key: "a", Read: true})
	r.Ok(RegisterOutput{Version: 3, Value: "x"})
	// The read saw the write, so it happened: resolving it as such makes
	// the history linearizable.
	w.Resolve(true, RegisterOutput{Version: 3})
	h.Linearizable(t, RegisterModel, 10*time.Second)
}

func TestProxyDropsRepliesAndCuts(t *testing.T) {
	c := NewCluster(t, 1)
	_, admin := c.Connect(t)
	ctx := context.Background()
	if _, err := admin.CreateStream(ctx, jetstream.StreamConfig{Name: "P", Subjects: []string{"p.>"}}); err != nil {
		t.Fatal(err)
	}
	p := NewProxy(t, c.Addr(0))
	nc, js := ConnectVia(t, []*Proxy{p})
	if _, err := js.Publish(ctx, "p.1", []byte("a")); err != nil {
		t.Fatal(err)
	}

	p.DropReplies(true)
	pctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	_, err := js.Publish(pctx, "p.1", []byte("b"))
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("publish with replies dropped: %v, want a timeout", err)
	}
	s, err := admin.Stream(ctx, "P")
	if err != nil {
		t.Fatal(err)
	}
	if n := s.CachedInfo().State.Msgs; n != 2 {
		t.Fatalf("stream has %d messages; the unacked publish should have landed", n)
	}

	p.DropReplies(false)
	p.Cut()
	deadline := time.Now().Add(5 * time.Second)
	for !nc.IsConnected() || nc.Stats().Reconnects == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("client did not reconnect after cut: %v", nc.Status())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := js.Publish(ctx, "p.1", []byte("c")); err != nil {
		t.Fatalf("publish after reconnect: %v", err)
	}
}

func TestClusterKeepsDataAcrossRestarts(t *testing.T) {
	c := NewCluster(t, 3)
	_, js := c.Connect(t)
	ctx := context.Background()
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "R", Subjects: []string{"r.>"}, Replicas: 3, Storage: jetstream.FileStorage}); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(js, "R", 20*time.Second)
	for range 10 {
		if _, err := js.Publish(ctx, "r.x", []byte("v")); err != nil {
			t.Fatal(err)
		}
	}
	leader := c.StreamLeader(ctx, js, "R")
	if leader < 0 {
		t.Fatal("no leader")
	}
	c.Kill(leader)
	// Two of three replicas keep quorum, so writes go on.
	deadline := time.Now().Add(20 * time.Second)
	for {
		pctx, cancel := context.WithTimeout(ctx, time.Second)
		_, err := js.Publish(pctx, "r.x", []byte("v"))
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no writes after leader kill: %v", err)
		}
	}
	if l := c.StreamLeader(ctx, js, "R"); l == leader {
		t.Fatalf("leader %d is still leader after being killed", l)
	}
	c.Restart(leader)
	c.WaitHealthy(js, "R", 30*time.Second)
	s, err := js.Stream(ctx, "R")
	if err != nil {
		t.Fatal(err)
	}
	if n := s.CachedInfo().State.Msgs; n != 11 {
		t.Fatalf("stream has %d messages after restart, want 11", n)
	}
}

// TestWaitHealthyWaitsForReads: a client that lands on a node nobody can
// answer reads at gets "no responders", however healthy the stream looks
// from elsewhere.
func TestWaitHealthyWaitsForReads(t *testing.T) {
	c := NewCluster(t, 3)
	_, js := c.Connect(t)
	if err := c.unhealthy(js, "R"); !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Fatalf("a stream that doesn't exist: %v, want %v", err, jetstream.ErrStreamNotFound)
	}
	if err := c.unanswered("R"); !errors.Is(err, nats.ErrNoResponders) {
		t.Fatalf("reads of a stream that doesn't exist: %v, want %v", err, nats.ErrNoResponders)
	}
	cfg := jetstream.StreamConfig{Name: "R", Subjects: []string{"r.>"}, Replicas: 3, Storage: jetstream.FileStorage, AllowDirect: true}
	if _, err := js.CreateStream(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(js, "R", 20*time.Second)
	if err := c.unanswered("R"); err != nil {
		t.Fatalf("after the wait: %v", err)
	}
}
