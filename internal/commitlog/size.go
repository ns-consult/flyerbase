package commitlog

import (
	"context"
	"errors"
	"fmt"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/semaphore"
)

// MaxPayload is the max_payload that Flyerbase's NATS servers are set to. The
// event of an update has the document as it was and as it is, so twice a
// document of the largest size, 1 MiB, must fit, as JSON. It is also the most
// that NATS advises. NATS itself starts out with 1 MiB.
const MaxPayload = 8 << 20

// ErrTooLarge is an event that doesn't fit in a message of the NATS server.
// Nothing was written, and no retry can succeed.
var ErrTooLarge = errors.New("too large for the commit log")

// errCodeMessageTooLarge is a stream's answer to a message above its own limit.
const errCodeMessageTooLarge jetstream.ErrorCode = 10054

func isTooLarge(err error) bool {
	var apiErr *jetstream.APIError
	return errors.Is(err, nats.ErrMaxPayload) || errors.As(err, &apiErr) && apiErr.ErrorCode == errCodeMessageTooLarge
}

// checkSize fails if the server won't take m, which changes the document at path.
func (l *Log) checkSize(path string, m *nats.Msg) error {
	most := l.JS.Conn().MaxPayload()
	if n := int64(m.Size() - len(m.Subject) - len(m.Reply)); most > 0 && n > most {
		return fmt.Errorf("%w: the change to %s, with the document before and after it, takes %d bytes, and the limit is %d", ErrTooLarge, path, n, most)
	}
	return nil
}

// PullAtMost lets a consumer of events ask for up to n messages ahead, but not
// for more bytes than a client can be sent at once: a NATS server cuts off one
// that has 64 MiB waiting for it, and n large documents can be more.
func PullAtMost(js jetstream.JetStream, n int) interface {
	jetstream.PullConsumeOpt
	jetstream.PullMessagesOpt
} {
	// Below the largest message, the consumer would never get that message.
	return jetstream.PullMaxMessagesWithBytesLimit(n, max(4*MaxPayload, 2*int(js.Conn().MaxPayload())))
}

// MaxHeld is about how many bytes of events a consumer keeps to handle them
// together. A thousand events are little, unless their documents are large.
const MaxHeld = 32 << 20

// Queue holds the messages between a consumer's callback and the loop that
// handles them: at most n, and at most MaxHeld bytes of them.
type Queue struct {
	c    chan jetstream.Msg
	free *semaphore.Weighted
}

// NewQueue makes a queue for up to n messages.
func NewQueue(n int) *Queue {
	return &Queue{c: make(chan jetstream.Msg, n), free: semaphore.NewWeighted(MaxHeld)}
}

func weight(m jetstream.Msg) int64 { return min(int64(len(m.Data())), MaxHeld) }

// Put adds m. It waits for room until ctx ends.
func (q *Queue) Put(ctx context.Context, m jetstream.Msg) {
	if q.free.Acquire(ctx, weight(m)) != nil {
		return
	}
	select {
	case q.c <- m:
	case <-ctx.Done():
	}
}

// C is where the messages come out. Call Took with each.
func (q *Queue) C() <-chan jetstream.Msg { return q.c }

// Took makes room for what m took, and returns its size.
func (q *Queue) Took(m jetstream.Msg) int {
	q.free.Release(weight(m))
	return len(m.Data())
}
