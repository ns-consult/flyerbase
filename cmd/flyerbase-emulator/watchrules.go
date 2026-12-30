package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// rulesEvery is how often the emulator looks for new rules.
const rulesEvery = 300 * time.Millisecond

// watchedRules is the ruleset in a directory, which can change at any time.
type watchedRules struct {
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
		now := stamp(w.dir)
		if now == last && now != w.taken {
			w.taken = now
			w.reload(ctx)
		}
		last = now
	}
}

func (w *watchedRules) reload(ctx context.Context) {
	rs, err := rules.LoadDir(w.dir)
	if err == nil && w.lookups != nil {
		err = w.lookups.Add(w.dir)
	}
	if err != nil {
		slog.WarnContext(ctx, "the new rules can't be read, so the old ones stay", "dir", w.dir, "err", err)
		return
	}
	if old := w.eng.Use(rs); old.Revision != rs.Revision {
		slog.InfoContext(ctx, "new rules", "dir", w.dir, "revision", rs.Revision)
	}
}
