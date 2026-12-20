package dataapi

import (
	"context"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// checkLogEvents validates every event a test left in the database's log
// against its schema (docs/schemas). Read check messages are not events.
func checkLogEvents(t *testing.T, js jetstream.JetStream, s subject.Scope) {
	t.Helper()
	ctx := context.Background()
	st, err := js.Stream(ctx, s.Stream())
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for seq := info.State.FirstSeq; info.State.Msgs > 0 && seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(ctx, seq)
		if err != nil || m.Subject == s.ReadCheckPrefix() {
			continue // deleted, or a read check
		}
		eventtest.CheckRaw(t, m.Data)
		n++
	}
	t.Logf("checked %d log events against their schemas", n)
}
