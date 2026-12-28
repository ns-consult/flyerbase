package main

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Another database in the same project and environment whose stream name looks
// like a further shard of this one (d and d-s2, or d and d-s3) is a different
// database, not more shards of d.
func TestDataHistoryShardNames(t *testing.T) {
	// A 1-shard database d-s2 uses stream FB_..._DB_<D>_S2, which is not shard 2
	// of a 2-shard database d.
	h := newHistoryLog(t, 2)
	path := historyWord("c") + "/" + historyWord("")
	first := h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a"}, data: `{"new":{"a":1}}`})
	second := h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"a"}, data: `{"old":{"a":1},"new":{"a":2}}`})

	s2 := h.scope
	s2.Database = h.scope.Database + "-s2"
	logs2, err := commitlog.NewSharded(h.js, s2, 1, 20*time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := logs2.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	h.lists(path, false, first, second)
	h.shows(path, first, "{\n  \"a\": 1\n}\n", "")

	// A 1-shard database d-s3 uses stream FB_..._DB_<D>_S3, which is not shard 3
	// of a 2-shard database d, so -shards 4 still has no log for d.
	h2 := newHistoryLog(t, 2)
	coll := historyWord("c")
	var p0 string
	for {
		p := coll + "/" + historyWord("")
		k, err := subject.ShardOf(p, 4)
		if err != nil {
			t.Fatal(err)
		}
		if k == 0 {
			p0 = p
			break
		}
	}
	w := h2.write(p0, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a"}, data: `{"new":{"a":1}}`})
	s3 := h2.scope
	s3.Database = h2.scope.Database + "-s3"
	logs3, err := commitlog.NewSharded(h2.js, s3, 1, 20*time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := logs3.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	base := []string{"history", "-nats", h2.url, "-project", h2.scope.Project, "-env", h2.scope.Env, "-database", h2.scope.Database, "-shards", "4", p0}
	for _, more := range [][]string{nil, {"-version", strconv.FormatUint(w.version, 10)}} {
		r := historyDo(t, append(append([]string{}, base...), more...)...)
		r.refused(t, h2.scope.Project, h2.scope.Env, h2.scope.Database)
		if r.err != nil && strings.Contains(r.err.Error(), "was never there") {
			t.Errorf("%v\nthere is no 4-shard log for %s", r, h2.scope.Database)
		}
	}
}
