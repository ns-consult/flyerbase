package firestoreapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"testing"
	"time"
)

// A browser that went without saying so, as one that is closed or loses its
// network, leaves nothing behind: its session and stream end once it had no
// back channel for a while. One that listens or writes keeps its session.
func TestWebChannelSessionEndsWithItsBrowser(t *testing.T) {
	const idle = 300 * time.Millisecond
	wc := newWebChannel(&server{database: DefaultDatabase, fb: &fbClient{}}, "", nil)
	wc.idle = idle
	srv := httptest.NewServer(wc)
	defer srv.Close()
	channel := srv.URL + "/google.firestore.v1.Firestore/Listen/channel?VER=8"
	open := func(form url.Values) (string, *wcSession) {
		t.Helper()
		res, err := http.PostForm(channel+"&RID=1", form)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		m := regexp.MustCompile(`\["c","([^"]+)"`).FindStringSubmatch(string(b))
		if m == nil {
			t.Fatalf("open: %s", b)
		}
		return m[1], wc.get(m[1])
	}
	gone := func(what, sid string, sess *wcSession) {
		t.Helper()
		select {
		case <-sess.ctx.Done():
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the stream still runs", what)
		}
		if wc.get(sid) != nil {
			t.Errorf("%s: the session is still known", what)
		}
	}
	there := func(what, sid string, sess *wcSession) {
		t.Helper()
		if sess.ctx.Err() != nil || wc.get(sid) != sess {
			t.Fatalf("%s: the session has ended", what)
		}
	}

	sid, sess := open(nil)
	gone("never listened", sid, sess)

	sid, sess = open(nil)
	for range 6 {
		time.Sleep(idle / 2)
		res, err := http.PostForm(channel+"&RID=2&SID="+sid, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	there("writes only", sid, sess)
	// Two back channels, as when the client opens one before it gives up the
	// other: the session lasts as long as either.
	listen := func() context.CancelFunc {
		ctx, cancel := context.WithCancel(t.Context())
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, channel+"&RID=rpc&AID=0&SID="+sid, nil)
		sess.push(`["noop"]`) // so that the answer starts
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return func() { cancel(); _ = res.Body.Close() }
	}
	first, second := listen(), listen()
	time.Sleep(3 * idle)
	there("listens", sid, sess)
	first()
	time.Sleep(3 * idle)
	there("listens on the second", sid, sess)
	second()
	gone("closed", sid, sess)

	// A stream that ended by itself, whose client never came for the reason.
	sid, sess = open(url.Values{"count": {"1"}, "req0___data__": {"{"}})
	gone("refused", sid, sess)

	// More messages than the session takes at once don't hold the answer up.
	many := url.Values{"count": {"200"}}
	for i := range 200 {
		many.Set(fmt.Sprintf("req%d___data__", i), "{")
	}
	open(many)
}
