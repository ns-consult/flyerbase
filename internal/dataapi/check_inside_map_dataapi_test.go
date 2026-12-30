package dataapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cedar "github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type checkInsideMapLogLoader struct {
	log *commitlog.Log
	m   *firestore.Manifest
}

func (l checkInsideMapLogLoader) Load(ctx context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
	var coll string
	for _, ti := range l.m.Types {
		if ti.Name == string(uid.Type) && ti.Collection != "" {
			coll = ti.Collection
			break
		}
	}
	if coll == "" {
		return nil, nil
	}
	ev, _, exists, err := l.log.Latest(ctx, coll+"/"+string(uid.ID))
	if err != nil || !exists {
		return nil, err
	}
	dd, err := ev.Document()
	if err != nil {
		return nil, err
	}
	return &rules.Loaded{
		Attrs:   dd.New,
		Parents: []cedar.EntityUID{cedar.NewEntityUID("Collection", cedar.String(coll))},
	}, nil
}

func checkInsideMapRand(prefix string) string {
	return fmt.Sprintf("%s%x", prefix, 1000+rand.Uint64N(900000))
}

func checkInsideMapPayloadHeader(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// TestCheckInsideMapDataAPI writes and reads documents through the Data API
// under rules that look into maps, and replays such requests.
func TestCheckInsideMapDataAPI(t *testing.T) {
	ann, ben, limit := checkInsideMapRand("ann_"), checkInsideMapRand("ben_"), 5+rand.IntN(20)
	src := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    function okAddress(a) { return a.keys().hasOnly(['street', 'city']) && a.street.size() <= %d; }
    match /teams/{id} { allow read, write: if true; }
    match /orders/{id} {
      allow create: if okAddress(request.resource.data.address);
      allow update: if okAddress(request.resource.data.address) && resource.data.address.street.size() > 1;
      allow get: if request.auth.uid in get(/databases/$(database)/documents/teams/$(resource.data.team)).data.members.keys();
      allow delete: if get(/databases/$(database)/documents/teams/$(resource.data.team)).data.tags.size() == 3
        && !('locked' in get(/databases/$(database)/documents/teams/$(resource.data.team)).data.keys());
    }
  }
}
`, limit)
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if r := res.Report; len(r.Issues) != 0 || r.Translated != r.Allows {
		t.Fatalf("expected clean translation, got %d/%d:\n%s", r.Translated, r.Allows, r.Markdown())
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: subject.Scope{Project: "acme", Env: "dev", Database: "default"}}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}

	eng := rules.New(rs)
	eng.Loader = checkInsideMapLogLoader{log: l, m: m}
	api := &dataapi.API{Log: l, Source: "//test/check-inside-map", TrustPayloadHeader: true, Rules: eng, Firestore: m}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: 15 * time.Second}

	sendPath := func(who map[string]any, method, urlPath string, body any) (int, string) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			r = bytes.NewReader(b)
		}
		reqCtx, reqCancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer reqCancel()
		req, err := http.NewRequestWithContext(reqCtx, method, srv.URL+urlPath, r)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if who != nil {
			req.Header.Set("X-Jwt-Payload", checkInsideMapPayloadHeader(t, who))
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	send := func(who map[string]any, method, docPath string, body any) (int, string) {
		t.Helper()
		return sendPath(who, method, "/v1/documents/"+docPath, body)
	}
	parseVersion := func(body string) uint64 {
		t.Helper()
		var wr dataapi.WriteResult
		if err := json.Unmarshal([]byte(body), &wr); err != nil {
			t.Fatalf("parse version from %q: %v", body, err)
		}
		return wr.Version
	}

	asAnn, asBen := map[string]any{"sub": ann}, map[string]any{"sub": ben}
	expect := func(about string, want int, st int, body string) string {
		t.Helper()
		if st != want {
			t.Errorf("%s: got %d %s, want %d", about, st, body, want)
		}
		return body
	}
	address := func(n int, more ...string) map[string]any {
		a := map[string]any{"street": strings.Repeat("s", n)}
		for _, k := range more {
			a[k] = "x"
		}
		return map[string]any{"address": a, "team": "t1"}
	}
	create := func(about string, want int, doc map[string]any) string {
		t.Helper()
		st, b := send(asAnn, http.MethodPost, "orders/"+checkInsideMapRand("o"), doc)
		return expect("create with "+about, want, st, b)
	}
	create("street and city", http.StatusCreated, address(limit, "city"))
	create("a street that is too long", http.StatusForbidden, address(limit+1, "city"))
	create("a name too many", http.StatusForbidden, address(limit, "city", "admin"))
	create("no street", http.StatusForbidden, map[string]any{"address": map[string]any{"city": "x"}})
	create("a street that is a number", http.StatusForbidden, map[string]any{"address": map[string]any{"street": 3}})
	create("an address that is a text", http.StatusForbidden, map[string]any{"address": "street"})
	create("an address that is a list", http.StatusForbidden, map[string]any{"address": []any{"street"}})
	create("no address", http.StatusForbidden, map[string]any{"team": "t1"})

	st, b := send(asAnn, http.MethodPost, "orders/one", address(2))
	version := parseVersion(expect("create orders/one", http.StatusCreated, st, b))
	st, b = send(nil, http.MethodPost, "orders/short", address(1))
	expect("create orders/short", http.StatusCreated, st, b)

	team := func(members, tags any, more ...string) {
		t.Helper()
		doc := map[string]any{"members": members, "tags": tags}
		for _, k := range more {
			doc[k] = true
		}
		st, b := send(asAnn, http.MethodPut, "teams/t1", doc)
		if st != http.StatusOK && st != http.StatusCreated {
			t.Fatalf("write the team: got %d %s", st, b)
		}
	}
	readCheck := func(who map[string]any, docPath string, version uint64) (int, string) {
		t.Helper()
		return sendPath(who, http.MethodPost, "/v1/transactions/commit", dataapi.CommitRequest{
			Reads: []dataapi.ReadVersion{{Path: docPath, Version: version}},
		})
	}
	read := func(about string, want int, who map[string]any) {
		t.Helper()
		st, b := readCheck(who, "orders/one", version)
		expect("read as "+about, want, st, b)
	}
	read("ann without a team", http.StatusForbidden, asAnn)
	team(map[string]any{ann: nil}, "ab")
	read("ann, a member", http.StatusOK, asAnn)
	read("ben, no member", http.StatusForbidden, asBen)
	read("a guest", http.StatusForbidden, nil)
	team([]any{ann}, "ab")
	read("ann with a list of members", http.StatusForbidden, asAnn)
	team(map[string]any{"x": map[string]any{ann: true}, ben: 1}, "ab")
	read("ann, further down", http.StatusForbidden, asAnn)
	read("ben, a member", http.StatusOK, asBen)

	update := func(about, id string, want int, doc map[string]any) {
		t.Helper()
		st, b := send(asBen, http.MethodPatch, "orders/"+id+"?updateMask=address", doc)
		expect("update to "+about, want, st, b)
	}
	update("a street that is too long", "one", http.StatusForbidden, address(limit+1))
	update("a name too many", "one", http.StatusForbidden, address(3, "admin"))
	update("a good address", "one", http.StatusOK, address(limit, "city"))
	update("a good address from one that is too short", "short", http.StatusForbidden, address(3, "city"))

	// What kind of value tags is changes from one request to the next.
	remove := func(about string, want int) {
		t.Helper()
		st, b := send(asBen, http.MethodDelete, "orders/one", nil)
		expect("delete with "+about, want, st, b)
	}
	for _, c := range []struct {
		about string
		tags  any
	}{
		{"a list of two", []any{"a", "b"}}, {"a list of four", []any{"a", 1, nil, "a"}}, {"a text of two", "ab"},
		{"a map of one", map[string]any{"a": "abc"}}, {"a number", 3}, {"null", nil}, {"a boolean", true},
	} {
		team(map[string]any{}, c.tags)
		remove(c.about, http.StatusForbidden)
	}
	team(map[string]any{}, []any{"a", 1, "a"}, "locked")
	remove("a list of three and a lock", http.StatusForbidden)
	team(map[string]any{}, []any{"a", 1, "a"})
	remove("a list of three", http.StatusOK)

	// Replaying requests gives the same answers.
	docs := func(tags any) map[string]map[string]any {
		return map[string]map[string]any{
			"teams/t1": {"members": map[string]any{ann: true}, "tags": tags}, "orders/two": address(2),
		}
	}
	for _, c := range []struct {
		about string
		c     dataapi.FirestoreCase
		want  bool
	}{
		{"get as a member", dataapi.FirestoreCase{UID: ann, Documents: docs("abc"), Get: "orders/two"}, true},
		{"get as somebody else", dataapi.FirestoreCase{UID: ben, Documents: docs("abc"), Get: "orders/two"}, false},
		{"create", dataapi.FirestoreCase{UID: ann, Writes: []dataapi.FirestoreWrite{{Op: "create", Path: "orders/x", Data: address(limit, "city")}}}, true},
		{"create with a street that is too long", dataapi.FirestoreCase{UID: ann, Writes: []dataapi.FirestoreWrite{{Op: "create", Path: "orders/x", Data: address(limit + 1)}}}, false},
		{"update", dataapi.FirestoreCase{UID: ann, Documents: docs("abc"), Writes: []dataapi.FirestoreWrite{{Op: "update", Path: "orders/two", Data: address(limit)}}}, true},
		{"update with a name too many", dataapi.FirestoreCase{UID: ann, Documents: docs("abc"), Writes: []dataapi.FirestoreWrite{{Op: "update", Path: "orders/two", Data: address(2, "x")}}}, false},
		{"delete with a text of three", dataapi.FirestoreCase{UID: ann, Documents: docs("abc"), Writes: []dataapi.FirestoreWrite{{Op: "delete", Path: "orders/two"}}}, true},
		{"delete with a map of three", dataapi.FirestoreCase{UID: ann, Documents: docs(map[string]any{"a": nil, "b": nil, "c": "x"}), Writes: []dataapi.FirestoreWrite{{Op: "delete", Path: "orders/two"}}}, true},
		{"delete with a list of two", dataapi.FirestoreCase{UID: ann, Documents: docs([]any{"abc", "x"}), Writes: []dataapi.FirestoreWrite{{Op: "delete", Path: "orders/two"}}}, false},
	} {
		if err := c.c.Check(); err != nil {
			t.Fatalf("%s: %v", c.about, err)
		}
		if got := dataapi.AskFirestoreRules(ctx, rs, m, c.c, time.Now()); got != c.want {
			t.Errorf("replay %s: got %v, want %v", c.about, got, c.want)
		}
	}
}
