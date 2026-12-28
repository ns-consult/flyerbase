package dataapi

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// A write whose precondition stops holding after it was checked, because
// another write lands before the commit does, conflicts as if it had come a
// moment later: the error names the document and the version that it is at.
func TestConflictMeanwhileNamesTheDocument(t *testing.T) {
	for name, c := range map[string]struct {
		path  string
		write func(f fixture, v uint64) error
	}{
		"set": {"posts/a", func(f fixture, v uint64) error {
			_, err := f.api.Set(t.Context(), alice, "posts/a", post("alice", "private", true), v, "")
			return err
		}},
		"the same again": {"posts/a", func(f fixture, v uint64) error {
			_, err := f.api.Set(t.Context(), alice, "posts/a", post("alice", "private", false), v, "")
			return err
		}},
		"delete": {"posts/a", func(f fixture, v uint64) error {
			_, err := f.api.Delete(t.Context(), alice, "posts/a", v, "")
			return err
		}},
		"create": {"posts/new", func(f fixture, _ uint64) error {
			_, err := f.api.Create(t.Context(), alice, "posts/new", post("alice", "private", false), "")
			return err
		}},
		"with a key": {"posts/a", func(f fixture, v uint64) error {
			_, err := f.api.Set(WithIdempotencyKey(t.Context(), "k"), alice, "posts/a", post("alice", "private", true), v, "")
			return err
		}},
		"batch": {"posts/a", func(f fixture, v uint64) error {
			w := retitle("posts/a", "mine")
			w.IfVersion = &v
			_, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{w, retitle("posts/b", "mine")}})
			return err
		}},
		"batch that creates": {"posts/new", func(f fixture, _ uint64) error {
			_, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{
				{Op: "create", Path: "posts/new", Data: post("alice", "private", false)}, retitle("posts/b", "mine")}})
			return err
		}},
		"batch with a key": {"posts/a", func(f fixture, v uint64) error {
			w := retitle("posts/a", "mine")
			w.IfVersion = &v
			_, err := f.api.Commit(t.Context(), alice, CommitRequest{IdempotencyKey: "k", Writes: []BatchWrite{w, retitle("posts/b", "mine")}})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f, va, _ := unchangedFixture(t)
			d := &during{Authorizer: f.api.Rules}
			d.f = func() { // theirs lands first
				if _, err := f.api.Set(t.Context(), alice, c.path, post("alice", "public", false), commitlog.Any, ""); err != nil {
					t.Fatal(err)
				}
			}
			f.api.Rules = d
			err := c.write(f, va)
			vc := (*VersionConflict)(nil)
			if !errors.Is(err, ErrConflict) || !errors.As(err, &vc) || vc.Path != c.path || vc.Version != f.version(t, c.path) {
				t.Fatalf("%v, want a conflict that names %s at %d", err, c.path, f.version(t, c.path))
			}
			titleIs(t, f, "posts/b", "t") // and nothing of the batch was written
		})
	}
}

// Only what the client set a precondition on, or read, makes a conflict. A
// document that it writes without one may move until the commit does.
func TestNoConflictOverADocumentWithoutAPrecondition(t *testing.T) {
	for name, req := range map[string]func(va uint64) CommitRequest{
		"batch": func(va uint64) CommitRequest {
			w := retitle("posts/a", "mine")
			w.IfVersion = &va
			return CommitRequest{Writes: []BatchWrite{retitle("posts/b", "mine"), w}}
		},
		"transaction": func(va uint64) CommitRequest {
			return CommitRequest{Reads: []ReadVersion{{Path: "posts/a", Version: va}}, Writes: []BatchWrite{retitle("posts/b", "mine"), retitle("posts/a", "mine")}}
		},
		"transaction that only read the other": func(va uint64) CommitRequest {
			return CommitRequest{Reads: []ReadVersion{{Path: "posts/a", Version: va}}, Writes: []BatchWrite{retitle("posts/b", "mine")}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, va, vb := unchangedFixture(t)
			d := &during{Authorizer: f.api.Rules}
			d.f = func() { f.title(t, "posts/b", "theirs") }
			f.api.Rules = d
			res, err := f.api.Commit(t.Context(), alice, req(va))
			if err != nil {
				t.Fatal(err)
			}
			titleIs(t, f, "posts/b", "mine")
			if b := res.Writes[0]; b.Path != "posts/b" || b.Version != f.version(t, "posts/b") || b.Version <= vb+1 {
				t.Errorf("%+v, want theirs and then mine after %d", b, vb)
			}
		})
	}
}

