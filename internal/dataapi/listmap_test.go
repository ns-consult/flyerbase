package dataapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type listMapDocs struct {
	t      *testing.T
	api    *API
	srv    *httptest.Server
	eng    *rules.Engine
	rs     *rules.RuleSet
	m      *firestore.Manifest
	client *http.Client
}

func newListMapDocs(t *testing.T, wantTranslated bool, lines ...string) *listMapDocs {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v\n%s", err, src)
	}
	if wantTranslated {
		if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
			t.Fatalf("expected all %d allows translated, got %d/%d:\n%s", r.Allows, r.Translated, r.Allows, r.Markdown())
		}
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	api := &API{Log: l, Rules: eng, Firestore: m, Source: "//test/listmap", TrustPayloadHeader: true}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return &listMapDocs{
		t: t, api: api, srv: srv, eng: eng, rs: rs, m: m,
		client: &http.Client{Timeout: 15 * time.Second},
	}
}

func listMapClaimsHeader(sub string, claims map[string]any) string {
	payload := map[string]any{"sub": sub}
	if claims != nil {
		payload["claims"] = claims
	}
	raw, _ := json.Marshal(payload)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (d *listMapDocs) send(header, method, path string, body any) (int, string) {
	d.t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			d.t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(d.t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, d.srv.URL+path, r)
	if err != nil {
		d.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if header != "" {
		req.Header.Set(PayloadHeader, header)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	said, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(said))
}

func (d *listMapDocs) batchWrite(header, op, path string, data map[string]any, types map[string]string) (int, string) {
	d.t.Helper()
	w := map[string]any{"op": op, "path": path, "data": data}
	if len(types) > 0 {
		w["types"] = types
	}
	return d.send(header, http.MethodPost, "/v1/batch", map[string]any{"writes": []any{w}})
}

func listMapRandToken(r *rand.Rand) string {
	return fmt.Sprintf("m%x", r.Uint64()&0xffffffff)
}

// TestListMapDemo demonstrates creating documents whose list or map scope must
// match their team's scope via get(), printing what a person sees before asserting.
func TestListMapDemo(t *testing.T) {
	d := newListMapDocs(t, true,
		"    match /teams/{team} { allow read, write: if true; }",
		"    match /tasks/{id} {",
		"      allow create: if request.resource.data.scope == get(/databases/$(database)/documents/teams/$(request.resource.data.team)).data.scope;",
		"    }",
	)
	alice := listMapClaimsHeader("alice", nil)
	if st, said := d.batchWrite(alice, "set", "teams/alpha", map[string]any{
		"scope": []any{"read", "write"},
	}, nil); st != http.StatusOK {
		t.Fatalf("seed teams/alpha: %d %s", st, said)
	}
	if st, said := d.batchWrite(alice, "set", "teams/beta", map[string]any{
		"scope": map[string]any{"level": "private", "members": []any{"alice"}},
	}, nil); st != http.StatusOK {
		t.Fatalf("seed teams/beta: %d %s", st, said)
	}

	checks := []struct {
		label string
		path  string
		data  map[string]any
		want  int
	}{
		{
			label: `create list scope ["read","write"] (matches teams/alpha)`,
			path:  "tasks/t1",
			data:  map[string]any{"team": "alpha", "scope": []any{"read", "write"}},
			want:  http.StatusOK,
		},
		{
			label: `create list scope ["write","read"] (wrong order)`,
			path:  "tasks/t2",
			data:  map[string]any{"team": "alpha", "scope": []any{"write", "read"}},
			want:  http.StatusForbidden,
		},
		{
			label: `create list scope ["read","read","write"] (repeated element)`,
			path:  "tasks/t3",
			data:  map[string]any{"team": "alpha", "scope": []any{"read", "read", "write"}},
			want:  http.StatusForbidden,
		},
		{
			label: `create map scope {"members":["alice"],"level":"private"} (matches teams/beta)`,
			path:  "tasks/t4",
			data:  map[string]any{"team": "beta", "scope": map[string]any{"members": []any{"alice"}, "level": "private"}},
			want:  http.StatusOK,
		},
		{
			label: `create map scope with extra field (refused)`,
			path:  "tasks/t5",
			data:  map[string]any{"team": "beta", "scope": map[string]any{"level": "private", "members": []any{"alice"}, "extra": true}},
			want:  http.StatusForbidden,
		},
	}

	type result struct {
		label string
		got   int
		want  int
		said  string
	}
	results := make([]result, 0, len(checks))
	if testing.Verbose() {
		fmt.Println("rule: allow create: if request.resource.data.scope == get(/databases/$(database)/documents/teams/$(request.resource.data.team)).data.scope;")
	}
	for _, c := range checks {
		st, said := d.batchWrite(alice, "create", c.path, c.data, nil)
		results = append(results, result{c.label, st, c.want, said})
		if testing.Verbose() {
			outcome := "refused"
			if st == http.StatusOK {
				outcome = "allowed"
			}
			fmt.Printf("  %s -> HTTP %d (%s)\n", c.label, st, outcome)
		}
	}
	for _, r := range results {
		if r.got != r.want {
			t.Errorf("%s: got HTTP %d (%s), want %d", r.label, r.got, r.said, r.want)
		}
	}
}

// TestListMapDataAPIEndToEnd verifies whole-list, whole-map, scalar, null,
// timestamp-vs-text, claim, get(), and unchanged scalar rules end-to-end over
// the Data API HTTP interface.
func TestListMapDataAPIEndToEnd(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	k1, k2 := listMapRandToken(rng), listMapRandToken(rng)

	d := newListMapDocs(t, true,
		"    match /teams/{team} { allow read, write: if true; }",
		"    match /scoped/{id} {",
		"      allow create: if request.resource.data.scope == get(/databases/$(database)/documents/teams/$(request.resource.data.team)).data.scope;",
		"      allow update: if request.resource.data.scope == resource.data.scope;",
		"      allow get, delete: if resource.data.scope == request.auth.token.scope;",
		"    }",
		"    match /ts_eq/{id} { allow create: if request.resource.data.a == request.resource.data.b; }",
		"    match /ts_ne/{id} { allow create: if request.resource.data.a != request.resource.data.b; }",
		"    match /ts_get_eq/{id} { allow create: if request.resource.data.at == get(/databases/$(database)/documents/teams/$(request.resource.data.team)).data.at; }",
		"    match /ts_get_ne/{id} { allow create: if request.resource.data.at != get(/databases/$(database)/documents/teams/$(request.resource.data.team)).data.at; }",
		"    match /keep_scalar/{id} {",
		"      allow create: if request.resource.data.owner == request.auth.uid && request.resource.data.tags.hasAll(['ok']);",
		"      allow update: if request.resource.data.keys() == resource.data.keys() && request.resource.data.owner == resource.data.owner;",
		"    }",
	)

	alice := listMapClaimsHeader("alice", nil)

	// Seed teams with list, map, number (1), bool, null, and timestamp values.
	seedTeam := func(id string, data map[string]any, types map[string]string) {
		t.Helper()
		if st, said := d.batchWrite(alice, "set", "teams/"+id, data, types); st != http.StatusOK {
			t.Fatalf("seed teams/%s: %d %s", id, st, said)
		}
	}
	seedTeam("tlist", map[string]any{"scope": []any{k1, k2}}, nil)
	seedTeam("tmap", map[string]any{"scope": map[string]any{"level": "private", "members": []any{k1}, "n": 1}}, nil)
	seedTeam("tnum", map[string]any{"scope": 1}, nil)
	seedTeam("tbool", map[string]any{"scope": true}, nil)
	seedTeam("tnull", map[string]any{"scope": nil}, nil)
	seedTeam("tts", map[string]any{"at": "2026-07-01T00:00:00.000000Z"}, map[string]string{"at": "timestamp"})

	// 1. Create matching each kind via get() and verify mismatches fail.
	for _, tc := range []struct {
		id    string
		team  string
		scope any
		types map[string]string
		want  int
	}{
		{"list_ok", "tlist", []any{k1, k2}, nil, http.StatusOK},
		{"list_rev", "tlist", []any{k2, k1}, nil, http.StatusForbidden},
		{"list_dup", "tlist", []any{k1, k1}, nil, http.StatusForbidden},
		{"map_ok", "tmap", map[string]any{"n": 1.0, "members": []any{k1}, "level": "private"}, map[string]string{"scope.n": "double"}, http.StatusOK},
		{"map_frac", "tmap", map[string]any{"n": 1.5, "members": []any{k1}, "level": "private"}, map[string]string{"scope.n": "double"}, http.StatusForbidden},
		{"map_extra", "tmap", map[string]any{"n": 1, "members": []any{k1}, "level": "private", "x": 1}, nil, http.StatusForbidden},
		{"num_1_0", "tnum", 1, map[string]string{"scope": "double"}, http.StatusOK},
		{"num_1_5", "tnum", 1.5, map[string]string{"scope": "double"}, http.StatusForbidden},
		{"num_str", "tnum", "1", nil, http.StatusForbidden},
		{"bool_ok", "tbool", true, nil, http.StatusOK},
		{"bool_bad", "tbool", false, nil, http.StatusForbidden},
		{"null_ok", "tnull", nil, nil, http.StatusOK},
		{"null_empty_list", "tnull", []any{}, nil, http.StatusForbidden},
		{"missing_team", "absent", []any{k1, k2}, nil, http.StatusForbidden},
	} {
		st, said := d.batchWrite(alice, "create", "scoped/"+tc.id, map[string]any{"team": tc.team, "scope": tc.scope}, tc.types)
		if st != tc.want {
			t.Errorf("create scoped/%s: got HTTP %d (%s), want %d", tc.id, st, said, tc.want)
		}
	}

	// 2. Update checks request.resource.data.scope == resource.data.scope.
	if st, said := d.batchWrite(alice, "set", "scoped/list_ok", map[string]any{"team": "tlist", "scope": []any{k1, k2}, "note": "v2"}, nil); st != http.StatusOK {
		t.Errorf("update scoped/list_ok keeping scope: got %d (%s), want 200", st, said)
	}
	if st, said := d.batchWrite(alice, "set", "scoped/list_ok", map[string]any{"team": "tlist", "scope": []any{k2, k1}}, nil); st != http.StatusForbidden {
		t.Errorf("update scoped/list_ok reordering scope: got %d (%s), want 403", st, said)
	}

	// 3. GET via AskFirestoreRules checks resource.data.scope == request.auth.token.scope with list and map claims,
	// and HTTP writes check request.auth.token.scope in the payload header.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	now := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	docs := map[string]map[string]any{
		"scoped/list_ok": {"team": "tlist", "scope": []any{k1, k2}},
		"scoped/map_ok":  {"team": "tmap", "scope": map[string]any{"level": "private", "members": []any{k1}, "n": 1}},
	}
	if !AskFirestoreRules(ctx, d.rs, d.m, FirestoreCase{UID: "alice", Claims: map[string]any{"scope": []any{k1, k2}}, Documents: docs, Get: "scoped/list_ok"}, now) {
		t.Error("get scoped/list_ok with matching list claim: want true")
	}
	if AskFirestoreRules(ctx, d.rs, d.m, FirestoreCase{UID: "alice", Claims: map[string]any{"scope": []any{k2, k1}}, Documents: docs, Get: "scoped/list_ok"}, now) {
		t.Error("get scoped/list_ok with reversed list claim: want false")
	}
	if !AskFirestoreRules(ctx, d.rs, d.m, FirestoreCase{UID: "alice", Claims: map[string]any{"scope": map[string]any{"level": "private", "members": []any{k1}, "n": 1}}, Documents: docs, Get: "scoped/map_ok"}, now) {
		t.Error("get scoped/map_ok with matching map claim: want true")
	}
	if AskFirestoreRules(ctx, d.rs, d.m, FirestoreCase{UID: "alice", Claims: map[string]any{"scope": map[string]any{"level": "private", "members": []any{k1}, "n": 1, "extra": 1}}, Documents: docs, Get: "scoped/map_ok"}, now) {
		t.Error("get scoped/map_ok with extra-key map claim: want false")
	}
	// HTTP delete checks resource.data.scope == request.auth.token.scope through the HTTP JWT payload header.
	okListHdr := listMapClaimsHeader("alice", map[string]any{"scope": []any{k1, k2}})
	badListHdr := listMapClaimsHeader("alice", map[string]any{"scope": []any{k2, k1}})
	if st, said := d.send(badListHdr, http.MethodDelete, "/v1/documents/scoped/list_ok", nil); st != http.StatusForbidden {
		t.Errorf("delete scoped/list_ok with reversed list claim: got %d (%s), want 403", st, said)
	}
	if st, said := d.send(okListHdr, http.MethodDelete, "/v1/documents/scoped/list_ok", nil); st != http.StatusOK {
		t.Errorf("delete scoped/list_ok with matching list claim: got %d (%s), want 200", st, said)
	}
	okMapHdr := listMapClaimsHeader("alice", map[string]any{"scope": map[string]any{"level": "private", "members": []any{k1}, "n": 1}})
	badMapHdr := listMapClaimsHeader("alice", map[string]any{"scope": map[string]any{"level": "private", "members": []any{k1}, "n": 1, "extra": 1}})
	if st, said := d.send(badMapHdr, http.MethodDelete, "/v1/documents/scoped/map_ok", nil); st != http.StatusForbidden {
		t.Errorf("delete scoped/map_ok with extra-key map claim: got %d (%s), want 403", st, said)
	}
	if st, said := d.send(okMapHdr, http.MethodDelete, "/v1/documents/scoped/map_ok", nil); st != http.StatusOK {
		t.Errorf("delete scoped/map_ok with matching map claim: got %d (%s), want 200", st, said)
	}

	// 4. Texts beside times over HTTP (with ADR-0016 type map), including nested list/map and get().
	iso := "2026-07-01T00:00:00.000000Z"
	if st, said := d.batchWrite(alice, "create", "ts_eq/text_vs_ts", map[string]any{"a": iso, "b": iso}, map[string]string{"a": "timestamp"}); st != http.StatusForbidden {
		t.Errorf("ts_eq text vs timestamp: got %d (%s), want 403", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "ts_ne/text_vs_ts", map[string]any{"a": iso, "b": iso}, map[string]string{"a": "timestamp"}); st != http.StatusOK {
		t.Errorf("ts_ne text vs timestamp: got %d (%s), want 200", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "ts_eq/two_ts", map[string]any{"a": iso, "b": iso}, map[string]string{"a": "timestamp", "b": "timestamp"}); st != http.StatusOK {
		t.Errorf("ts_eq two equal timestamps: got %d (%s), want 200", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "ts_eq/diff_ts", map[string]any{"a": iso, "b": "2026-07-01T00:00:01.000000Z"}, map[string]string{"a": "timestamp", "b": "timestamp"}); st != http.StatusForbidden {
		t.Errorf("ts_eq two different timestamps: got %d (%s), want 403", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "ts_eq/list_text_vs_ts", map[string]any{"a": []any{iso}, "b": []any{iso}}, map[string]string{"a.0": "timestamp"}); st != http.StatusForbidden {
		t.Errorf("ts_eq list text vs timestamp: got %d (%s), want 403", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "ts_eq/map_text_vs_ts", map[string]any{"a": map[string]any{"t": iso}, "b": map[string]any{"t": iso}}, map[string]string{"a.t": "timestamp"}); st != http.StatusForbidden {
		t.Errorf("ts_eq map text vs timestamp: got %d (%s), want 403", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "ts_get_eq/plain_text", map[string]any{"team": "tts", "at": iso}, nil); st != http.StatusForbidden {
		t.Errorf("ts_get_eq plain text vs get() timestamp: got %d (%s), want 403", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "ts_get_ne/plain_text", map[string]any{"team": "tts", "at": iso}, nil); st != http.StatusOK {
		t.Errorf("ts_get_ne plain text vs get() timestamp: got %d (%s), want 200", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "ts_get_eq/ts_match", map[string]any{"team": "tts", "at": iso}, map[string]string{"at": "timestamp"}); st != http.StatusOK {
		t.Errorf("ts_get_eq matching timestamp vs get() timestamp: got %d (%s), want 200", st, said)
	}

	// 5. Existing scalar/keys/hasAll behavior stays unchanged.
	if st, said := d.batchWrite(alice, "create", "keep_scalar/s1", map[string]any{"owner": "alice", "tags": []any{"ok", "extra"}}, nil); st != http.StatusOK {
		t.Errorf("keep_scalar create: got %d (%s), want 200", st, said)
	}
	if st, said := d.batchWrite(alice, "set", "keep_scalar/s1", map[string]any{"owner": "alice", "tags": []any{"ok"}}, nil); st != http.StatusOK {
		t.Errorf("keep_scalar update same keys: got %d (%s), want 200", st, said)
	}
	if st, said := d.batchWrite(alice, "set", "keep_scalar/s1", map[string]any{"owner": "alice", "tags": []any{"ok"}, "extra": 1}, nil); st != http.StatusForbidden {
		t.Errorf("keep_scalar update extra key: got %d (%s), want 403", st, said)
	}
}

// TestListMapDataAPIListQueries verifies Data API query planning for list rules
// comparing whole lists and maps: rules on stored documents must either refuse
// the query or narrow strictly without leaking forbidden documents, while
// claim-only list rules allow matching callers and refuse others.
func TestListMapDataAPIListQueries(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	a, b := listMapRandToken(rng), listMapRandToken(rng)

	d := newListMapDocs(t, false,
		fmt.Sprintf("    match /q_list/{id} { allow list: if resource.data.tags == ['%s', '%s']; }", b, a),
		fmt.Sprintf("    match /q_list_ne/{id} { allow list: if resource.data.tags != ['%s']; }", a),
		fmt.Sprintf("    match /q_map/{id} { allow list: if resource.data.meta == {'role': '%s', 'tier': 1}; }", a),
		fmt.Sprintf("    match /q_claim/{id} { allow list: if request.auth.token.roles == ['%s', '%s']; }", a, b),
		"    match /q_scalar/{id} { allow list: if resource.data.owner == request.auth.uid; }",
	)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Stored-document list/map rules: planFilter must either return ErrDenied
	// or a non-nil predicate (never an unrestricted nil filter).
	aliceP := Principal{AuthType: event.AuthUser, UID: "alice", ID: "fb-alice"}
	for _, coll := range []string{"q_list", "q_list_ne", "q_map"} {
		rf, err := d.api.planFilter(ctx, d.eng, aliceP, coll, 10)
		if errors.Is(err, ErrDenied) {
			continue
		}
		if err != nil {
			t.Errorf("%s: unexpected planFilter error: %v", coll, err)
			continue
		}
		if rf.pred == nil {
			t.Errorf("%s: planFilter returned unrestricted nil predicate (would return all documents)", coll)
		}
	}

	// Claim-only list rule: matching claim plans unrestricted; mismatched/missing claim returns ErrDenied.
	matchP := Principal{AuthType: event.AuthUser, UID: "alice", ID: "fb-alice", Token: map[string]any{"roles": []any{a, b}}}
	if rf, err := d.api.planFilter(ctx, d.eng, matchP, "q_claim", 10); err != nil || rf.pred != nil {
		t.Errorf("q_claim matching claim: got pred=%v err=%v, want nil pred and nil err", rf.pred, err)
	}
	for _, tc := range []struct {
		name  string
		token map[string]any
	}{
		{"reversed", map[string]any{"roles": []any{b, a}}},
		{"duplicate", map[string]any{"roles": []any{a, a}}},
		{"missing", map[string]any{}},
	} {
		p := Principal{AuthType: event.AuthUser, UID: "alice", ID: "fb-alice", Token: tc.token}
		if _, err := d.api.planFilter(ctx, d.eng, p, "q_claim", 10); !errors.Is(err, ErrDenied) {
			t.Errorf("q_claim %s: got err=%v, want ErrDenied", tc.name, err)
		}
	}

	// Unchanged scalar list rule still produces a narrowing predicate.
	if rf, err := d.api.planFilter(ctx, d.eng, aliceP, "q_scalar", 10); err != nil || rf.pred == nil {
		t.Errorf("q_scalar: got pred=%v err=%v, want non-nil pred and nil err", rf.pred, err)
	}
}
