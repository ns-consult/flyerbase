package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	slatedb "slatedb.io/slatedb-go/uniffi"
)

// Slate is a projection over SlateDB. A document is one key,
// "d/{path}", whose value is the stored row as JSON; "m/applied" holds the
// last applied log sequence. One materializer batch is one WriteBatch, so
// the documents and the applied position change together, as they do in
// one Postgres transaction.
type Slate struct {
	store *slatedb.ObjectStore
	db    *slatedb.Db
}

// Row is a stored document.
type Row struct {
	Data    json.RawMessage `json:"data"`
	Seq     uint64          `json:"seq"`
	Deleted bool            `json:"deleted,omitempty"`
}

var appliedKey = []byte("m/applied")

// OpenSlate opens (or creates) the database at path in the object store at
// url and reports how long the open took.
func OpenSlate(url string, opts map[string]string, path string) (*Slate, time.Duration, error) {
	start := time.Now()
	store, err := slatedb.ObjectStoreResolveWithOptions(url, opts)
	if err != nil {
		return nil, 0, err
	}
	b := slatedb.NewDbBuilder(path, store)
	defer b.Destroy()
	db, err := b.Build()
	if err != nil {
		store.Destroy()
		return nil, 0, err
	}
	return &Slate{store: store, db: db}, time.Since(start), nil
}

// Close shuts the database down, flushing what it holds in memory.
func (s *Slate) Close() error {
	err := s.db.Shutdown()
	s.db.Destroy()
	s.store.Destroy()
	return err
}

// Apply writes one batch. With durable it waits until the batch is in
// object storage; otherwise it returns once SlateDB holds it in memory
// (it reaches storage at the next flush, every 100 ms by default). The
// commit log is the source of truth, so a projection could apply without
// waiting and record the applied position only once it is durable.
func (s *Slate) Apply(docs []Doc, applied uint64, durable bool) error {
	wb := slatedb.NewWriteBatch()
	defer wb.Destroy()
	for _, d := range docs {
		k := []byte("d/" + d.Path)
		if d.Deleted {
			if err := wb.Delete(k); err != nil {
				return err
			}
			continue
		}
		v, err := json.Marshal(Row{Data: d.Data, Seq: d.Seq})
		if err != nil {
			return err
		}
		if err := wb.Put(k, v); err != nil {
			return err
		}
	}
	if err := wb.Put(appliedKey, binary.BigEndian.AppendUint64(nil, applied)); err != nil {
		return err
	}
	h, err := s.db.Write(wb)
	if err != nil {
		return err
	}
	defer h.Destroy()
	if durable {
		return h.AwaitDurable()
	}
	return nil
}

// Get reads one document.
func (s *Slate) Get(path string) (Row, bool, error) {
	v, err := s.db.Get([]byte("d/" + path))
	if err != nil || v == nil {
		return Row{}, false, err
	}
	var r Row
	return r, true, json.Unmarshal(*v, &r)
}

// Applied is the last applied log sequence.
func (s *Slate) Applied() (uint64, error) {
	v, err := s.db.Get(appliedKey)
	if err != nil || v == nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(*v), nil
}

// QueryEq returns the documents of collection whose top-level field equals
// value. There is no index: it scans the collection's key range and
// filters in Go, which is all a key-value projection gives without
// maintaining index keys itself.
func (s *Slate) QueryEq(collection, field string, value any) (int, error) {
	prefix := "d/" + collection + "/"
	// Cache the blocks and read ahead: without it every cold scan fetches
	// each block again, one object store request at a time.
	it, err := s.db.ScanPrefixWithOptions([]byte(prefix), slatedb.KeyRange{}, slatedb.ScanOptions{
		DurabilityFilter: slatedb.DurabilityLevelMemory, ReadAheadBytes: 4 << 20, CacheBlocks: true, MaxFetchTasks: 8})
	if err != nil {
		return 0, err
	}
	defer it.Destroy()
	want := fmt.Sprint(value)
	n := 0
	for {
		kvs, err := it.NextBatch(256)
		if err != nil {
			return 0, err
		}
		if len(kvs) == 0 {
			return n, nil
		}
		for _, kv := range kvs {
			if strings.Contains(string(kv.Key[len(prefix):]), "/") {
				continue // a subcollection's document
			}
			var r struct {
				Data map[string]any `json:"data"`
			}
			if err := json.Unmarshal(kv.Value, &r); err != nil {
				return 0, err
			}
			if fmt.Sprint(r.Data[field]) == want {
				n++
			}
		}
	}
}

// ReaderLag opens a read-only DbReader on the same database, as a second
// flyerbase-data replica would (SlateDB has one writer), writes batches on
// the writer and reports how long each takes to become visible to the
// reader. The reader only sees what reached object storage.
func (s *Slate) ReaderLag(url string, opts map[string]string, path string, n int, pollMs uint64, next func(i int) ([]Doc, uint64)) (*stats, error) {
	store, err := slatedb.ObjectStoreResolveWithOptions(url, opts)
	if err != nil {
		return nil, err
	}
	defer store.Destroy()
	b := slatedb.NewDbReaderBuilder(path, store)
	defer b.Destroy()
	if err := b.WithOptions(slatedb.ReaderOptions{ManifestPollIntervalMs: pollMs, CheckpointLifetimeMs: 600_000, MaxMemtableBytes: 64 << 20}); err != nil {
		return nil, err
	}
	r, err := b.Build()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Shutdown(); r.Destroy() }()
	var st stats
	for i := range n {
		docs, applied := next(i)
		t := time.Now()
		if err := s.Apply(docs, applied, false); err != nil {
			return nil, err
		}
		for {
			v, err := r.Get(appliedKey)
			if err != nil {
				return nil, err
			}
			if v != nil && binary.BigEndian.Uint64(*v) >= applied {
				break
			}
			if time.Since(t) > 30*time.Second {
				return nil, fmt.Errorf("reader never saw %d", applied)
			}
			time.Sleep(2 * time.Millisecond)
		}
		st.add(time.Since(t))
	}
	return &st, nil
}
