package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
)

const (
	decisions = "fb.system.dev.decisions"
	places    = 4000 // the messages without an answer that the client holds
)

// decide publishes n decisions and fails if they were held up. Waiting for a
// place would take 200 ms for each.
func decide(t *testing.T, p *asyncPublisher, first, n int) {
	t.Helper()
	at := time.Now()
	for i := range n {
		if err := p.Publish(t.Context(), decisions, &event.Event{ID: fmt.Sprint("d", first+i)}); err != nil {
			t.Fatalf("decision %d: %v", first+i, err)
		}
	}
	if took := time.Since(at); took > 10*time.Second {
		t.Fatalf("%d decisions took %v", n, took)
	}
}

func natsServer(t *testing.T) (*server.Server, *nats.Conn) {
	t.Helper()
	s, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(s.Shutdown)
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("the NATS server isn't ready")
	}
	nc, err := nats.Connect(s.ClientURL(), nats.MaxReconnects(-1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return s, nc
}

// While nobody answers, decisions go on at full speed, and those that find no
// place are counted. After it the log goes on by itself.
func TestDecisionsDontWaitForNATS(t *testing.T) {
	_, nc := natsServer(t)
	p, err := newAsyncPublisher(nc, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// Somebody gets the decisions and never answers, as a stream without a quorum.
	silent, err := nc.SubscribeSync(decisions)
	if err != nil {
		t.Fatal(err)
	}
	p.said = time.Now() // keeps the count
	decide(t, p, 0, places+500)
	if p.lost == 0 {
		t.Fatal("no decision was left out: the test didn't fill the places")
	}

	if err := silent.Unsubscribe(); err != nil {
		t.Fatal(err)
	}
	stream, err := p.js.CreateStream(t.Context(), jetstream.StreamConfig{Name: "DECISIONS", Subjects: []string{decisions}})
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); p.js.PublishAsyncPending() > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d decisions still wait for an answer", p.js.PublishAsyncPending())
		}
	}
	decide(t, p, 10000, 100)
	select {
	case <-p.js.PublishAsyncComplete():
	case <-time.After(20 * time.Second):
		t.Fatal("NATS doesn't answer again")
	}
	info, err := stream.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 100 {
		t.Errorf("the log has %d decisions after the outage, want 100", info.State.Msgs)
	}
}

// The same with a server that is gone.
func TestDecisionsWithoutNATS(t *testing.T) {
	s, nc := natsServer(t)
	p, err := newAsyncPublisher(nc, ackTimeout)
	if err != nil {
		t.Fatal(err)
	}
	s.Shutdown()
	for end := time.Now().Add(10 * time.Second); nc.IsConnected(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still connected to a server that is gone")
		}
	}
	p.said = time.Now()
	decide(t, p, 0, places+500)
	if p.lost == 0 {
		t.Error("no decision was left out: the test didn't fill the places")
	}
}
