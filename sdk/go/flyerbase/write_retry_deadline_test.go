package flyerbase_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

func TestWriteRetryDeadlineAtDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sent []time.Time
		rt := writeOnceRT{fn: func(_ *http.Request) (*http.Response, error) {
			sent = append(sent, time.Now())
			return writeOnceHTTPResp(http.StatusGatewayTimeout, `{"outcome":"unknown"}`), nil
		}}
		// A client may reuse the original headers. If it prepares them
		// again, the time spent doing so counts against the retry window.
		source := func(context.Context) (string, error) {
			if len(sent) > 0 {
				time.Sleep(91 * time.Second)
			}
			return "", nil
		}
		db := flyerbase.New("http://data.local", source, flyerbase.WithHTTPClient(&http.Client{Transport: rt}))
		_, err := db.Doc("orders/slow").Delete(t.Context())
		if !errors.Is(err, flyerbase.ErrUnknownOutcome) || len(sent) == 0 {
			t.Fatalf("sent %d requests, got %v, want an unresolved write", len(sent), err)
		}
		for _, at := range sent[1:] {
			if elapsed := at.Sub(sent[0]); elapsed > 90*time.Second {
				t.Fatalf("retry dispatched %v after first request, maximum is 90s", elapsed)
			}
		}
	})
}
