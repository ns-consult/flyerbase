package main

import (
	"errors"
	"fmt"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// checkShards refuses a shard count that is not a power of two, and the
// features that still read one stream per database (ADR-0013 follow-ups).
func checkShards(n int, archive, vectors bool) error {
	if _, err := (subject.Scope{Project: "x", Env: "x", Database: "x"}).Shards(n); err != nil {
		return fmt.Errorf("-shards: %w", err)
	}
	if n == 1 {
		return nil
	}
	switch {
	case archive:
		return errors.New("-shards above 1 does not work with -archive yet: the archiver reads one stream")
	case vectors:
		return errors.New("-shards above 1 does not work with -vectors yet: the vector indexer reads one stream")
	}
	return nil
}
