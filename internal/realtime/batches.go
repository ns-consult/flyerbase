package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// batchWait is how long readLog waits for the rest of an atomic batch
// before it asks the log whether there is any.
const batchWait = 2 * time.Second

// joiner puts the events of an atomic batch back together. A batch commits
// with consecutive sequences, but its events are delivered one by one.
type joiner struct {
	held []logMsg // the start of a batch whose rest is still to come
	tx   string
	last uint64 // the newest sequence added
}

// add takes the next event and returns the ones it completes: each element
// is a whole batch, or an event of its own.
func (j *joiner) add(m logMsg) [][]logMsg {
	if m.seq <= j.last {
		return nil // redelivery after the ordered consumer reset
	}
	j.last = m.seq
	var head struct {
		TxID   string `json:"transactionid"`
		TxSize int    `json:"transactionsize"`
	}
	_ = json.Unmarshal(m.data, &head) // a listener reports a bad event
	var out [][]logMsg
	if len(j.held) > 0 && head.TxID != j.tx {
		out = append(out, j.flush()) // the log no longer holds its rest
	}
	j.held, j.tx = append(j.held, m), head.TxID
	if head.TxID == "" || len(j.held) >= head.TxSize {
		out = append(out, j.flush())
	}
	return out
}

func (j *joiner) flush() []logMsg {
	ms := j.held
	j.held, j.tx = nil, ""
	return ms
}

// readLog reads a stream's document events from sequence start on until ctx
// ends, and gives them to emit in log order, an atomic batch whole. A batch
// that has lost events (to compaction or erasure, or because start is in the
// middle of it) is given as what the log holds of it.
func (g *Gateway) readLog(ctx context.Context, sh subject.Shard, start uint64, emit func([]logMsg)) error {
	stream, prefix, log := g.Scope.Stream(), g.Scope.Prefix(), g.API.Log
	if sh.N > 1 {
		stream, prefix, log = sh.Stream(), sh.Prefix(), g.API.Shards.Logs[sh.K]
	}
	cons, err := g.JS.OrderedConsumer(ctx, stream, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{prefix + ".>"},
		DeliverPolicy:  jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:    start,
	})
	if err != nil {
		return err
	}
	msgs := make(chan logMsg)
	cc, err := cons.Consume(func(m jetstream.Msg) {
		md, err := m.Metadata()
		if err != nil {
			return
		}
		select {
		case msgs <- logMsg{seq: md.Sequence.Stream, subject: m.Subject(), data: m.Data()}:
		case <-ctx.Done():
		}
	}, commitlog.PullAtMost(g.JS, jetstream.DefaultMaxMessages))
	if err != nil {
		return err
	}
	go func() {
		defer cc.Stop()
		var j joiner
		var late <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-msgs:
				for _, ms := range j.add(m) {
					emit(ms)
				}
				late = nil
				if len(j.held) > 0 {
					late = time.After(batchWait)
				}
			case <-late:
				// Slow is not gone: hand on part of a batch only if the
				// log doesn't have the rest.
				more, err := batchGoesOn(ctx, log, j.last, j.tx)
				if err != nil {
					g.logger().WarnContext(ctx, "realtime: looking for the rest of a batch", "seq", j.last, "err", err)
				}
				if err != nil || more {
					late = time.After(batchWait)
					continue
				}
				late = nil
				emit(j.flush())
			}
		}
	}()
	return nil
}

// batchGoesOn reports whether the event after seq is of batch tx too.
func batchGoesOn(ctx context.Context, log *commitlog.Log, seq uint64, tx string) (bool, error) {
	ev, err := log.Event(ctx, seq+1)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return ev.TransactionID == tx, nil
}
