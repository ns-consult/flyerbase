package checker

import (
	"context"
	"log/slog"
	"sync"
)

// each does these jobs in their order, up to so many at the same time, and tells through
// how many of them are done whenever another one is and some are left. A job that fails,
// such as for want of a node for its pod, is left to those that are at the others, and as
// many fewer go on. So only what the last one can't do is an error.
func each(ctx context.Context, atOnce int, jobs []func(ctx context.Context) error, through func(n int)) error {
	var mu sync.Mutex
	over := sync.NewCond(&mu) // tells of each job that is
	left := make([]int, len(jobs))
	for i := range jobs {
		left[i] = i
	}
	workers, atWork, done := max(1, min(atOnce, len(jobs))), 0, 0
	var failed error
	work := func() {
		mu.Lock()
		defer mu.Unlock()
		for {
			for len(left) == 0 && atWork > 0 {
				over.Wait() // since whoever is at a job may leave it
			}
			if len(left) == 0 {
				return
			}
			i := left[0]
			left = left[1:]
			atWork++
			mu.Unlock()
			err := jobs[i](ctx)
			mu.Lock()
			atWork--
			over.Broadcast()
			if err != nil {
				if workers--; workers == 0 {
					failed, left = err, nil
					return
				}
				if ctx.Err() == nil {
					slog.WarnContext(ctx, "one of several checks at the same time didn't work, so it is done again", "err", err)
				}
				left = append(left, i)
				return
			}
			if done++; done < len(jobs) {
				through(done)
			}
		}
	}
	var others sync.WaitGroup
	for range workers - 1 {
		others.Go(work)
	}
	work()
	others.Wait()
	return failed
}
