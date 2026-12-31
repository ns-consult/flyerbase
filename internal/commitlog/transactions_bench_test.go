package commitlog

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The figures in docs/scaling.md, "Transactions need three NATS servers":
//
//	go test ./internal/commitlog -run '^$' -bench Commits -benchtime 3000x -cpu 4
//
// Every write is to a document of its own, so none conflicts.
func BenchmarkCommits(b *testing.B) {
	newEvent := func(b *testing.B) *event.Event {
		e, err := event.New(event.DocumentCreated, "documents/posts/p1",
			event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"title": "hi"}})
		if err != nil {
			b.Error(err)
		}
		return e
	}
	var n atomic.Int64
	for _, servers := range []int{1, 3} {
		var js jetstream.JetStream
		if servers == 1 {
			_, js = testenv.NATS(b)
		} else {
			_, js = faults.NewCluster(b, servers).Connect(b)
		}
		l := &Log{JS: js, Scope: scope}
		if err := l.Ensure(context.Background(), servers); err != nil {
			b.Fatal(err)
		}
		for _, writes := range []int{1, 2} {
			for _, writers := range []int{4, 64} { // with -cpu 4
				b.Run(fmt.Sprintf("servers=%d/writes=%d/writers=%d", servers, writes, writers), func(b *testing.B) {
					b.SetParallelism(writers / 4)
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							id := n.Add(1)
							var err error
							if writes == 1 {
								_, err = l.Append(context.Background(), fmt.Sprintf("posts/%d", id), 0, newEvent(b))
							} else {
								_, err = l.AppendBatch(context.Background(), fmt.Sprintf("b%d", id), []Write{
									{Path: fmt.Sprintf("posts/%d", id), Event: newEvent(b)},
									{Path: fmt.Sprintf("notes/%d", id), Event: newEvent(b)},
								}, nil)
							}
							if err != nil {
								b.Error(err)
							}
						}
					})
					b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "commits/s")
				})
			}
		}
	}
}
