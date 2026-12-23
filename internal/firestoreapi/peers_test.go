package firestoreapi

import (
	"context"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A session whose replica is gone gets the same answer as one this replica
// never knew, so the SDK opens a new session instead of failing the stream.
func TestWebChannelOwnerGone(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	_ = l.Close()
	wc := newWebChannel(nil, "127.0.0.1:1", func(context.Context) ([]string, error) {
		return []string{"127.0.0.1:1", dead}, nil
	})
	sid := "abc-" + hex.EncodeToString([]byte(dead))
	r := httptest.NewRequest(http.MethodGet, "/google.firestore.v1.Firestore/Listen/channel?SID="+sid, nil)
	w := httptest.NewRecorder()
	w.Header().Set("Access-Control-Allow-Origin", "http://app.test")
	if !wc.forward(w, r, sid) {
		t.Fatal("not forwarded to the listed owner")
	}
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Unknown SID") {
		t.Fatalf("owner gone: %d %q, want 400 Unknown SID", w.Code, w.Body.String())
	}
	if got := w.Header().Values("Access-Control-Allow-Origin"); len(got) != 1 || got[0] != "http://app.test" {
		t.Fatalf("owner gone: CORS %q, want this replica's", got)
	}
}
