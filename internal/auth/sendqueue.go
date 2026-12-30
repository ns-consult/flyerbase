package auth

import (
	"context"
	"sync"
	"time"
)

// sendQueueSize is how many messages can wait, and senders how many are sent
// at a time.
const sendQueueSize, senders = 1000, 4

// sendQueue sends messages after the request that asked for them has its
// answer.
type sendQueue struct {
	what   string // "mails"
	jobs   chan func(context.Context)
	run    context.Context // ends with Close
	stop   context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.RWMutex // over closing jobs
	closed bool
	retry  time.Duration
}

func newSendQueue(ctx context.Context, what string) *sendQueue {
	q := &sendQueue{what: what, jobs: make(chan func(context.Context), sendQueueSize), retry: 2 * time.Second}
	q.run, q.stop = context.WithCancel(context.WithoutCancel(ctx))
	for range senders {
		q.wg.Go(func() {
			for job := range q.jobs {
				job(q.run)
			}
		})
	}
	return q
}

// Close sends what is waiting, for wait at most.
func (q *sendQueue) Close(wait time.Duration) {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		close(q.jobs)
	}
	q.mu.Unlock()
	t := time.AfterFunc(wait, q.stop)
	q.wg.Wait()
	t.Stop()
	q.stop()
}

func (q *sendQueue) enqueue(job func(context.Context)) error {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if !q.closed {
		select {
		case q.jobs <- job:
			return nil
		default:
		}
	}
	return &TooManyError{RetryAfter: 30 * time.Second, What: q.what + " waiting"}
}

// thrice calls send until it works, three times at most.
func (q *sendQueue) thrice(ctx context.Context, send func(context.Context) error) error {
	for try := 1; ; try++ {
		err := send(ctx)
		if err == nil || try == 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(try) * q.retry):
		}
	}
}
