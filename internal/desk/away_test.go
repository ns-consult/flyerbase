package desk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
)

// While the Data API is away, a call ends as one that the desk didn't answer: programs ask
// again after that, and end after a refusal.
func TestMCPWhileTheDataIsAway(t *testing.T) {
	w := itemWorld(t)
	to, err := url.Parse(w.url)
	if err != nil {
		t.Fatal(err)
	}
	var how atomic.Value // what happens to a request
	how.Store("")
	proxy := httputil.NewSingleHostReverseProxy(to)
	data := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch how.Load() {
		case "cut":
			panic(http.ErrAbortHandler)
		case "503":
			http.Error(rw, "not now", http.StatusServiceUnavailable)
		case "403":
			http.Error(rw, "permission denied", http.StatusForbidden)
		default:
			proxy.ServeHTTP(rw, r)
		}
	}))
	t.Cleanup(data.Close)
	d := &Desk{Data: as(data.URL, deskClaims), Now: w.now}
	srv := httptest.NewServer((&Server{Desk: d, DataURL: data.URL, Auth: caller.Authenticator{TrustPayloadHeader: true}, Version: "test"}).Handler())
	t.Cleanup(srv.Close)
	claims := oliviasClaude.claims()
	cs := connect(t, srv.URL, &claims)
	ask := func() (*mcp.CallToolResult, error) {
		return cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolStatus, Arguments: map[string]any{"problem": "auto"}})
	}
	for _, state := range []string{"cut", "503"} {
		how.Store(state)
		if res, err := ask(); err == nil || !strings.Contains(err.Error(), "try again in a few seconds") {
			t.Errorf("%s: %+v, %v, want an error that isn't the tool's", state, res, err)
		}
	}
	// A part of what these write may be there already, so nobody should just ask again.
	how.Store("503")
	refused(t, cs, ToolRelease, map[string]any{"task": "a1", "why": WhyStopped}, "data api: 503")
	how.Store("403")
	if res, err := ask(); err != nil || !res.IsError {
		t.Errorf("the data api refuses: %+v, %v, want a refusal", res, err)
	}
	how.Store("")
	if res, err := ask(); err != nil || res.IsError {
		t.Errorf("it is back: %+v, %v", res, err)
	}
	data.Close()
	if res, err := ask(); err == nil {
		t.Errorf("nothing listens there: %+v, want an error that isn't the tool's", res)
	}
}
