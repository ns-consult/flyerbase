package dataapi

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// during runs f once, at the next decision: after a write has read its
// document, before it commits.
type during struct {
	Authorizer
	f func()
}

func (d *during) Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error) {
	if f := d.f; f != nil {
		d.f = nil
		f()
	}
	return d.Authorizer.Evaluate(ctx, r)
}

var alice = Principal{AuthType: event.AuthUser, ID: "alice"}

// unchangedFixture has posts/a and posts/b, at the versions returned.
func unchangedFixture(t *testing.T) (f fixture, va, vb uint64) {
	t.Helper()
	f = setup(t)
	for _, p := range []string{"posts/a", "posts/b"} {
		if _, err := f.api.Create(t.Context(), alice, p, post("alice", "private", false), ""); err != nil {
			t.Fatal(err)
		}
	}
	return f, f.version(t, "posts/a"), f.version(t, "posts/b")
}

func (f fixture) version(t *testing.T, path string) uint64 {
	t.Helper()
	v, err := f.log.Version(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (f fixture) head(t *testing.T) uint64 {
	t.Helper()
	h, err := f.log.Head(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (f fixture) title(t *testing.T, path, title string) uint64 {
	t.Helper()
	r, err := f.api.Update(context.WithoutCancel(t.Context()), alice, path, map[string]any{"title": title}, nil, f.version(t, path), "")
	if err != nil {
		t.Fatal(err)
	}
	return r.Version
}

func titleIs(t *testing.T, f fixture, path, want string) {
	t.Helper()
	if _, d := current(t, f, path); d["title"] != want {
		t.Errorf("%s has title %v, want %s", path, d["title"], want)
	}
}

func retitle(path, title string) BatchWrite {
	return BatchWrite{Op: "update", Path: path, Data: map[string]any{"title": title}}
}

// A write that leaves the document and its types as they were adds nothing
// to the log and answers with the current version (#524).
func TestUnchangedWrite(t *testing.T) {
	f, _, _ := unchangedFixture(t)
	same := post("alice", "private", false)
	same["body"] = map[string]any{"list": []any{"x"}, "n": 1}
	if _, err := f.api.Update(t.Context(), alice, "posts/a", map[string]any{"body": same["body"]}, nil, f.version(t, "posts/a"), ""); err != nil {
		t.Fatal(err)
	}
	va := f.version(t, "posts/a")
	cur, _ := current(t, f, "posts/a")
	head := f.head(t)
	for name, bw := range map[string]BatchWrite{
		"set":              {Op: "set", Data: same},
		"set, ifVersion":   {Op: "set", Data: same, IfVersion: &va},
		"update":           {Op: "update", Data: map[string]any{"title": "t"}},
		"merge":            {Op: "merge", Data: map[string]any{"title": "t", "body": map[string]any{"n": 1}}},
		"remove a missing": {Op: "update", Data: map[string]any{}, UpdateMask: []string{"body.nope"}},
		"transforms": {Op: "update", Transforms: []Transform{
			{Field: "body.list", Op: "arrayUnion", Value: []any{"x"}}, {Field: "body.n", Op: "increment", Value: 0.0},
		}},
	} {
		bw.Path = "posts/a"
		res, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{bw}})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		r := res.Writes[0]
		if r.Version != va || r.EventID != cur.ID || !r.UpdateTime.Equal(cur.Time) || r.Revision == "" || res.TransactionID != "" {
			t.Errorf("%s: %+v, want version %d of event %s", name, res, va, cur.ID)
		}
	}
	r, err := f.api.Set(t.Context(), alice, "posts/a", same, va, "")
	if err != nil || r.Version != va || r.EventID != cur.ID {
		t.Errorf("set on its own: %+v %v", r, err)
	}
	if h := f.head(t); h != head {
		t.Errorf("the log grew from %d to %d", head, h)
	}

	// Rules and preconditions still decide.
	if _, err := f.api.Update(t.Context(), Principal{AuthType: event.AuthUser, ID: "bob"}, "posts/a", map[string]any{"title": "t"}, nil, va, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("bob: %v, want denied", err)
	}
	if _, err := f.api.Set(t.Context(), alice, "posts/a", same, va+100, ""); !errors.Is(err, ErrConflict) {
		t.Errorf("wrong version: %v, want a conflict", err)
	}

	// A change of type alone is a change.
	typed := BatchWrite{Op: "set", Path: "posts/a", Data: same, Types: map[string]string{"title": "reference"}}
	typed.Data["title"] = "users/u1"
	for i, want := range []bool{true, false} {
		before := f.version(t, "posts/a")
		if _, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{typed}}); err != nil {
			t.Fatal(err)
		}
		if changed := f.version(t, "posts/a") != before; changed != want {
			t.Errorf("typed set %d: changed %v, want %v", i, changed, want)
		}
	}
	before := f.version(t, "posts/a")
	typed.Types = nil
	if _, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{typed}}); err != nil || f.version(t, "posts/a") == before {
		t.Errorf("dropping the type: %v, version still %d: %v", err, before, f.version(t, "posts/a") == before)
	}
}

