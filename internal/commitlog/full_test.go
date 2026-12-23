package commitlog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
)

// fullServer is a JetStream server with 2 MiB of file storage.
func fullServer(t *testing.T) jetstream.JetStream {
	t.Helper()
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, JetStreamMaxStore: 2 << 20,
		StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats not ready")
	}
	t.Cleanup(s.Shutdown)
	nc, err := nats.Connect(s.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return js
}

// A full stream refuses appends outright: ErrFull, not an unknown outcome,
// and at once rather than after every retry.
func TestAppendWhenFull(t *testing.T) {
	ctx := context.Background()
	l := &Log{JS: fullServer(t), Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 20000)
	for i := 0; ; i++ {
		if i > 1000 {
			t.Fatal("the stream never filled")
		}
		ev, err := event.New(event.DocumentCreated, fmt.Sprintf("documents/posts/p%d", i), event.Origin{Source: "//t", AuthType: event.AuthUser, AuthID: "u"},
			event.DocumentData{New: map[string]any{"v": big}})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = l.Append(ctx, fmt.Sprintf("posts/p%d", i), 0, ev)
		if err == nil {
			continue
		}
		if !errors.Is(err, ErrFull) || errors.Is(err, ErrUnknownOutcome) {
			t.Fatalf("append %d: got %v, want ErrFull and a known outcome", i, err)
		}
		if took := time.Since(start); took > time.Second {
			t.Fatalf("a full stream took %v to refuse: it was retried", took)
		}
		return
	}
}
