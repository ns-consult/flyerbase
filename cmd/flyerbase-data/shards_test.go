package main

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/subject"
)

func TestCheckShards(t *testing.T) {
	for _, c := range []struct {
		n                int
		iceberg, vectors bool
		ok               bool
	}{
		{1, true, true, true},
		{4, false, false, true},
		{3, false, false, false},
		{0, false, false, false},
		{4, true, false, false},
		{4, false, true, false},
	} {
		if err := checkShards(c.n, c.iceberg, c.vectors); (err == nil) != c.ok {
			t.Errorf("checkShards(%d, iceberg=%v, vectors=%v) = %v", c.n, c.iceberg, c.vectors, err)
		}
	}
}

func TestShardList(t *testing.T) {
	s := subject.Scope{Project: "acme", Env: "dev", Database: "default"}
	if l := shardList(s, 1); len(l) != 1 || l[0].N != 0 {
		t.Errorf("one shard: %v", l)
	}
	if l := shardList(s, 4); len(l) != 4 || l[3].K != 3 || l[3].Stream() != "FB_ACME_DEV_DB_DEFAULT_S3" {
		t.Errorf("four shards: %v", l)
	}
}
