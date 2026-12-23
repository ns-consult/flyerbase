package realtime

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/nats-io/nats.go/jetstream"
)

// hub is a gateway replica's one reader of the commit log. It keeps the
// most recent document events in memory, and every listener reads from it,
// so open listeners cost no JetStream consumers. A listener that needs
// older events than the hub holds (a resume from far back) gets a consumer
// of its own.
type hub struct {
	g      *Gateway
	max    int
	cancel context.CancelFunc

	mu      sync.Mutex
	buf     []logMsg      // in log order
	changed chan struct{} // closed and replaced on every append
	from    uint64        // the hub has every document event after this
}

// logMsg is one document event from the log or, with progress set, word
// that the log has been looked at up to seq with no event for the
// listener: its position moves there, so its syncs (and the resume token
// they carry) say how far it is consistent, not only its last event.
type logMsg struct {
	seq      uint64
	subject  string
	data     []byte
	progress bool
}

var errTooOld = errors.New("events no longer in the gateway's buffer")

// startHub reads a log stream (the database's, or one shard's) from up to
// max events back, so that listeners whose snapshot lags the log head a
// little still find their events. prefix is the stream's document subjects.
func startHub(g *Gateway, size int, stream, prefix string) (*hub, error) {
	ctx, cancel := context.WithCancel(context.Background())
	h := &hub{g: g, max: size, cancel: cancel, changed: make(chan struct{})}
	s, err := g.JS.Stream(ctx, stream)
	if err != nil {
		cancel()
		return nil, err
	}
	info, err := s.Info(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	start := info.State.FirstSeq
	if last := info.State.LastSeq; last >= uint64(size) && last-uint64(size)+1 > start {
		start = last - uint64(size) + 1
	}
	if start == 0 {
		start = 1
	}
	h.from = start - 1
	cons, err := g.JS.OrderedConsumer(ctx, stream, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{prefix + ".>"},
		DeliverPolicy:  jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:    start,
	})
	if err != nil {
		cancel()
		return nil, err
	}
	cc, err := cons.Consume(func(m jetstream.Msg) {
		md, err := m.Metadata()
		if err != nil {
			return
		}
		h.append(logMsg{seq: md.Sequence.Stream, subject: m.Subject(), data: m.Data()})
	})
	if err != nil {
		cancel()
		return nil, err
	}
	go func() {
		<-ctx.Done()
		cc.Stop()
	}()
	return h, nil
}

func (h *hub) stop() { h.cancel() }

func (h *hub) append(m logMsg) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := len(h.buf); n > 0 && m.seq <= h.buf[n-1].seq {
		return // redelivery after the ordered consumer reset
	}
	h.buf = append(h.buf, m)
	if over := len(h.buf) - h.max; over > 0 {
		h.from = h.buf[over-1].seq
		h.buf = slices.Delete(h.buf, 0, over)
	}
	close(h.changed)
	h.changed = make(chan struct{})
}

// wait returns the events after pos on subjects matching filter, waiting
// until there is at least one, or, when newer events matched none, the
// position it has looked up to (progress) with no events.
func (h *hub) wait(ctx context.Context, pos uint64, filter string) ([]logMsg, uint64, error) {
	for {
		h.mu.Lock()
		if pos < h.from {
			h.mu.Unlock()
			return nil, 0, errTooOld
		}
		i, _ := slices.BinarySearchFunc(h.buf, pos+1, func(m logMsg, seq uint64) int {
			switch {
			case m.seq < seq:
				return -1
			case m.seq > seq:
				return 1
			}
			return 0
		})
		var out []logMsg
		for _, m := range h.buf[i:] {
			if subjectMatches(filter, m.subject) {
				out = append(out, m)
			}
		}
		// Everything up to the newest buffered event has been looked at.
		last := pos
		if n := len(h.buf); n > 0 {
			last = max(last, h.buf[n-1].seq)
		}
		changed := h.changed
		h.mu.Unlock()
		if len(out) > 0 {
			return out, 0, nil
		}
		if last > pos {
			return nil, last, nil
		}
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-changed:
		}
	}
}

// subjectMatches is NATS subject matching: '*' is one token, '>' the rest.
func subjectMatches(filter, subj string) bool {
	for {
		ft, frest, fmore := strings.Cut(filter, ".")
		st, srest, smore := strings.Cut(subj, ".")
		switch {
		case ft == ">":
			return true
		case ft != "*" && ft != st:
			return false
		case !fmore || !smore:
			return fmore == smore
		}
		filter, subj = frest, srest
	}
}
