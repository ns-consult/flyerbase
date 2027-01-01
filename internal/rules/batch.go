package rules

import (
	"context"
	"slices"
	"strings"

	"github.com/cedar-policy/cedar-go/types"
)

// EvaluateAll decides rs in order, one decision each, as calls to Evaluate
// would. An entity that several of them need, such as the caller or the
// project that a page of tasks belongs to, is loaded once. The first error
// ends it.
func (e *Engine) EvaluateAll(ctx context.Context, rs []Request) ([]Decision, error) {
	ctx = withBatch(ctx)
	out := make([]Decision, 0, len(rs))
	for _, r := range rs {
		d, err := e.Evaluate(ctx, r)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

type batchKey struct{}

// withBatch gives ctx a batch of its own, which the requests decided with it share.
func withBatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, batchKey{}, &batch{
		loaded: map[types.EntityUID]*Loaded{}, parents: map[types.EntityUID][]types.EntityUID{},
	})
}

// batch keeps what the requests of one EvaluateAll loaded. They run one
// after the other, so it needs no lock.
type batch struct {
	loaded  map[types.EntityUID]*Loaded
	parents map[types.EntityUID][]types.EntityUID
}

func (e *Engine) load(ctx context.Context, uid types.EntityUID) (*Loaded, error) {
	b, _ := ctx.Value(batchKey{}).(*batch)
	if strings.Contains(string(uid.ID), "\x00") {
		return nil, nil
	}
	if b == nil {
		return e.Loader.Load(ctx, uid)
	}
	if l, ok := b.loaded[uid]; ok {
		return l, nil
	}
	l, err := e.Loader.Load(ctx, uid)
	if err != nil {
		return nil, err
	}
	if l != nil {
		// The callers append to it.
		l = &Loaded{Attrs: l.Attrs, Parents: slices.Clip(l.Parents), Types: l.Types}
	}
	b.loaded[uid] = l
	return l, nil
}

func (e *Engine) moreParents(ctx context.Context, uid types.EntityUID) ([]types.EntityUID, error) {
	b, _ := ctx.Value(batchKey{}).(*batch)
	if b == nil {
		return e.Parents.Parents(ctx, uid)
	}
	if ps, ok := b.parents[uid]; ok {
		return ps, nil
	}
	ps, err := e.Parents.Parents(ctx, uid)
	if err != nil {
		return nil, err
	}
	b.parents[uid] = ps
	return ps, nil
}
