package firestoreapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TxnTTL is how long a transaction stays open, as in Firestore, where an
// unfinished transaction expires after 270 seconds.
const TxnTTL = 270 * time.Second

// TxnStore keeps open transactions: what each has read, at which version,
// which the Data API checks at commit. With more than one replica of the
// service, every replica must share it (NATSTxns), because a client may
// read on one replica and commit on another.
type TxnStore interface {
	// Begin opens a transaction and returns its id, which says whether it is
	// a read-only one.
	Begin(ctx context.Context, readOnly bool) (string, error)
	// Reads returns what a transaction has read, or ErrNoTxn.
	Reads(ctx context.Context, id string) (TxnReads, error)
	// Saw adds reads; a path read before keeps its first version.
	Saw(ctx context.Context, id string, reads TxnReads) error
	// End forgets a transaction.
	End(ctx context.Context, id string) error
}

// ErrNoTxn is a transaction that was never opened, has ended or expired.
var ErrNoTxn = errors.New("transaction is not open")

// TxnReads is what a transaction has read.
type TxnReads struct {
	// Docs are documents' versions by path.
	Docs map[string]uint64 `json:"docs"`
	// Queries are fbQueryReads, as the Data API takes them.
	Queries []json.RawMessage `json:"queries"`
}

// add adds more to r, and reports whether that changed it.
func (r *TxnReads) add(more TxnReads) bool {
	changed := len(more.Queries) > 0
	if r.Docs == nil {
		r.Docs = map[string]uint64{}
	}
	for p, v := range more.Docs {
		if _, ok := r.Docs[p]; !ok {
			r.Docs[p] = v
			changed = true
		}
	}
	r.Queries = append(r.Queries, more.Queries...)
	return changed
}

// clone is a copy that add may change.
func (r *TxnReads) clone() TxnReads {
	return TxnReads{Docs: maps.Clone(r.Docs), Queries: slices.Clone(r.Queries)}
}

// txnIDLen is a transaction id's length. A read-only transaction's has another
// byte.
const txnIDLen = 12

func newTxnID(readOnly bool) string {
	b := make([]byte, txnIDLen, txnIDLen+1)
	_, _ = rand.Read(b)
	if readOnly {
		b = append(b, 1)
	}
	return hex.EncodeToString(b)
}

// memTxns is a TxnStore in memory, for one replica.
type memTxns struct {
	mu   sync.Mutex
	txns map[string]*memTxn
}

type memTxn struct {
	reads   TxnReads
	expires time.Time
}

func newMemTxns() *memTxns { return &memTxns{txns: map[string]*memTxn{}} }

func (m *memTxns) Begin(_ context.Context, readOnly bool) (string, error) {
	id := newTxnID(readOnly)
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, t := range m.txns {
		if now.After(t.expires) {
			delete(m.txns, k)
		}
	}
	m.txns[id] = &memTxn{expires: now.Add(TxnTTL)}
	return id, nil
}

func (m *memTxns) get(id string) (*memTxn, error) {
	t, ok := m.txns[id]
	if !ok || time.Now().After(t.expires) {
		return nil, ErrNoTxn
	}
	return t, nil
}

func (m *memTxns) Reads(_ context.Context, id string) (TxnReads, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.get(id)
	if err != nil {
		return TxnReads{}, err
	}
	return t.reads.clone(), nil
}

func (m *memTxns) Saw(_ context.Context, id string, reads TxnReads) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.get(id)
	if err != nil {
		return err
	}
	t.reads.add(reads)
	return nil
}

func (m *memTxns) End(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.txns, id)
	return nil
}

// NATSTxns is a TxnStore in a NATS JetStream key-value bucket, shared by
// every replica. Entries expire after TxnTTL.
type NATSTxns struct{ kv jetstream.KeyValue }

// NewNATSTxns opens (or creates) the bucket.
func NewNATSTxns(ctx context.Context, js jetstream.JetStream, bucket string) (*NATSTxns, error) {
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:      bucket,
		Description: "open Firestore transactions of flyerbase-firestore",
		TTL:         TxnTTL,
		History:     1,
	})
	if err != nil {
		return nil, fmt.Errorf("transactions bucket %s: %w", bucket, err)
	}
	return &NATSTxns{kv: kv}, nil
}

// Begin creates the transaction's entry.
func (n *NATSTxns) Begin(ctx context.Context, readOnly bool) (string, error) {
	id := newTxnID(readOnly)
	if _, err := n.kv.Create(ctx, id, []byte("{}")); err != nil {
		return "", err
	}
	return id, nil
}

// load reads an entry. One without queries is the documents alone, as every
// entry was before there were queries: while an update of the service rolls out,
// a replica of before fails on a transaction with queries rather than commit it
// without them.
func (n *NATSTxns) load(ctx context.Context, id string) (TxnReads, uint64, error) {
	e, err := n.kv.Get(ctx, id)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return TxnReads{}, 0, ErrNoTxn
	}
	if err != nil {
		return TxnReads{}, 0, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(e.Value(), &fields); err != nil {
		return TxnReads{}, 0, err
	}
	var reads TxnReads
	if _, ok := fields["queries"]; ok { // no document's path
		err = json.Unmarshal(e.Value(), &reads)
	} else {
		err = json.Unmarshal(e.Value(), &reads.Docs)
	}
	return reads, e.Revision(), err
}

