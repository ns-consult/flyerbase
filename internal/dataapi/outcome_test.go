package dataapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nats-io/nats.go"

	"github.com/ns-consult/flyerbase/internal/commitlog"
)

// A client must be able to tell a write that certainly failed (retry it)
// from one that may have committed (read it back first).
func TestOutcomeStatuses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		status    int
		outcome   string
		retryHint string
	}{
		{"conflict", fmt.Errorf("%w: posts/a", ErrConflict), http.StatusConflict, "", ""},
		{"unknown", fmt.Errorf("%w: %w", commitlog.ErrUnknownOutcome, context.DeadlineExceeded), http.StatusGatewayTimeout, "unknown", ""},
		{"timeout", context.DeadlineExceeded, http.StatusGatewayTimeout, "", ""},
		{"busy", fmt.Errorf("append: %w", ErrBusy), http.StatusServiceUnavailable, "", "1"},
		{"no leader", fmt.Errorf("%w: %w", ErrBusy, nats.ErrNoResponders), http.StatusServiceUnavailable, "", "1"},
		{"busy after a lost reply", fmt.Errorf("%w: %w", ErrUnknownOutcome, ErrBusy), http.StatusGatewayTimeout, "unknown", ""},
		{"not committed", fmt.Errorf("%w: posts/a kept changing: %w", ErrNotCommitted, context.DeadlineExceeded), http.StatusServiceUnavailable, "", "1"},
		{"internal", errors.New("boom"), http.StatusInternalServerError, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			fail(w, tc.err)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d", w.Code, tc.status)
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if got, _ := body["outcome"].(string); got != tc.outcome {
				t.Errorf("outcome %q, want %q (%v)", got, tc.outcome, body)
			}
			if got := w.Header().Get("Retry-After"); got != tc.retryHint {
				t.Errorf("Retry-After %q, want %q", got, tc.retryHint)
			}
		})
	}
}