// In a batch only the writes that change something are logged, and
// transactions that read an untouched document go through.
func TestUnchangedInBatch(t *testing.T) {
	f, va, vb := unchangedFixture(t)
	res, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{retitle("posts/a", "t"), retitle("posts/b", "new")}})
	if err != nil {
		t.Fatal(err)
	}
	ev, _ := current(t, f, "posts/b")
	if res.Writes[0].Version != va || f.version(t, "posts/a") != va || res.Writes[1].Version != f.version(t, "posts/b") || res.Writes[1].Version == vb {
		t.Errorf("%+v", res)
	}
	if ev.TransactionSize != 1 || ev.TransactionID != res.TransactionID {
		t.Errorf("event has transaction %s of %d, want %s of 1", ev.TransactionID, ev.TransactionSize, res.TransactionID)
	}
	if _, err := f.api.Commit(t.Context(), alice, CommitRequest{
		Reads: []ReadVersion{{Path: "posts/a", Version: va}}, Writes: []BatchWrite{retitle("posts/b", "newer")},
	}); err != nil {
		t.Errorf("a transaction that read posts/a: %v", err)
	}
	// Nothing to write, but a read that moved.
	if _, err := f.api.Commit(t.Context(), alice, CommitRequest{
		Reads: []ReadVersion{{Path: "posts/b", Version: vb}}, Writes: []BatchWrite{retitle("posts/a", "t")},
	}); !errors.Is(err, ErrConflict) {
		t.Errorf("stale read beside an unchanged write: %v, want a conflict", err)
	}
}

// A transaction may read as many documents as before beside writes that
// change nothing, and no more.
func TestUnchangedWithManyReads(t *testing.T) {
	f, va, _ := unchangedFixture(t)
	req := CommitRequest{Writes: []BatchWrite{retitle("posts/a", "t"), retitle("posts/b", "new")}}
	for i := range commitlog.MaxBatch {
		req.Reads = append(req.Reads, ReadVersion{Path: fmt.Sprintf("posts/missing%d", i)})
	}
	if res, err := f.api.Commit(t.Context(), alice, req); err != nil || res.Writes[0].Version != va {
		t.Errorf("%d reads: %+v %v", len(req.Reads), res, err)
	}
	req.Reads = append(req.Reads, ReadVersion{Path: "posts/another"})
	if _, err := f.api.Commit(t.Context(), alice, req); !errors.Is(err, ErrBadInput) {
		t.Errorf("%d reads: %v, want a bad request", len(req.Reads), err)
	}
}

// A write that would change nothing, by the document it read, must not be
// dropped when another write moves the document before it commits.
func TestUnchangedUnderConcurrentWrite(t *testing.T) {
	for name, write := range map[string]func(f fixture) error{
		"alone": func(f fixture) error {
			_, err := f.api.Set(t.Context(), alice, "posts/a", post("alice", "private", false), ^uint64(0), "")
			return err
		},
		"batch of unchanged": func(f fixture) error {
			_, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{retitle("posts/a", "t"), retitle("posts/b", "t")}})
			return err
		},
		"beside a change": func(f fixture) error {
			_, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{retitle("posts/a", "t"), retitle("posts/b", "new")}})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _ := unchangedFixture(t)
			d := &during{Authorizer: f.api.Rules}
			d.f = func() { f.title(t, "posts/a", "theirs") }
			f.api.Rules = d
			if err := write(f); err != nil {
				t.Fatal(err)
			}
			titleIs(t, f, "posts/a", "t")
		})
	}
	t.Run("transaction", func(t *testing.T) {
		f, va, _ := unchangedFixture(t)
		d := &during{Authorizer: f.api.Rules}
		d.f = func() { f.title(t, "posts/a", "theirs") }
		f.api.Rules = d
		_, err := f.api.Commit(t.Context(), alice, CommitRequest{
			Reads: []ReadVersion{{Path: "posts/a", Version: va}}, Writes: []BatchWrite{retitle("posts/a", "t")},
		})
		if vc := (*VersionConflict)(nil); !errors.As(err, &vc) {
			t.Errorf("%v, want a version conflict", err)
		}
		titleIs(t, f, "posts/a", "theirs")
	})
}

