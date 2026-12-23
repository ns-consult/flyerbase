package flyerbase_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

func TestSearch(t *testing.T) {
	spec := filepath.Join(t.TempDir(), "vectors.json")
	if err := os.WriteFile(spec, []byte(`[{"collection":"posts","fields":["title"],"model":"embeddings","dimensions":64}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	url := emulator(t, "-vectors", spec)
	ctx := context.Background()
	db := flyerbase.New(url, token("se"))
	posts := db.Collection("posts")
	var last int64
	for id, title := range map[string]string{"s1": "jazz night downtown", "s2": "quarterly tax filing"} {
		p := post("se")
		p["title"] = title
		w, err := posts.Doc(id).Create(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		last = max(last, w.Version)
	}
	// The vector index follows the projection: poll until both are in.
	var res *flyerbase.SearchResult
	for range 100 {
		var err error
		if res, err = posts.Search(ctx, "jazz night", flyerbase.SearchLimit(5), flyerbase.SearchMinVersion(last)); err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) == 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(res.Hits) != 2 || res.Model == "" {
		t.Fatalf("%+v", res)
	}
	if h := res.Hits[0]; h.Path != "posts/s1" || !h.Exists || h.Data["title"] != "jazz night downtown" || h.Distance > res.Hits[1].Distance {
		t.Fatalf("nearest %+v %v, then %+v", h.Snapshot, h.Distance, res.Hits[1])
	}
}