// Reads returns the entry's reads.
func (n *NATSTxns) Reads(ctx context.Context, id string) (TxnReads, error) {
	reads, _, err := n.load(ctx, id)
	return reads, err
}

// Saw updates the entry with compare-and-set, so concurrent reads of one
// transaction on different replicas all land.
func (n *NATSTxns) Saw(ctx context.Context, id string, reads TxnReads) error {
	for {
		cur, rev, err := n.load(ctx, id)
		if err != nil {
			return err
		}
		if !cur.add(reads) {
			return nil
		}
		var b []byte
		if len(cur.Queries) > 0 {
			b, _ = json.Marshal(cur)
		} else {
			b, _ = json.Marshal(cur.Docs)
		}
		_, err = n.kv.Update(ctx, id, b, rev)
		var apiErr *jetstream.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence {
			continue
		}
		if errors.Is(err, nats.ErrMaxPayload) {
			return status.Errorf(codes.InvalidArgument, "the transaction read too much: the paths and versions of its %d documents and its queries are above the largest message that NATS takes here (max_payload)", len(cur.Docs))
		}
		return err
	}
}

// End purges the entry.
func (n *NATSTxns) End(ctx context.Context, id string) error {
	err := n.kv.Purge(ctx, id)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	return err
}

// txn is an open transaction as one request sees it: what it had read
// when the request started, plus what the request reads, saved by keep.
type txn struct {
	id       string
	readOnly bool
	mu       sync.Mutex
	reads    TxnReads
	added    TxnReads
}

// maxTxnReads is the most documents that a transaction may read, the Data API's
// limit (dataapi.MaxReads). The read that goes over it fails, rather than the
// commit after all the work.
const maxTxnReads = 10_000

func (t *txn) saw(path string, version uint64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.reads.Docs[path]; !ok && len(t.reads.Docs) >= maxTxnReads {
		return status.Errorf(codes.InvalidArgument, "a transaction reads at most %d documents", maxTxnReads)
	}
	one := TxnReads{Docs: map[string]uint64{path: version}}
	if t.reads.add(one) {
		t.added.add(one)
	}
	return nil
}

// queried remembers one of the Data API's query results. A read-only transaction
// has no need to: it changes nothing that rests on the result, and the SDKs
// don't run it again.
func (t *txn) queried(q fbQuery, readAt uint64, positions []uint64, until string) error {
	if t == nil || t.readOnly {
		return nil
	}
	b, err := json.Marshal(fbQueryRead{fbQuery: q, ReadAt: readAt, Positions: positions, Until: until})
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	one := TxnReads{Queries: []json.RawMessage{b}}
	t.reads.add(one)
	t.added.add(one)
	return nil
}

// read is what the transaction has read, for its commit.
func (t *txn) read() (docs []fbRead, queries []json.RawMessage) {
	if t == nil {
		return nil, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for p, v := range t.reads.Docs {
		docs = append(docs, fbRead{Path: p, Version: v})
	}
	return docs, slices.Clone(t.reads.Queries)
}

func txnStatus(err error) error {
	if errors.Is(err, ErrNoTxn) {
		return status.Error(codes.InvalidArgument, ErrNoTxn.Error())
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Unavailable, err.Error())
}

func (s *server) begin(ctx context.Context, o *pb.TransactionOptions) ([]byte, *txn, error) {
	if o.GetReadOnly().GetReadTime() != nil {
		return nil, nil, errPastRead
	}
	readOnly := o.GetReadOnly() != nil
	id, err := s.txns.Begin(ctx, readOnly)
	if err != nil {
		return nil, nil, txnStatus(err)
	}
	b, _ := hex.DecodeString(id)
	return b, &txn{id: id, readOnly: readOnly}, nil
}

// txn loads the transaction a request names; nil without one.
func (s *server) txn(ctx context.Context, id []byte) (*txn, error) {
	if len(id) == 0 {
		return nil, nil
	}
	k := hex.EncodeToString(id)
	reads, err := s.txns.Reads(ctx, k)
	if err != nil {
		return nil, txnStatus(err)
	}
	return &txn{id: k, readOnly: len(id) > txnIDLen, reads: reads}, nil
}

// keep saves what a request read in its transaction.
func (s *server) keep(ctx context.Context, t *txn) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	added := t.added
	t.added = TxnReads{}
	t.mu.Unlock()
	if len(added.Docs)+len(added.Queries) == 0 {
		return nil
	}
	if err := s.txns.Saw(ctx, t.id, added); err != nil {
		return txnStatus(err)
	}
	return nil
}

func (s *server) end(ctx context.Context, id []byte) {
	if len(id) > 0 {
		_ = s.txns.End(ctx, hex.EncodeToString(id))
	}
}
