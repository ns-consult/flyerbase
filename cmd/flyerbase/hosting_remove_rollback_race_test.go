package main

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
)

// rollbackRaceStore wraps the blob store for a rollback command so a concurrent
// removal can run while rollback fetches the previous release's manifest, after
// rollback has already read the channel's current pointer.
type rollbackRaceStore struct {
	*removalsStore
	once  sync.Once
	onGet func(key string)
}

func (s *rollbackRaceStore) Get(ctx context.Context, key string) ([]byte, error) {
	if s.onGet != nil {
		s.onGet(key)
	}
	return s.removalsStore.Get(ctx, key)
}

// A rollback without a release reads the channel to find its previous release
// and then fetches that release's manifest from the store. If a concurrent
// remove takes the channel down in between, only the remove may succeed: the
// rollback must fail and must not undo the removal.
func TestHostingRemoveBeatsConcurrentRollback(t *testing.T) {
	r := newRemovals(t)
	site, channel := r.name(), r.name()
	firstText, secondText := r.text("first"), r.text("second")
	r.deploy(site, channel, firstText)
	first := r.channels(site)[channel]
	r.deploy(site, channel, secondText)
	web := r.server()
	r.serves(web, r.at(site, channel), secondText)

	var (
		triggered bool
		removeErr error
	)
	manifestKey := r.env.ManifestKey(site, first)
	store := &rollbackRaceStore{removalsStore: r.blobs}
	store.onGet = func(key string) {
		if key == manifestKey {
			store.once.Do(func() {
				triggered = true
				_, removeErr = r.run("remove", site, channel)
			})
		}
	}

	var out bytes.Buffer
	err := hostingCmd([]string{"rollback", site, channel, "-nats", r.nats, "-project", r.env.Project, "-env", r.env.Env}, &out, store)
	if !triggered {
		t.Fatal("rollback did not read the previous release's manifest")
	}
	if removeErr != nil {
		t.Fatalf("remove %s %s: %v", site, channel, removeErr)
	}
	if err == nil {
		t.Fatalf("rollback %s %s succeeded (%q) after concurrent remove; channel events are %v", site, channel, strings.TrimSpace(out.String()), r.kept(site, channel))
	}
	if got := r.kept(site, channel); !slices.Equal(got, []string{"released", "released", "removed"}) {
		t.Fatalf("channel events are %v, want [released released removed]", got)
	}
	r.has(site)
	r.down(web, r.at(site, channel), secondText)
}
