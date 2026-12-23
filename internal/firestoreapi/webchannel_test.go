package firestoreapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A WebChannel session opened on one replica is served by it when its
// later requests reach another replica (#324): the session id names the
// replica, and the other one forwards to it. Without peers the other
// replica doesn't know the session, and an id that names an address
// outside the peers is never forwarded.
func TestWebChannelAcrossReplicas(t *testing.T) {
	for _, peers := range []bool{true, false} {
		t.Run(map[bool]string{true: "peers", false: "alone"}[peers], func(t *testing.T) {
			s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, replica2: true, peers: peers})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			c := client(t, s)
			if _, err := c.Doc("cities/sf").Set(ctx, map[string]any{"name": "SF"}); err != nil {
				t.Fatal(err)
			}
			db := "projects/" + testProject + "/databases/(default)"
			channel := "/google.firestore.v1.Firestore/Listen/channel"
			target := func(id int, doc string) string {
				b, _ := json.Marshal(map[string]any{"database": db, "addTarget": map[string]any{
					"documents": map[string]any{"documents": []string{root + "/cities/" + doc}}, "targetId": id}})
				return string(b)
			}
			post := func(base, sid, msg string) (int, string) {
				form := url.Values{"count": {"1"}, "ofs": {"0"}, "req0___data__": {msg},
					"headers": {"Authorization:Bearer owner\r\n"}}
				q := url.Values{"VER": {"8"}, "RID": {"1"}, "CVER": {"22"}}
				if sid != "" {
					q.Set("SID", sid)
				}
				res, err := http.Post(base+channel+"?"+q.Encode(), "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = res.Body.Close() }()
				b, _ := io.ReadAll(res.Body)
				return res.StatusCode, string(b)
			}
			// poll reads the back channel once, as a long-polling client.
			poll := func(base, sid string) (int, string, []string) {
				q := url.Values{"VER": {"8"}, "RID": {"rpc"}, "SID": {sid}, "AID": {"0"}, "CI": {"1"}, "TYPE": {"xmlhttp"}}
				res, err := http.Get(base + channel + "?" + q.Encode())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = res.Body.Close() }()
				b, _ := io.ReadAll(res.Body)
				return res.StatusCode, string(b), res.Header.Values("Access-Control-Allow-Origin")
			}
			st, body := post(s.http.URL, "", target(2, "sf"))
			m := regexp.MustCompile(`\["c","([^"]+)"`).FindStringSubmatch(body)
			if st != 200 || m == nil {
				t.Fatalf("open: %d %s", st, body)
			}
			sid := m[1]
			st, body, origins := poll(s.http2.URL, sid)
			if !peers {
				if st != http.StatusBadRequest {
					t.Fatalf("back channel on the other replica without peers: %d %s, want 400", st, body)
				}
				return
			}
			if st != 200 || len(origins) != 1 {
				t.Fatalf("back channel on the other replica: %d %s, CORS %q", st, body, origins)
			}
			// Unacknowledged arrays come again on each poll.
			waitFor := func(want string) {
				deadline := time.Now().Add(10 * time.Second)
				for !strings.Contains(body, want) {
					if time.Now().After(deadline) {
						t.Fatalf("no %s on the back channel: %s", want, body)
					}
					_, body, _ = poll(s.http2.URL, sid)
				}
			}
			waitFor(`"stringValue":"SF"`)
			// A second target through the other replica reaches the session.
			if _, err := c.Doc("cities/la").Set(ctx, map[string]any{"name": "LA"}); err != nil {
				t.Fatal(err)
			}
			if st, b := post(s.http2.URL, sid, target(4, "la")); st != 200 {
				t.Fatalf("forward channel on the other replica: %d %s", st, b)
			}
			waitFor(`"stringValue":"LA"`)
			// An id that names an address outside the peers stays unknown.
			random, _, _ := strings.Cut(sid, "-")
			forged := random + "-" + hex.EncodeToString([]byte("127.0.0.1:1"))
			if st, body, _ := poll(s.http2.URL, forged); st != http.StatusBadRequest {
				t.Fatalf("forged session: %d %s, want 400", st, body)
			}
		})
	}
}
