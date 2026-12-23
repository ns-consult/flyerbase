package storage

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

func (f fixture) subjectCounts(t *testing.T) map[string]uint64 {
	t.Helper()
	ctx := context.Background()
	st, err := f.api.JS.Stream(ctx, "FB_DEMO_DEV_STORAGE")
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Info(ctx, jetstream.WithSubjectFilter(">"))
	if err != nil {
		t.Fatal(err)
	}
	return info.State.Subjects
}

// Owned finds alice's objects through their events and the store; Erase
// deletes each without rules and keeps only its deleted event.
func TestEraseOwned(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, up := range [][2]string{{"alice", "users/alice/a.gif"}, {"alice", "users/alice/sub/b.gif"},
		{"alice", "users/alice/old.gif"}, {"bob", "users/bob/c.gif"}, {"alicex", "users/alicex/d.gif"}} {
		if code, out := f.put(t, up[0], up[1], "image/gif", []byte("GIF89a "+up[1])); code != 201 {
			t.Fatalf("%v: %d %v", up, code, out)
		}
	}
	// A second upload of a.gif: two earlier events to scrub.
	if code, _ := f.put(t, "alice", "users/alice/a.gif", "image/gif", []byte("GIF89a again")); code != 201 {
		t.Fatal(code)
	}
	if code, _ := f.delete(t, "alice", "users/alice/old.gif"); code != 200 {
		t.Fatal(code)
	}
	// Copied in without an event.
	f.blobs.objs["uploads/users/alice/quiet.gif"] = memObj{data: []byte("GIF89a quiet"), ctype: "image/gif"}

	got, err := f.api.Owned(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range got {
		if o[0] != "uploads" {
			t.Errorf("bucket %q", o[0])
		}
		names = append(names, o[1])
	}
	slices.Sort(names)
	if want := []string{"users/alice/a.gif", "users/alice/old.gif", "users/alice/quiet.gif", "users/alice/sub/b.gif"}; !slices.Equal(names, want) {
		t.Fatalf("owned %v, want %v", names, want)
	}

	removed, deleted := 0, 0
	for _, o := range got {
		r, err := f.api.Erase(ctx, o[0], o[1], time.Second)
		if err != nil {
			t.Fatal(o, err)
		}
		removed += r.Removed
		if r.Deleted {
			deleted++
		}
	}
	// a.gif: 2 uploads; b.gif: 1; old.gif: upload (its delete stays); quiet: none.
	if deleted != 3 || removed != 4 {
		t.Errorf("deleted %d, removed %d events; want 3 and 4", deleted, removed)
	}
	for k := range f.blobs.objs {
		if slices.Contains([]string{"uploads/users/alice/a.gif", "uploads/users/alice/sub/b.gif", "uploads/users/alice/quiet.gif"}, k) {
			t.Errorf("%s still stored", k)
		}
	}
	counts := f.subjectCounts(t)
	for subj, n := range counts {
		if n != 1 && !slices.Contains([]string{"fb.demo.dev.bucket.uploads.obj.users.bob.c~2Egif"}, subj) {
			t.Errorf("%s keeps %d events", subj, n)
		}
	}
	if len(counts) != 6 { // a, b, old, quiet, bob's c, alicex's d
		t.Errorf("subjects %v", counts)
	}
	if again, err := f.api.Owned(ctx, "alice"); err != nil || len(again) != 4 { // the deleted events remain
		t.Errorf("owned again: %v %v", again, err)
	}
	if r, err := f.api.Erase(ctx, "uploads", "users/alice/a.gif", time.Second); err != nil || r.Deleted || r.Removed != 0 {
		t.Errorf("erase again: %+v %v", r, err)
	}
}

// A durable reader that has not passed the object's events holds the scrub
// back; the bytes are already gone.
func TestEraseWaitsForReaders(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if code, _ := f.put(t, "alice", "users/alice/a.gif", "image/gif", []byte("GIF89a")); code != 201 {
		t.Fatal(code)
	}
	if _, err := f.api.JS.CreateConsumer(ctx, "FB_DEMO_DEV_STORAGE", jetstream.ConsumerConfig{Durable: "trigger", AckPolicy: jetstream.AckExplicitPolicy}); err != nil {
		t.Fatal(err)
	}
	r, err := f.api.Erase(ctx, "uploads", "users/alice/a.gif", 200*time.Millisecond)
	if !errors.Is(err, ErrReadersBehind) || !r.Deleted {
		t.Fatalf("erase with a reader behind: %+v %v", r, err)
	}
	if n := f.subjectCounts(t)["fb.demo.dev.bucket.uploads.obj.users.alice.a~2Egif"]; n != 2 {
		t.Errorf("%d events, want both kept", n)
	}
}
