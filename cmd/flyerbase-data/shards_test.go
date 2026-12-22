package main

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/subject"
)

func TestCheckShards(t *testing.T) {
	for n, ok := range map[int]bool{1: true, 4: true, 1024: true, 3: false, 0: false, 2048: false} {
		if err := checkShards(n); (err == nil) != ok {
			t.Errorf("checkShards(%d) = %v", n, err)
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
