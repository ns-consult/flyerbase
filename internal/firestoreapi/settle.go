package firestoreapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A commit whose outcome is unknown (the connection broke, or the Data API
// answered 504 with "outcome": "unknown") is settled here before the SDK
// hears of it: the identical request is repeated with the same
// idempotency key until the Data API gives a definite answer. If the first
// attempt committed, the repeat returns its result and writes nothing;
// if it didn't, the repeat commits, and the first can no longer. So an SDK
// transaction runner, which runs the function again on UNKNOWN or
// DEADLINE_EXCEEDED, never applies a transaction twice (docs/data-api.md,
// "Repeating a write safely").

// outcomeUnknown is a failure after which the request may have done its
// work.
type outcomeUnknown struct{ st *status.Status }

func (e outcomeUnknown) Error() string { return e.st.Err().Error() }

// GRPCStatus is the code the call answers with if it stays unknown.
func (e outcomeUnknown) GRPCStatus() *status.Status { return e.st }

// settleFor stays inside the Data API's two minute deduplication window
// (commitlog.DedupeWindow), after which a repeat could commit twice.
var (
	settleFor  = 90 * time.Second
	settleWait = 100 * time.Millisecond
)

// newIdempotencyKey is a fresh key for one commit and its repeats.
func newIdempotencyKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "fs-" + hex.EncodeToString(b)
}

// settle runs attempt, repeating it while its outcome is unknown. If it
// stays unknown past settleFor, the call answers DEADLINE_EXCEEDED, which
// the Admin SDKs don't resend on their own.
func (c *fbClient) settle(ctx context.Context, attempt func() error) error {
	deadline := time.Now().Add(settleFor)
	wait := settleWait
	for {
		err := attempt()
		var u outcomeUnknown
		if !errors.As(err, &u) {
			return err
		}
		if ctx.Err() != nil {
			// The caller has gone; nobody hears the answer.
			return status.FromContextError(ctx.Err()).Err()
		}
		if time.Now().Add(wait).After(deadline) {
			return status.Error(codes.DeadlineExceeded, "the commit's outcome is unknown: "+u.st.Message())
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		}
		wait = min(2*wait, 2*time.Second)
	}
}
