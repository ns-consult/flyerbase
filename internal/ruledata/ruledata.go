// Package ruledata gives the rules engine the documents that rules look
// up: a task's project, an approval, get() and exists() of an imported
// ruleset.
package ruledata

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Loader reads documents from the commit log's leader, so a decision sees
// every write that was committed before it began. The projection won't do:
// it follows the log, and while it is behind, a right that was taken away
// would go on and a parent that was just created would be missing.
//
// Collections maps a Cedar entity type to the collection holding it, for
// example "Post" -> "posts". Each document's parent is its Collection
// entity, so `resource in Collection::"posts"` works.
type Loader struct {
	Log         *commitlog.Log
	Shards      *commitlog.Sharded // set instead of Log for more than one shard
	Collections map[string]string
	// Timeout limits one lookup (default 1.5 s: less than rules.Client
	// waits, so that its caller learns why).
	Timeout time.Duration
}

// Load implements rules.Loader. If the log can't answer, the error is
// rules.ErrUnavailable: there is no older copy to fall back to.
func (l Loader) Load(ctx context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	coll, ok := l.Collections[string(uid.Type)]
	if !ok {
		return nil, nil
	}
	timeout := l.Timeout
	if timeout == 0 {
		timeout = 1500 * time.Millisecond
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	path := coll + "/" + string(uid.ID)
	ev, _, found, err := l.latest(lctx, path)
	if errors.Is(err, subject.ErrInvalid) {
		return nil, nil // rules can put any text together; this names no document
	}
	if err != nil {
		if cause := ctx.Err(); cause != nil && !errors.Is(cause, context.DeadlineExceeded) {
			return nil, cause // the caller went away
		}
		return nil, fmt.Errorf("%w: read %s from the commit log: %w", rules.ErrUnavailable, path, err)
	}
	if !found {
		return nil, nil
	}
	d, err := ev.Document()
	if err != nil {
		return nil, err
	}
	return &rules.Loaded{
		Attrs:   rules.WithDoubles(d.New, d.Types),
		Types:   d.Types,
		Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(coll))},
	}, nil
}

func (l Loader) latest(ctx context.Context, path string) (*event.Event, uint64, bool, error) {
	log := l.Log
	if l.Shards != nil {
		var err error
		if log, err = l.Shards.Log(path); err != nil {
			return nil, 0, false, err
		}
	}
	return log.Latest(ctx, path)
}
