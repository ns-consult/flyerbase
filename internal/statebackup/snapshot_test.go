package statebackup

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// In a cluster, a client's server can hear of the subject that takes the
// chunks after the client does.
func TestRestoreBeforeTheSubjectIsKnown(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	defer srv.Shutdown()
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("the server isn't ready")
	}
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	got := make(chan string, 9)
	take := func(m *nats.Msg) {
		got <- string(m.Data)
		if len(m.Data) == 0 {
			_ = m.Respond([]byte(`{}`))
			return
		}
		_ = m.Respond(nil)
	}
	if _, err := nc.Subscribe("$JS.API.STREAM.RESTORE.S", func(m *nats.Msg) {
		time.AfterFunc(300*time.Millisecond, func() { _, _ = nc.Subscribe("chunks", take) })
		_ = m.Respond([]byte(`{"deliver_subject": "chunks"}`))
	}); err != nil {
		t.Fatal(err)
	}
	parts := []string{"one", "two", ""}
	err = restore(context.Background(), nc, "S", []byte(`{}`), []byte(`{}`), func() ([]byte, error) {
		p := parts[0]
		parts = parts[1:]
		return []byte(p), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"one", "two", ""} {
		if p := <-got; p != want {
			t.Errorf("got %q, want %q", p, want)
		}
	}
}
