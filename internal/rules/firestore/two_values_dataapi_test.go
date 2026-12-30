package firestore_test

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

type twoValuesLogLoader struct {
	log *commitlog.Log
	m   *firestore.Manifest
}

func (l twoValuesLogLoader) Load(ctx context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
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

func twoValuesDataAPIRand(prefix string) string {
	return fmt.Sprintf("%s%x", prefix, 1000+rand.Uint64N(900000))
}

func twoValuesPayloadHeader(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// TestTwoValuesDataAPIAndReplay verifies value-choosing ternaries end-to-end
// through the Data API (get, create, update, delete) and through
// AskFirestoreRules (used by flyerbase rules replay), including ||, &&, !,
// guests, and callers Firestore keeps out.
func TestTwoValuesDataAPIAndReplay(t *testing.T) {
	aliceID := twoValuesDataAPIRand("alice_")
	bobID := twoValuesDataAPIRand("bob_")
	roleEd := twoValuesDataAPIRand("ed_")
	roleAdm := twoValuesDataAPIRand("adm_")

	src := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    function roles() {
      return request.auth != null && request.auth.token.roles != null ? request.auth.token.roles : [];
    }
    match /overrides/{id} {
      allow read, write: if true;
    }
    match /items/{id} {
      allow get: if ('%s' in roles()) || (exists(/databases/$(database)/documents/overrides/$(id)) ? get(/databases/$(database)/documents/overrides/$(id)).data : resource.data).owner == request.auth.uid;
      allow create: if (resource == null ? request.resource.data : resource.data).owner == request.auth.uid && (request.auth.token.tier == 'pro' ? request.resource.data.quota : 5) <= 10;
      allow update: if !((request.resource.data.useNew == true ? request.resource.data.owner : resource.data.owner) != request.auth.uid);
      allow delete: if ('%s' in roles()) || (resource.data.locked == true ? resource.data.approver : resource.data.owner) == request.auth.uid;
    }
  }
}
`, roleEd, roleAdm)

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
	eng.Loader = twoValuesLogLoader{log: l, m: m}
	api := &dataapi.API{Log: l, Source: "//test/two-values", TrustPayloadHeader: true, Rules: eng, Firestore: m}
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
			req.Header.Set("X-Jwt-Payload", twoValuesPayloadHeader(t, who))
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

	alicePro := map[string]any{"sub": aliceID, "claims": map[string]any{"tier": "pro", "roles": []any{roleEd}}}
	bobFree := map[string]any{"sub": bobID, "claims": map[string]any{"tier": "free"}}
	bobAdmin := map[string]any{"sub": bobID, "claims": map[string]any{"tier": "free", "roles": []any{roleAdm}}}
	bobNoTier := map[string]any{"sub": bobID}

	// Create: pro user with quota <= 10 allowed; quota > 10 refused; free user ignores quota (picks 5 <= 10); missing tier errors -> refused; guest refused.
	st1, b1 := send(alicePro, http.MethodPost, "items/i1", map[string]any{"owner": aliceID, "quota": 10, "locked": false})
	if st1 != http.StatusCreated {
		t.Fatalf("create items/i1 pro quota=10: got %d %s, want 201", st1, b1)
	}
	ver1 := parseVersion(b1)
	if st, b := send(alicePro, http.MethodPost, "items/i_over", map[string]any{"owner": aliceID, "quota": 11}); st != http.StatusForbidden {
		t.Fatalf("create items/i_over pro quota=11: got %d %s, want 403", st, b)
	}
	st2, b2 := send(bobFree, http.MethodPost, "items/i2", map[string]any{"owner": bobID, "quota": 999, "locked": true, "approver": aliceID})
	if st2 != http.StatusCreated {
		t.Fatalf("create items/i2 free user (picks 5<=10): got %d %s, want 201", st2, b2)
	}
	ver2 := parseVersion(b2)
	if st, b := send(bobNoTier, http.MethodPost, "items/i_notier", map[string]any{"owner": bobID, "quota": 1}); st != http.StatusForbidden {
		t.Fatalf("create items/i_notier missing tier claim: got %d %s, want 403", st, b)
	}
	if st, b := send(nil, http.MethodPost, "items/i_guest", map[string]any{"owner": ""}); st != http.StatusForbidden {
		t.Fatalf("create items/i_guest as guest: got %d %s, want 403", st, b)
	}

	// Get (checked via read-only transaction commit against the log): override overrides owner; editor role via || still allows; guest refused.
	if st, b := send(bobFree, http.MethodPost, "overrides/i2", map[string]any{"owner": aliceID}); st != http.StatusCreated {
		t.Fatalf("create overrides/i2: got %d %s, want 201", st, b)
	}
	readCheck := func(who map[string]any, docPath string, version uint64) (int, string) {
		t.Helper()
		return sendPath(who, http.MethodPost, "/v1/transactions/commit", dataapi.CommitRequest{
			Reads: []dataapi.ReadVersion{{Path: docPath, Version: version}},
		})
	}
	if st, b := readCheck(bobFree, "items/i2", ver2); st != http.StatusForbidden {
		t.Fatalf("get items/i2 as bob when override owner is alice: got %d %s, want 403", st, b)
	}
	if st, b := readCheck(alicePro, "items/i2", ver2); st != http.StatusOK {
		t.Fatalf("get items/i2 as alice (override owner + editor): got %d %s, want 200", st, b)
	}
	if st, b := readCheck(nil, "items/i1", ver1); st != http.StatusForbidden {
		t.Fatalf("get items/i1 as guest: got %d %s, want 403", st, b)
	}

	// Update: negated != around choice; useNew=false checks stored owner, useNew=true checks proposed owner, missing useNew fails closed.
	if st, b := send(alicePro, http.MethodPatch, "items/i1?updateMask=useNew,locked", map[string]any{"useNew": false, "locked": false}); st != http.StatusOK {
		t.Fatalf("update items/i1 as stored owner alice: got %d %s, want 200", st, b)
	}
	if st, b := send(bobFree, http.MethodPatch, "items/i1?updateMask=useNew,owner", map[string]any{"useNew": false, "owner": bobID}); st != http.StatusForbidden {
		t.Fatalf("update items/i1 as non-owner bob with useNew=false: got %d %s, want 403", st, b)
	}
	if st, b := send(bobFree, http.MethodPatch, "items/i1?updateMask=useNew,owner", map[string]any{"useNew": true, "owner": bobID}); st != http.StatusOK {
		t.Fatalf("update items/i1 as bob with useNew=true owner=bob: got %d %s, want 200", st, b)
	}
	if st, b := send(bobFree, http.MethodPatch, "items/i2?updateMask=locked", map[string]any{"locked": true}); st != http.StatusForbidden {
		t.Fatalf("update items/i2 with missing useNew (condition fails closed even under !): got %d %s, want 403", st, b)
	}

	// Delete: locked=true requires approver or admin role.
	if st, b := send(bobFree, http.MethodDelete, "items/i2", nil); st != http.StatusForbidden {
		t.Fatalf("delete locked items/i2 as owner bob (not approver): got %d %s, want 403", st, b)
	}
	if st, b := send(bobAdmin, http.MethodDelete, "items/i2", nil); st != http.StatusOK {
		t.Fatalf("delete locked items/i2 as admin bob via ||: got %d %s, want 200", st, b)
	}

	// Rules replay (AskFirestoreRules) agrees across get, create, update, delete, and guest.
	at := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	replayDocs := map[string]map[string]any{
		"overrides/r1": {"owner": aliceID},
		"items/r1":     {"owner": bobID, "locked": true, "approver": aliceID},
		"items/r2":     {"owner": bobID, "locked": false},
	}
	for _, tc := range []struct {
		name string
		c    dataapi.FirestoreCase
		want bool
	}{
		{"replay get override denies bob", dataapi.FirestoreCase{UID: bobID, Documents: replayDocs, Get: "items/r1"}, false},
		{"replay get override allows alice", dataapi.FirestoreCase{UID: aliceID, Documents: replayDocs, Get: "items/r1"}, true},
		{"replay get no override allows bob", dataapi.FirestoreCase{UID: bobID, Documents: replayDocs, Get: "items/r2"}, true},
		{"replay get guest denied", dataapi.FirestoreCase{Documents: replayDocs, Get: "items/r2"}, false},
		{"replay create pro quota=10 allowed", dataapi.FirestoreCase{
			UID: aliceID, Claims: map[string]any{"tier": "pro"},
			Writes: []dataapi.FirestoreWrite{{Op: "create", Path: "items/new1", Data: map[string]any{"owner": aliceID, "quota": int64(10)}}},
		}, true},
		{"replay create pro quota=11 denied", dataapi.FirestoreCase{
			UID: aliceID, Claims: map[string]any{"tier": "pro"},
			Writes: []dataapi.FirestoreWrite{{Op: "create", Path: "items/new1", Data: map[string]any{"owner": aliceID, "quota": int64(11)}}},
		}, false},
		{"replay update missing condition denied", dataapi.FirestoreCase{
			UID: bobID, Documents: replayDocs,
			Writes: []dataapi.FirestoreWrite{{Op: "update", Path: "items/r2", Data: map[string]any{"locked": true}}},
		}, false},
		{"replay delete locked allows approver alice", dataapi.FirestoreCase{
			UID: aliceID, Documents: replayDocs,
			Writes: []dataapi.FirestoreWrite{{Op: "delete", Path: "items/r1"}},
		}, true},
		{"replay delete locked denies non-approver bob", dataapi.FirestoreCase{
			UID: bobID, Documents: replayDocs,
			Writes: []dataapi.FirestoreWrite{{Op: "delete", Path: "items/r1"}},
		}, false},
	} {
		if err := tc.c.Check(); err != nil {
			t.Fatalf("%s: invalid case: %v", tc.name, err)
		}
		if got := dataapi.AskFirestoreRules(ctx, rs, m, tc.c, at); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
