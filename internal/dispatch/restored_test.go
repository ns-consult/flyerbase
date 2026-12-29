package dispatch

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// A restored commit log has the triggers' consumers back where they stood
// (archive.Restore), whatever start the trigger itself asks for.
func TestTriggerGoesOnInARestoredLog(t *testing.T) {
	for name, startAt := range map[string]time.Time{"new events": {}, "a start time": time.Now().Add(-time.Hour)} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			ctx := context.Background()
			fn := newFn(t)
			tr := f.trigger(t, "on-any", "{path=**}", fn.srv.URL, func(tr *Trigger) { tr.StartAt = startAt })
			f.write(t, "posts/handled", 0, map[string]any{"n": 1})
			f.write(t, "posts/waiting", 0, map[string]any{"n": 2})
			if _, err := f.js.CreateConsumer(ctx, scope.Stream(), jetstream.ConsumerConfig{Durable: tr.Name, FilterSubject: tr.Filter,
				AckPolicy: jetstream.AckExplicitPolicy, DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: 2}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.js.Publish(ctx, subject.RestoredMark(scope.Prefix()), []byte(`{"restored":{}}`)); err != nil {
				t.Fatal(err)
			}
			if err := f.d.Apply(ctx, []Trigger{tr}); err != nil {
				t.Fatal(err)
			}
			f.write(t, "posts/new", 0, map[string]any{"n": 3})
			eventually(t, "two deliveries", func() bool { return len(fn.got()) == 2 })
			all := ""
			for _, r := range fn.got() {
				all += r.h.Get("Ce-Subject") + " "
			}
			if strings.Contains(all, "handled") || !strings.Contains(all, "waiting") || !strings.Contains(all, "new") {
				t.Errorf("delivered %s", all)
			}
			c, err := f.js.Consumer(ctx, scope.Stream(), tr.Name)
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, "every ack", func() bool {
				info, err := c.Info(ctx)
				return err == nil && info.AckFloor.Stream == 4
			})
			if dead := f.deadLetters(t, tr.Name); len(dead) != 0 {
				t.Errorf("%d dead letters", len(dead))
			}
		})
	}
}
