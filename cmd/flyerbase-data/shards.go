package main

import (
	"errors"
	"fmt"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// checkShards refuses a shard count that is not a power of two, and the
// features that still read one stream per database (ADR-0013 follow-ups).
func checkShards(n int, iceberg, vectors bool) error {
	if _, err := (subject.Scope{Project: "x", Env: "x", Database: "x"}).Shards(n); err != nil {
		return fmt.Errorf("-shards: %w", err)
	}
	if n == 1 {
		return nil
	}
	switch {
	case iceberg:
		return errors.New("-shards above 1 does not work with -iceberg yet: one table would take commits from every shard's archiver")
	case vectors:
		return errors.New("-shards above 1 does not work with -vectors yet: the vector indexer reads one stream")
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