// A repeat of a commit that logged only some of its writes, because the
// others changed nothing, returns the first result and writes nothing,
// whichever of the documents moved since.
func TestUnchangedRepeat(t *testing.T) {
	for name, c := range map[string]struct {
		a, b  string // the titles the commit writes
		moved []string
	}{
		"first unchanged, none moved":  {"t", "new", nil},
		"first unchanged, it moved":    {"t", "new", []string{"posts/a"}},
		"first unchanged, other moved": {"t", "new", []string{"posts/b"}},
		"first unchanged, both moved":  {"t", "new", []string{"posts/a", "posts/b"}},
		"last unchanged, it moved":     {"new", "t", []string{"posts/b"}},
		"last unchanged, both moved":   {"new", "t", []string{"posts/a", "posts/b"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _ := unchangedFixture(t)
			req := CommitRequest{IdempotencyKey: "k", Writes: []BatchWrite{retitle("posts/a", c.a), retitle("posts/b", c.b)}}
			first, err := f.api.Commit(t.Context(), alice, req)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range c.moved {
				f.title(t, p, "theirs")
			}
			head := f.head(t)
			again, err := f.api.Commit(t.Context(), alice, req)
			if err != nil {
				t.Fatal(err)
			}
			for i := range first.Writes {
				first.Writes[i].Revision, again.Writes[i].Revision = "", ""
			}
			if !reflect.DeepEqual(again, first) {
				t.Errorf("repeat:\n%+v\nwant\n%+v", again, first)
			}
			if h := f.head(t); h != head {
				t.Errorf("the repeat wrote: head %d, was %d", h, head)
			}
		})
	}
	t.Run("its version is gone from the log", func(t *testing.T) {
		f, va, _ := unchangedFixture(t)
		req := CommitRequest{IdempotencyKey: "k", Writes: []BatchWrite{retitle("posts/a", "t"), retitle("posts/b", "new")}}
		if _, err := f.api.Commit(t.Context(), alice, req); err != nil {
			t.Fatal(err)
		}
		f.title(t, "posts/a", "theirs")
		s, err := f.log.JS.Stream(t.Context(), scope.Stream())
		if err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteMsg(t.Context(), va); err != nil {
			t.Fatal(err)
		}
		again, err := f.api.Commit(t.Context(), alice, req)
		if err != nil || again.Writes[0].Version != va {
			t.Errorf("repeat: %+v %v, want version %d", again, err, va)
		}
	})
	t.Run("one write, changed and changed back", func(t *testing.T) {
		f, va, _ := unchangedFixture(t)
		kctx := WithIdempotencyKey(t.Context(), "w")
		first, err := f.api.Update(kctx, alice, "posts/a", map[string]any{"title": "one"}, nil, va, "")
		if err != nil {
			t.Fatal(err)
		}
		f.title(t, "posts/a", "two")
		f.title(t, "posts/a", "one")
		again, err := f.api.Update(kctx, alice, "posts/a", map[string]any{"title": "one"}, nil, ^uint64(0), "")
		if err != nil || again.Version != first.Version {
			t.Errorf("repeat: %+v %v, want version %d", again, err, first.Version)
		}
	})
	t.Run("nothing changed the first time", func(t *testing.T) {
		f, va, _ := unchangedFixture(t)
		req := CommitRequest{IdempotencyKey: "k", Writes: []BatchWrite{retitle("posts/a", "t")}}
		for range 2 {
			if res, err := f.api.Commit(t.Context(), alice, req); err != nil || res.Writes[0].Version != va {
				t.Errorf("%+v %v, want version %d", res, err, va)
			}
		}
	})
}

// A batch across shards is refused whether or not its writes change
// anything.
func TestUnchangedAcrossShards(t *testing.T) {
	f := setupSharded(t)
	paths := []string{"posts/a", otherShardPost(t)}
	versions := make([]uint64, 2)
	for i, p := range paths {
		r, err := f.api.Create(t.Context(), alice, p, post("alice", "private", false), "")
		if err != nil {
			t.Fatal(err)
		}
		versions[i] = r.Version
	}
	for i, p := range paths {
		r, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{retitle(p, "t")}})
		if err != nil || r.Writes[0].Version != versions[i] {
			t.Errorf("%s: %+v %v, want version %d", p, r, err, versions[i])
		}
	}
	if _, err := f.api.Commit(t.Context(), alice, CommitRequest{Writes: []BatchWrite{retitle(paths[0], "t"), retitle(paths[1], "t")}}); !errors.Is(err, ErrBadInput) {
		t.Errorf("across shards: %v, want a bad request", err)
	}
}
