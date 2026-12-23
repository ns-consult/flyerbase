package dataapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFullLogStatus(t *testing.T) {
	full := fmt.Errorf("append: %w: insufficient resources", ErrFull)
	if got := Status(full); got != http.StatusInsufficientStorage {
		t.Fatalf("full log: %d, want 507", got)
	}
	// An earlier attempt that went unanswered may have committed: that
	// outranks the full log.
	if got := Status(fmt.Errorf("%w: %w", ErrUnknownOutcome, full)); got != http.StatusGatewayTimeout {
		t.Fatalf("unknown outcome then full: %d, want 504", got)
	}
	rec := httptest.NewRecorder()
	fail(rec, full)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusInsufficientStorage || body["outcome"] != nil {
		t.Fatalf("response %d %v", rec.Code, body)
	}
}
