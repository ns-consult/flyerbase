package realtime

import (
	"net/http"
	"net/url"
	"testing"
)

// documents=all without a limit has no limit in the rules either, so a rule
// that caps lists refuses it; and it is only for queries.
func TestListenAllDocuments(t *testing.T) {
	f := setup(t)
	f.gw.MaxDocuments = 45 // below the rule's cap of 50: it is not the limit that rules see
	for _, c := range []struct {
		params string
		want   int
	}{
		{"documents=all&query=" + url.QueryEscape(`{"collection":"posts"}`), http.StatusForbidden},
		{"documents=all&query=" + url.QueryEscape(`{"collection":"posts","limit":45}`), http.StatusOK},
		{"documents=all&query=" + url.QueryEscape(`{"collection":"posts","limit":46}`), http.StatusBadRequest},
		{"query=" + url.QueryEscape(`{"collection":"posts","limit":1001}`), http.StatusBadRequest},
		{"query=" + url.QueryEscape(`{"collection":"posts","nearest":{"field":"v","vector":[1],"measure":"cosine"}}`), http.StatusBadRequest},
		{"documents=some&query=" + url.QueryEscape(`{"collection":"posts"}`), http.StatusBadRequest},
		{"documents=all&doc=posts/p1", http.StatusBadRequest},
	} {
		if s := f.listen(t, "alice", c.params, ""); s.status != c.want {
			t.Errorf("%s: %d, want %d", c.params, s.status, c.want)
		}
	}
}
