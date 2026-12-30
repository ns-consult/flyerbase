package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// rulesEvery is how often the emulator looks for new rules.
const rulesEvery = 300 * time.Millisecond

// watchedRules is the ruleset in a directory, which can change at any time.
type watchedRules struct {
	mu      sync.Mutex
	dir     string
	eng     *rules.Engine
	lookups *ruledata.Imported // of an imported ruleset
	taken   string             // the stamp of the files that were read last
}

func loadRules(dir string) (*watchedRules, error) {
	taken := stamp(dir)
	rs, err := rules.LoadDir(dir)
	if err != nil {
		return nil, err
	}
	return &watchedRules{dir: dir, eng: rules.New(rs), taken: taken}, nil
}

// stamp is another one after each change to a file in dir.
func stamp(dir string) string {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err.Error()
	}
	var b strings.Builder
	for _, f := range files {
		if fi, err := os.Stat(dir + "/" + f.Name()); err == nil {
			fmt.Fprintln(&b, f.Name(), fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

// follow takes new rules until ctx ends. An import writes one file after the
// other, so they are read once nothing has changed since the last look.
func (w *watchedRules) follow(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	last := w.taken
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		w.mu.Lock()
		dir := w.dir
		w.mu.Unlock()
		now := stamp(dir)
		if now == last && now != w.taken {
			w.mu.Lock()
			w.taken = now
			w.mu.Unlock()
			w.reload(ctx)
		}
		last = now
	}
}

func (w *watchedRules) reload(ctx context.Context) {
	w.mu.Lock()
	dir := w.dir
	lookups := w.lookups
	w.mu.Unlock()
	rs, err := rules.LoadDir(dir)
	if err == nil && lookups != nil {
		err = lookups.Add(dir)
	}
	if err != nil {
		slog.WarnContext(ctx, "the new rules can't be read, so the old ones stay", "dir", dir, "err", err)
		return
	}
	if old := w.eng.Use(rs); old.Revision != rs.Revision {
		slog.InfoContext(ctx, "new rules", "dir", dir, "revision", rs.Revision)
	}
}

// take loads the ruleset in dir and makes it the live one. lookups, if
// set, learns the new collections first, so get() and exists() see them.
func (w *watchedRules) take(ctx context.Context, dir string) error {
	rs, err := rules.LoadDir(dir)
	if err != nil {
		return err
	}
	w.mu.Lock()
	lookups := w.lookups
	w.mu.Unlock()
	if lookups != nil {
		if err := lookups.Add(dir); err != nil {
			return err
		}
	}
	w.eng.Use(rs)
	w.mu.Lock()
	w.dir = dir
	w.taken = stamp(dir)
	w.mu.Unlock()
	slog.InfoContext(ctx, "new rules", "dir", dir, "revision", rs.Revision)
	return nil
}
