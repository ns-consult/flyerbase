package main

import (
	"net/http"
	"strings"
	"testing"
)

// A path can have anything in it, also the words of another refusal. Only a
// batch over several shards is one for the flag -shards.
func TestLoadAFileRefusedInWordsOfAnother(t *testing.T) {
	const hint = "-shards must be the database's shard count"
	for _, c := range []struct {
		status int
		words  string
		want   bool
	}{
		{http.StatusForbidden, "write 0 (notes/batch spans shards): permission denied", false},
		{http.StatusBadRequest, "bad request: notes/batch spans shards: the title is too long", false},
		{http.StatusBadRequest, "bad request: batch spans shards: a/1 is in shard 0, a/2 in shard 1", true},
	} {
		s := loadShardsNewStore(t, 1)
		s.refuse = func(int, []string) (int, string) { return c.status, c.words }
		r := s.load(t, keepTypesFile(t, loadDataLines(t, []loadDataDoc{{path: "notes/batch spans shards", data: map[string]any{"a": "b"}}})))
		if r.exit == 0 || !strings.Contains(r.stderr, "HTTP") && !strings.Contains(r.stderr, c.words) {
			t.Errorf("%q: exit %d, %s", c.words, r.exit, r.stderr)
		}
		if got := strings.Contains(r.stderr, hint); got != c.want {
			t.Errorf("%q: it names -shards: %v, want %v\n%s", c.words, got, c.want, r.stderr)
		}
	}
}
