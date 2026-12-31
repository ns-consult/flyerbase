package commitlog

import (
	"context"
	"fmt"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// What every strong read asks the log first:
//
//	go test ./internal/commitlog -run '^$' -bench Head -benchtime 20000x -cpu 4
func BenchmarkHead(b *testing.B) {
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
		for _, readers := range []int{4, 64} { // with -cpu 4
			b.Run(fmt.Sprintf("servers=%d/readers=%d", servers, readers), func(b *testing.B) {
				b.SetParallelism(readers / 4)
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						if _, err := l.Head(context.Background()); err != nil {
							b.Error(err)
						}
					}
				})
			})
		}
	}
}
