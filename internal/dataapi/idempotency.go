package dataapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
)

// HeaderIdempotencyKey names a write's idempotency key over HTTP. A commit
// may carry it in its body (CommitRequest.IdempotencyKey) instead.
//
// Keys are scoped to the caller. Callers without a token all share one
// scope, so their keys must be random and at least 32 characters.
//
// A client that does not know whether a write committed (a timeout, a lost
// connection, a 504 with outcome "unknown") repeats the same request with
// the same key. If the first one committed, the repeat writes nothing and
// returns the first one's result, whatever the document's state now; if it
// did not, the repeat is an ordinary write, and the first can no longer
// commit. That holds for commitlog.DedupeWindow (2 minutes) after the first
// attempt: settle within it.
const HeaderIdempotencyKey = "Idempotency-Key"

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,100}$`)

type idempotencyKey struct{}

// WithIdempotencyKey returns a context whose write (or commit) carries key.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKey{}, key)
}

func keyFrom(ctx context.Context) string {
	k, _ := ctx.Value(idempotencyKey{}).(string)
	return k
}

// minAnonymousKey is the shortest key a caller without a token may use.
// Keys are scoped to the caller, and every such caller is the same one, so
// a short or guessable key could meet another visitor's: the later write
// would be taken for a repeat of the earlier and get its result. 32
// characters is a random UUID or 128 bits in hex, as the SDKs send.
const minAnonymousKey = 32

func checkKey(p Principal, key string) error {
	if key == "" {
		return nil
	}
	if !keyPattern.MatchString(key) {
		return fmt.Errorf("%w: an idempotency key is 1 to 100 of A-Z a-z 0-9 . _ : -", ErrBadInput)
	}
	if p.AuthType == event.AuthUnauthenticated && len(key) < minAnonymousKey {
		return fmt.Errorf("%w: without a token, an idempotency key must be random and at least %d characters", ErrBadInput, minAnonymousKey)
	}
	return nil
}

// keyedMsgID is the log's deduplication id for write i of a request with
// key. It is scoped to the caller, so two callers' keys never collide.
func keyedMsgID(p Principal, key string, i int) string {
	h := sha256.Sum256([]byte(string(p.AuthType) + "\x00" + p.ID + "\x00" + key))
	return "k" + hex.EncodeToString(h[:16]) + ":" + strconv.Itoa(i)
}

// errRepeat stands for "the log took this write for a repeat" when asking
// settled for the committed write's result.
var errRepeat = errors.New("repeat of a committed write")

// storedResult is the result of the write committed at seq, as its first
// attempt would have returned it. Transform results are read back from the
// document; the ruleset revision is not kept, so it is empty.
func (a *API) storedResult(ctx context.Context, l *commitlog.Log, path string, seq uint64, ts []Transform) (WriteResult, error) {
	ev, err := l.Event(ctx, seq)
	if err != nil {
		return WriteResult{}, err
	}
	var results []any
	if len(ts) > 0 {
		var dd event.DocumentData
		_ = json.Unmarshal(ev.Data, &dd)
		results = make([]any, len(ts))
		for i, t := range ts {
			results[i], _ = lookupPath(dd.New, fieldSegs(t.Field))
		}
	}
	return WriteResult{Path: path, Version: a.apiVersion(path, seq), EventID: ev.ID, UpdateTime: ev.Time, TransformResults: results}, nil
}

// committed looks for the event an earlier attempt logged with msgID, after
// this one failed with err. If there is none, it returns err, or
// ErrUnknownOutcome if it could not tell.
func committed(ctx context.Context, l *commitlog.Log, path, msgID string, err error) (uint64, bool, error) {
	if errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrBadInput) {
		return 0, false, err
	}
	if ctx.Err() != nil {
		// No time left to look: an earlier attempt may have committed, so
		// the failure is not final.
		return 0, false, fmt.Errorf("%w: out of time to check whether an earlier attempt committed (after: %w)", ErrUnknownOutcome, err)
	}
	seq, ok, ferr := l.Committed(ctx, path, msgID)
	if ferr != nil {
		return 0, false, fmt.Errorf("%w: checking whether an earlier attempt committed: %w (after: %w)", ErrUnknownOutcome, ferr, err)
	}
	if !ok {
		return 0, false, err
	}
	return seq, true, nil
}

// settled reports whether a keyed write failed only because an earlier
// attempt with its key committed (its precondition or rules then see the
// document it wrote); then it returns that write's result.
func (a *API) settled(ctx context.Context, l *commitlog.Log, path, msgID string, ts []Transform, err error) (WriteResult, bool, error) {
	seq, ok, err := committed(ctx, l, path, msgID, err)
	if !ok {
		return WriteResult{}, false, err
	}
	r, rerr := a.storedResult(ctx, l, path, seq, ts)
	if rerr != nil {
		return WriteResult{}, false, fmt.Errorf("%w: %w", ErrUnknownOutcome, rerr)
	}
	return r, true, nil
}
