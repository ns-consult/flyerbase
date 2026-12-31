package dataapi

import (
	"context"
	"fmt"
)

// Consistency values for reads. The projection follows the commit log
// asynchronously, so by default a read sees what the projection has
// applied, which may trail a write that another replica (or another
// client) committed a moment ago. A strong read first waits for the
// projection to reach the log's head as it is when the read starts, so it
// sees every write committed before it, as Firestore reads do (#318).
const (
	ConsistencyEventual = ""
	ConsistencyStrong   = "strong"
)

func checkConsistency(c string) error {
	switch c {
	case ConsistencyEventual, "eventual", ConsistencyStrong:
		return nil
	}
	return fmt.Errorf("%w: consistency must be %q or %q", ErrBadInput, "eventual", ConsistencyStrong)
}

// WaitStrong waits until the projection has applied every write committed
// so far: to docPath's shard, or with docPath "" to every shard. It costs
// one stream info call per shard, which reads that come at once share, plus the wait.
func (a *API) WaitStrong(ctx context.Context, docPath string) error {
	if a.Shards == nil {
		head, err := a.Log.Head(ctx)
		if err != nil {
			return err
		}
		if head == 0 {
			return nil
		}
		return a.Store.WaitFor(ctx, head, a.readWait())
	}
	for k, l := range a.Shards.Logs {
		if docPath != "" {
			if dl, err := a.log(docPath); err != nil || dl != l {
				continue
			}
		}
		head, err := l.Head(ctx)
		if err != nil {
			return err
		}
		if head == 0 {
			continue
		}
		if err := a.Store.WaitForShard(ctx, k, head, a.readWait()); err != nil {
			return err
		}
	}
	return nil
}
