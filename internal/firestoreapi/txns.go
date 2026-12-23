package firestoreapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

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
	// Begin opens a transaction and returns its id.
	Begin(ctx context.Context) (string, error)
	// Reads returns what a transaction has read, or ErrNoTxn.
	Reads(ctx context.Context, id string) (map[string]uint64, error)
	// Saw adds reads; a path read before keeps its first version.
	Saw(ctx context.Context, id string, reads map[string]uint64) error
	// End forgets a transaction.
	End(ctx context.Context, id string) error
}

// ErrNoTxn is a transaction that was never opened, has ended or expired.
var ErrNoTxn = errors.New("transaction is not open")

func newTxnID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// memTxns is a TxnStore in memory, for one replica.
type memTxns struct {
	mu   sync.Mutex
	txns map[string]*memTxn
}

type memTxn struct {
	reads   map[string]uint64
	expires time.Time
}

func newMemTxns() *memTxns { return &memTxns{txns: map[string]*memTxn{}} }

func (m *memTxns) Begin(context.Context) (string, error) {
	id := newTxnID()
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, t := range m.txns {
		if now.After(t.expires) {
			delete(m.txns, k)
		}
	}
	m.txns[id] = &memTxn{reads: map[string]uint64{}, expires: now.Add(TxnTTL)}
	return id, nil
}

func (m *memTxns) get(id string) (*memTxn, error) {
	t, ok := m.txns[id]
	if !ok || time.Now().After(t.expires) {
		return nil, ErrNoTxn
	}
	return t, nil
}

func (m *memTxns) Reads(_ context.Context, id string) (map[string]uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.get(id)
	if err != nil {
		return nil, err
	}
	return maps.Clone(t.reads), nil
}

func (m *memTxns) Saw(_ context.Context, id string, reads map[string]uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, err := m.get(id)
	if err != nil {
		return err
	}
	for p, v := range reads {
		if _, ok := t.reads[p]; !ok {
			t.reads[p] = v
		}
	}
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
func (n *NATSTxns) Begin(ctx context.Context) (string, error) {
	id := newTxnID()
	if _, err := n.kv.Create(ctx, id, []byte("{}")); err != nil {
		return "", err
	}
	return id, nil
}

func (n *NATSTxns) load(ctx context.Context, id string) (map[string]uint64, uint64, error) {
	e, err := n.kv.Get(ctx, id)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, 0, ErrNoTxn
	}
	if err != nil {
		return nil, 0, err
	}
	reads := map[string]uint64{}
	if err := json.Unmarshal(e.Value(), &reads); err != nil {
		return nil, 0, err
	}
	return reads, e.Revision(), nil
}

// Reads returns the entry's reads.
func (n *NATSTxns) Reads(ctx context.Context, id string) (map[string]uint64, error) {
	reads, _, err := n.load(ctx, id)
	return reads, err
}

// Saw updates the entry with compare-and-set, so concurrent reads of one
// transaction on different replicas all land.
func (n *NATSTxns) Saw(ctx context.Context, id string, reads map[string]uint64) error {
	for {
		cur, rev, err := n.load(ctx, id)
		if err != nil {
			return err
		}
		changed := false
		for p, v := range reads {
			if _, ok := cur[p]; !ok {
				cur[p] = v
				changed = true
			}
		}
		if !changed {
			return nil
		}
		b, _ := json.Marshal(cur)
		_, err = n.kv.Update(ctx, id, b, rev)
		var apiErr *jetstream.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence {
			continue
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
	id    string
	mu    sync.Mutex
	reads map[string]uint64
	added map[string]uint64
}

func (t *txn) saw(path string, version uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.reads[path]; !ok {
		t.reads[path] = version
		t.added[path] = version
	}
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

func (s *server) begin(ctx context.Context) ([]byte, *txn, error) {
	id, err := s.txns.Begin(ctx)
	if err != nil {
		return nil, nil, txnStatus(err)
	}
	b, _ := hex.DecodeString(id)
	return b, &txn{id: id, reads: map[string]uint64{}, added: map[string]uint64{}}, nil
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
	return &txn{id: k, reads: reads, added: map[string]uint64{}}, nil
}

// keep saves what a request read in its transaction.
func (s *server) keep(ctx context.Context, t *txn) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	added := maps.Clone(t.added)
	clear(t.added)
	t.mu.Unlock()
	if len(added) == 0 {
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