// A precondition that didn't hold when the batch was built won't later on, so
// the batch isn't built again for it.
func TestAConflictThatStands(t *testing.T) {
	f, va, _ := unchangedFixture(t)
	d := &counted{Authorizer: f.api.Rules}
	f.api.Rules = d
	w := retitle("posts/a", "mine")
	old := va + 100
	w.IfVersion = &old
	_, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{retitle("posts/b", "mine"), w}})
	vc := (*VersionConflict)(nil)
	if !errors.As(err, &vc) || vc.Path != "posts/a" || vc.Version != va || d.n != 1 {
		t.Fatalf("%v after %d decisions, want a conflict that names posts/a at %d after the one on posts/b", err, d.n, va)
	}
}

// counted counts the decisions.
type counted struct {
	Authorizer
	n int
}

func (c *counted) Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error) {
	c.n++
	return c.Authorizer.Evaluate(ctx, r)
}

// A document that moves each time before the write commits: the write gives up
// after a while. It asked for no version, so it didn't conflict: it wasn't
// committed, and is safe to retry.
func TestAWriteThatNeverCatchesUp(t *testing.T) {
	for name, write := range map[string]func(f fixture) error{
		"write": func(f fixture) error {
			_, err := f.api.Set(t.Context(), alice, "posts/a", post("alice", "public", true), commitlog.Any, "")
			return err
		},
		"batch": func(f fixture) error {
			_, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{retitle("posts/a", "mine")}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _ := unchangedFixture(t)
			d, tries := &during{Authorizer: f.api.Rules}, 0
			var move func()
			move = func() {
				tries++
				f.title(t, "posts/a", fmt.Sprintf("theirs %d", tries))
				d.f = move
			}
			d.f = move
			f.api.Rules = d
			err := write(f)
			d.f = nil
			if !errors.Is(err, ErrNotCommitted) || errors.Is(err, ErrConflict) || tries != rebuilds+1 {
				t.Errorf("%v after %d tries, want one that wasn't committed after %d", err, tries, rebuilds+1)
			}
			titleIs(t, f, "posts/a", fmt.Sprintf("theirs %d", tries))
		})
	}
}

// Just after a change of leader the log can refuse a version that its own
// read still gives, for longer than many quick tries take. Here another write
// lands before each try for that long: to the write it is the same.
func TestAWriteOutlastsRefusals(t *testing.T) {
	const refuses = 500 * time.Millisecond
	for name, write := range map[string]func(f fixture) error{
		"write": func(f fixture) error {
			_, err := f.api.Set(t.Context(), alice, "posts/a", post("alice", "public", true), commitlog.Any, "")
			return err
		},
		"write with a key": func(f fixture) error {
			_, err := f.api.Set(WithIdempotencyKey(t.Context(), "k"), alice, "posts/a", post("alice", "public", true), commitlog.Any, "")
			return err
		},
		"batch": func(f fixture) error {
			_, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{retitle("posts/a", "mine"), retitle("posts/b", "mine")}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _ := unchangedFixture(t)
			d, tries, until := &during{Authorizer: f.api.Rules}, 0, time.Now().Add(refuses)
			var move func()
			move = func() {
				tries++
				if time.Now().Before(until) {
					f.title(t, "posts/a", fmt.Sprintf("theirs %d", tries))
					d.f = move
				}
			}
			d.f = move
			f.api.Rules = d
			if err := write(f); err != nil {
				t.Fatalf("%v after %d tries", err, tries)
			}
			if tries < 3 || time.Now().Before(until) {
				t.Errorf("%d tries: the test held nothing back", tries)
			}
		})
	}
}
