package main

import (
	"errors"
	"fmt"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// checkShards refuses a shard count that is not a power of two, and the
// features that do not work on a sharded database yet (ADR-0013).
func checkShards(n int, iceberg bool) error {
	if _, err := (subject.Scope{Project: "x", Env: "x", Database: "x"}).Shards(n); err != nil {
		return fmt.Errorf("-shards: %w", err)
	}
	if n == 1 {
		return nil
	}
	if iceberg {
		return errors.New("-shards above 1 does not work with -iceberg yet: one table would take commits from every shard's archiver")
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
