package main

import (
	"fmt"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// checkShards refuses a shard count that is not a power of two
// (ADR-0013).
func checkShards(n int) error {
	if _, err := (subject.Scope{Project: "x", Env: "x", Database: "x"}).Shards(n); err != nil {
		return fmt.Errorf("-shards: %w", err)
	}
	return nil
}

// shardList is the shards to run a per-stream worker for: one zero Shard
// for an unsharded database.
func shardList(s subject.Scope, n int) []subject.Shard {
	if n <= 1 {
		return []subject.Shard{{}}
	}
	all, err := s.Shards(n)
	if err != nil {
		return []subject.Shard{{}}
	}
	return all
}
