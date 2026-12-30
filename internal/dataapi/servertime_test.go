package dataapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type serverTimeEnv struct {
	t      *testing.T
	api    *API
	log    *commitlog.Log
	srv    *httptest.Server
	client *http.Client
	seq    int
}

func newServerTimeEnv(t *testing.T, rulesBody string, clock func() time.Time, delay time.Duration) (*serverTimeEnv, *rules.Engine) {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}

	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + rulesBody + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	if len(res.Report.Issues) != 0 {
		t.Fatalf("unexpected translation issues: %+v\n%s", res.Report.Issues, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	eng := rules.New(rs)
	if clock != nil {
		eng.Now = clock
	}
	h := rules.Handler(eng)
	rulesSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(rulesSrv.Close)

	api := &API{
		Log:                l,
		Rules:              &rules.Client{BaseURL: rulesSrv.URL},
		Firestore:          m,
		Source:             "//test/servertime",
		TrustPayloadHeader: true,
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	return &serverTimeEnv{
		t:      t,
		api:    api,
		log:    l,
		srv:    srv,
		client: &http.Client{Timeout: 15 * time.Second},
	}, eng
}

func (e *serverTimeEnv) nextID(prefix string) string {
	e.seq++
	return fmt.Sprintf("%s-%d-%d", prefix, e.seq, rand.IntN(100000))
}

func (e *serverTimeEnv) send(who *Claims, method, path string, body any, headers map[string]string) (int, string) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		r = strings.NewReader(string(raw))
	}
	ctx, cancel := context.WithTimeout(e.t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.srv.URL+path, r)
	if err != nil {
		e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if who != nil {
		req.Header.Set(PayloadHeader, token(*who))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (e *serverTimeEnv) stored(docPath string) (map[string]any, time.Time) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 15*time.Second)
	defer cancel()
	ev, _, exists, err := e.log.Latest(ctx, docPath)
	if err != nil || !exists {
		e.t.Fatalf("stored(%s): exists=%v err=%v", docPath, exists, err)
	}
	dd, err := ev.Document()
	if err != nil {
		e.t.Fatalf("stored(%s) decode: %v", docPath, err)
	}
	return dd.New, ev.Time
}

func (e *serverTimeEnv) seed(docPath string, data map[string]any) uint64 {
	e.t.Helper()
	st, body := e.send(&Claims{Sub: "seed", Kind: "workload"}, http.MethodPut, "/v1/documents/"+docPath, data, nil)
	if st/100 != 2 {
		e.t.Fatalf("seed %s failed: HTTP %d %s", docPath, st, body)
	}
	var wr WriteResult
	if err := json.Unmarshal([]byte(body), &wr); err != nil {
		e.t.Fatalf("decode seed result: %v (%s)", err, body)
	}
	return wr.Version
}

func TestServerTimeDemo(t *testing.T) {
	offClock := func() time.Time { return time.Now().UTC().Add(-3 * time.Hour) }
	e, _ := newServerTimeEnv(t, `
    match /posts/{id} {
      allow create: if request.resource.data.createdAt == request.time;
    }
    match /audit/{id} {
      allow create: if request.resource.data.at == request.time;
    }
`, offClock, 50*time.Millisecond)

	alice := &Claims{Sub: "alice"}

	st1, body1 := e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "create",
			Path:       "posts/p1",
			Data:       map[string]any{"title": "Hello"},
			Transforms: []Transform{{Field: "createdAt", Op: TransformServerTimestamp}},
		}},
	}, nil)

	storedMatches := false
	if st1 == http.StatusOK {
		var cr CommitResult
		if err := json.Unmarshal([]byte(body1), &cr); err == nil && len(cr.Writes) == 1 {
			doc, evTime := e.stored("posts/p1")
			wantTS := evTime.UTC().Format(timestampLayout)
			storedMatches = doc["createdAt"] == wantTS && cr.Writes[0].UpdateTime.Equal(evTime)
		}
	}

	st2, body2 := e.send(alice, http.MethodPost, "/v1/documents/posts/p2", map[string]any{
		"title":     "Spoofed",
		"createdAt": "2020-01-01T00:00:00.000000Z",
	}, nil)

	st3, body3 := e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{
			{
				Op:         "create",
				Path:       "posts/b1",
				Data:       map[string]any{"title": "Batch"},
				Transforms: []Transform{{Field: "createdAt", Op: TransformServerTimestamp}},
			},
			{
				Op:         "create",
				Path:       "audit/a1",
				Data:       map[string]any{"action": "created"},
				Transforms: []Transform{{Field: "at", Op: TransformServerTimestamp}},
			},
		},
	}, nil)

	batchSame := false
	if st3 == http.StatusOK {
		d1, t1 := e.stored("posts/b1")
		d2, t2 := e.stored("audit/a1")
		batchSame = d1["createdAt"] == d2["at"] && t1.Equal(t2)
	}

	fmt.Println("Rules service: remote HTTP, clock off by -3h, 50ms latency")
	fmt.Println("Rule: allow create: if request.resource.data.createdAt == request.time;")
	fmt.Printf("  create posts/p1 with serverTimestamp: HTTP %d (stored matches write time=%v)\n", st1, storedMatches)
	fmt.Printf("  create posts/p2 with client timestamp: HTTP %d\n", st2)
	fmt.Printf("  batch create posts/b1 + audit/a1 with serverTimestamp: HTTP %d (same stored time=%v)\n", st3, batchSame)

	if st1 != http.StatusOK || !storedMatches {
		t.Errorf("create with serverTimestamp: HTTP %d storedMatches=%v body=%s", st1, storedMatches, body1)
	}
	if st2 != http.StatusForbidden {
		t.Errorf("create with client timestamp: HTTP %d body=%s, want 403", st2, body2)
	}
	if st3 != http.StatusOK || !batchSame {
		t.Errorf("batch create with serverTimestamp: HTTP %d batchSame=%v body=%s", st3, batchSame, body3)
	}
}

func TestServerTimeWriteOpsAndRemoteRules(t *testing.T) {
	for _, skew := range []struct {
		name   string
		offset time.Duration
	}{
		{"clock_behind_4h", -4 * time.Hour},
		{"clock_ahead_3h", 3 * time.Hour},
	} {
		t.Run(skew.name, func(t *testing.T) {
			clock := func() time.Time { return time.Now().UTC().Add(skew.offset) }
			e, _ := newServerTimeEnv(t, `
    match /docs/{id} {
      allow create: if request.resource.data.createdAt == request.time;
      allow update: if request.time == request.resource.data.updatedAt;
      allow delete: if request.time > resource.data.unlockAt;
    }
    match /nested/{id} {
      allow create: if request.resource.data.meta.createdAt == request.time;
      allow update: if request.resource.data.meta.updatedAt == request.time;
    }
`, clock, 70*time.Millisecond)

			alice := &Claims{Sub: "alice"}

			// 1. create with serverTimestamp.
			pCreate := "docs/" + e.nextID("create")
			st, body := e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
				Writes: []BatchWrite{{
					Op:         "create",
					Path:       pCreate,
					Data:       map[string]any{"title": "v1"},
					Transforms: []Transform{{Field: "createdAt", Op: TransformServerTimestamp}},
				}},
			}, nil)
			if st != http.StatusOK {
				t.Fatalf("create with serverTimestamp: HTTP %d %s", st, body)
			}
			var cr CommitResult
			if err := json.Unmarshal([]byte(body), &cr); err != nil {
				t.Fatal(err)
			}
			doc, evTime := e.stored(pCreate)
			wantTS := evTime.UTC().Format(timestampLayout)
			if doc["createdAt"] != wantTS || len(cr.Writes) != 1 || len(cr.Writes[0].TransformResults) != 1 || cr.Writes[0].TransformResults[0] != wantTS {
				t.Errorf("create stored=%v result=%v wantTS=%s", doc["createdAt"], cr.Writes[0].TransformResults, wantTS)
			}

			// 2. set creating a new document with serverTimestamp.
			pSetNew := "docs/" + e.nextID("setnew")
			st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
				Writes: []BatchWrite{{
					Op:         "set",
					Path:       pSetNew,
					Data:       map[string]any{"title": "set-create"},
					Transforms: []Transform{{Field: "createdAt", Op: TransformServerTimestamp}},
				}},
			}, nil)
			if st != http.StatusOK {
				t.Fatalf("set (create) with serverTimestamp: HTTP %d %s", st, body)
			}
			doc, evTime = e.stored(pSetNew)
			if doc["createdAt"] != evTime.UTC().Format(timestampLayout) {
				t.Errorf("set (create) stored createdAt=%v, want %s", doc["createdAt"], evTime.UTC().Format(timestampLayout))
			}

			// 3. set overwriting an existing document (update action) with serverTimestamp.
			st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
				Writes: []BatchWrite{{
					Op:         "set",
					Path:       pSetNew,
					Data:       map[string]any{"title": "set-overwrite"},
					Transforms: []Transform{{Field: "updatedAt", Op: TransformServerTimestamp}},
				}},
			}, nil)
			if st != http.StatusOK {
				t.Fatalf("set (overwrite) with serverTimestamp: HTTP %d %s", st, body)
			}
			doc, evTime = e.stored(pSetNew)
			if doc["updatedAt"] != evTime.UTC().Format(timestampLayout) {
				t.Errorf("set (overwrite) stored updatedAt=%v, want %s", doc["updatedAt"], evTime.UTC().Format(timestampLayout))
			}

			// 4. update with serverTimestamp (reversed operand order: request.time == updatedAt).
			st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
				Writes: []BatchWrite{{
					Op:         "update",
					Path:       pCreate,
					Data:       map[string]any{"title": "v2"},
					UpdateMask: []string{"title"},
					Transforms: []Transform{{Field: "updatedAt", Op: TransformServerTimestamp}},
				}},
			}, nil)
			if st != http.StatusOK {
				t.Fatalf("update with serverTimestamp: HTTP %d %s", st, body)
			}
			doc, evTime = e.stored(pCreate)
			if doc["updatedAt"] != evTime.UTC().Format(timestampLayout) {
				t.Errorf("update stored updatedAt=%v, want %s", doc["updatedAt"], evTime.UTC().Format(timestampLayout))
			}

			// 5. merge (both creating new doc and updating existing doc) with serverTimestamp.
			pMerge := "docs/" + e.nextID("merge")
			st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
				Writes: []BatchWrite{{
					Op:         "merge",
					Path:       pMerge,
					Data:       map[string]any{"title": "m1"},
					Transforms: []Transform{{Field: "createdAt", Op: TransformServerTimestamp}},
				}},
			}, nil)
			if st != http.StatusOK {
				t.Fatalf("merge (create) with serverTimestamp: HTTP %d %s", st, body)
			}
			st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
				Writes: []BatchWrite{{
					Op:         "merge",
					Path:       pMerge,
					Data:       map[string]any{"title": "m2"},
					Transforms: []Transform{{Field: "updatedAt", Op: TransformServerTimestamp}},
				}},
			}, nil)
			if st != http.StatusOK {
				t.Fatalf("merge (update) with serverTimestamp: HTTP %d %s", st, body)
			}

			// 6. Nested serverTimestamp field (meta.createdAt, meta.updatedAt).
			pNested := "nested/" + e.nextID("nest")
			st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
				Writes: []BatchWrite{{
					Op:         "create",
					Path:       pNested,
					Data:       map[string]any{"title": "n1"},
					Transforms: []Transform{{Field: "meta.createdAt", Op: TransformServerTimestamp}},
				}},
			}, nil)
			if st != http.StatusOK {
				t.Fatalf("nested create with serverTimestamp: HTTP %d %s", st, body)
			}
			st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
				Writes: []BatchWrite{{
					Op:         "update",
					Path:       pNested,
					Transforms: []Transform{{Field: "meta.updatedAt", Op: TransformServerTimestamp}},
				}},
			}, nil)
			if st != http.StatusOK {
				t.Fatalf("nested update with serverTimestamp: HTTP %d %s", st, body)
			}

			// 7. Delete uses write's time (real now), not the skewed rules clock:
			// unlockAt = 1 hour ago is < writeTime (now), even when rules clock is -4h behind!
			pDelOK := "docs/" + e.nextID("delok")
			e.seed(pDelOK, map[string]any{"unlockAt": time.Now().UTC().Add(-1 * time.Hour).Format(timestampLayout)})
			st, body = e.send(alice, http.MethodDelete, "/v1/documents/"+pDelOK, nil, nil)
			if st != http.StatusOK {
				t.Errorf("delete unlocked 1h ago: HTTP %d %s, want 200", st, body)
			}
			// unlockAt = 1 hour in the future is > writeTime (now), even when rules clock is +3h ahead!
			pDelNo := "docs/" + e.nextID("delno")
			e.seed(pDelNo, map[string]any{"unlockAt": time.Now().UTC().Add(1 * time.Hour).Format(timestampLayout)})
			st, body = e.send(alice, http.MethodDelete, "/v1/documents/"+pDelNo, nil, nil)
			if st != http.StatusForbidden {
				t.Errorf("delete locked for 1h: HTTP %d %s, want 403", st, body)
			}
		})
	}
}

func TestServerTimeBatchAndTransactionSingleTime(t *testing.T) {
	offClock := func() time.Time { return time.Now().UTC().Add(-2 * time.Hour) }
	e, _ := newServerTimeEnv(t, `
    match /items/{id} {
      allow create: if request.resource.data.at == request.time;
      allow update: if request.resource.data.at == request.time;
    }
    match /linked/{id} {
      allow create: if request.resource.data.at == request.time
        && getAfter(/databases/$(database)/documents/items/$(id)).data.at == request.time
        && getAfter(/databases/$(database)/documents/items/$(id)).data.at == request.resource.data.at;
    }
`, offClock, 60*time.Millisecond)

	alice := &Claims{Sub: "alice"}

	// Batch: 3 writes (create + update + linked create checking getAfter) all share one time.
	idA := e.nextID("b")
	pExisting := "items/" + e.nextID("existing")
	e.seed(pExisting, map[string]any{"at": "2020-01-01T00:00:00.000000Z"})

	st, body := e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{
			{
				Op:         "create",
				Path:       "items/" + idA,
				Data:       map[string]any{"n": 1},
				Transforms: []Transform{{Field: "at", Op: TransformServerTimestamp}},
			},
			{
				Op:         "update",
				Path:       pExisting,
				Data:       map[string]any{"n": 2},
				UpdateMask: []string{"n"},
				Transforms: []Transform{{Field: "at", Op: TransformServerTimestamp}},
			},
			{
				Op:         "create",
				Path:       "linked/" + idA,
				Data:       map[string]any{"ref": idA},
				Transforms: []Transform{{Field: "at", Op: TransformServerTimestamp}},
			},
		},
	}, nil)
	if st != http.StatusOK {
		t.Fatalf("batch with 3 serverTimestamps: HTTP %d %s", st, body)
	}
	var cr CommitResult
	if err := json.Unmarshal([]byte(body), &cr); err != nil {
		t.Fatal(err)
	}
	d1, t1 := e.stored("items/" + idA)
	d2, t2 := e.stored(pExisting)
	d3, t3 := e.stored("linked/" + idA)
	if d1["at"] != d2["at"] || d1["at"] != d3["at"] {
		t.Errorf("batch writes got different timestamps: d1=%v d2=%v d3=%v", d1["at"], d2["at"], d3["at"])
	}
	if !t1.Equal(t2) || !t1.Equal(t3) {
		t.Errorf("batch event times differ: t1=%v t2=%v t3=%v", t1, t2, t3)
	}
	if len(cr.Writes) != 3 || !cr.Writes[0].UpdateTime.Equal(t1) || !cr.Writes[1].UpdateTime.Equal(t1) || !cr.Writes[2].UpdateTime.Equal(t1) {
		t.Errorf("batch WriteResult.UpdateTime mismatch: %+v vs %v", cr.Writes, t1)
	}

	// Transaction: reads + 2 writes share one time.
	idTx := e.nextID("tx")
	pTxUpd := "items/" + e.nextID("txupd")
	ver := e.seed(pTxUpd, map[string]any{"at": "2020-01-01T00:00:00.000000Z"})

	st, body = e.send(alice, http.MethodPost, "/v1/transactions/commit", CommitRequest{
		Reads: []ReadVersion{{Path: pTxUpd, Version: ver}},
		Writes: []BatchWrite{
			{
				Op:         "create",
				Path:       "items/" + idTx,
				Data:       map[string]any{"n": 10},
				Transforms: []Transform{{Field: "at", Op: TransformServerTimestamp}},
			},
			{
				Op:         "create",
				Path:       "linked/" + idTx,
				Data:       map[string]any{"ref": idTx},
				Transforms: []Transform{{Field: "at", Op: TransformServerTimestamp}},
			},
			{
				Op:         "update",
				Path:       pTxUpd,
				Data:       map[string]any{"n": 20},
				UpdateMask: []string{"n"},
				Transforms: []Transform{{Field: "at", Op: TransformServerTimestamp}},
			},
		},
	}, nil)
	if st != http.StatusOK {
		t.Fatalf("transaction with 3 serverTimestamps: HTTP %d %s", st, body)
	}
	td1, tt1 := e.stored("items/" + idTx)
	td2, tt2 := e.stored("linked/" + idTx)
	td3, tt3 := e.stored(pTxUpd)
	if td1["at"] != td2["at"] || td1["at"] != td3["at"] || !tt1.Equal(tt2) || !tt1.Equal(tt3) {
		t.Errorf("transaction writes got different times: %v/%v, %v/%v, %v/%v", td1["at"], tt1, td2["at"], tt2, td3["at"], tt3)
	}
}

func TestServerTimeClientChosenAndSpoofingRefused(t *testing.T) {
	drifted := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	e, _ := newServerTimeEnv(t, `
    match /strict/{id} {
      allow create: if request.resource.data.createdAt == request.time;
    }
    match /pastonly/{id} {
      allow create: if request.time < timestamp.date(2020, 1, 1);
    }
`, func() time.Time { return drifted }, 40*time.Millisecond)

	alice := &Claims{Sub: "alice"}

	// Positive anchor: real serverTimestamp passes.
	st, body := e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "create",
			Path:       "strict/" + e.nextID("ok"),
			Data:       map[string]any{"title": "real"},
			Transforms: []Transform{{Field: "createdAt", Op: TransformServerTimestamp}},
		}},
	}, nil)
	if st != http.StatusOK {
		t.Fatalf("anchor create with serverTimestamp: HTTP %d %s", st, body)
	}

	// Client-chosen timestamps must be refused: past, future, drifted rules clock, null, missing, bad text.
	badInputs := []struct {
		name string
		data map[string]any
	}{
		{"10s_in_past", map[string]any{"createdAt": time.Now().UTC().Add(-10 * time.Second).Format(timestampLayout)}},
		{"10s_in_future", map[string]any{"createdAt": time.Now().UTC().Add(10 * time.Second).Format(timestampLayout)}},
		{"drifted_rules_clock", map[string]any{"createdAt": drifted.Format(timestampLayout)}},
		{"missing_field", map[string]any{"title": "none"}},
		{"null_field", map[string]any{"createdAt": nil}},
		{"non_timestamp_string", map[string]any{"createdAt": "not-a-timestamp"}},
	}
	for _, tc := range badInputs {
		p := "strict/" + e.nextID(tc.name)
		st, body := e.send(alice, http.MethodPost, "/v1/documents/"+p, tc.data, nil)
		if st != http.StatusForbidden {
			t.Errorf("client-chosen %s via POST: HTTP %d %s, want 403", tc.name, st, body)
		}
		st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
			Writes: []BatchWrite{{Op: "create", Path: p, Data: tc.data}},
		}, nil)
		if st != http.StatusForbidden {
			t.Errorf("client-chosen %s via batch: HTTP %d %s, want 403", tc.name, st, body)
		}
	}

	// No request to the Data API can choose the rules' time via headers, query params, or JSON fields.
	spoofHeaders := map[string]string{
		"X-Request-Time": "2019-06-01T00:00:00Z",
		"X-Write-Time":   "2019-06-01T00:00:00Z",
		"X-Now":          "2019-06-01T00:00:00Z",
		"Date":           "Sat, 01 Jun 2019 00:00:00 GMT",
	}
	st, body = e.send(alice, http.MethodPost,
		"/v1/documents/pastonly/"+e.nextID("hdr")+"?now=2019-06-01T00:00:00Z&writeTime=2019-06-01T00:00:00Z&time=2019-06-01T00:00:00Z",
		map[string]any{"now": "2019-06-01T00:00:00Z", "writeTime": "2019-06-01T00:00:00Z"},
		spoofHeaders,
	)
	if st != http.StatusForbidden {
		t.Errorf("spoofed time on POST document: HTTP %d %s, want 403", st, body)
	}

	// Extra JSON fields on /v1/batch must be rejected (400 or 403), never allowed.
	rawBatch := map[string]any{
		"now":       "2019-06-01T00:00:00Z",
		"writeTime": "2019-06-01T00:00:00Z",
		"writes":    []BatchWrite{{Op: "create", Path: "pastonly/" + e.nextID("b"), Data: map[string]any{"x": 1}}},
	}
	st, body = e.send(alice, http.MethodPost, "/v1/batch?now=2019-06-01T00:00:00Z", rawBatch, spoofHeaders)
	if st != http.StatusBadRequest && st != http.StatusForbidden {
		t.Errorf("spoofed time on /v1/batch: HTTP %d %s, want 400 or 403", st, body)
	}
}

func TestServerTimeComparisonsDurationsReadsAndNativeCedar(t *testing.T) {
	t.Run("comparisons_and_durations_on_writes", func(t *testing.T) {
		offClock := func() time.Time { return time.Now().UTC().Add(-5 * time.Hour) }
		e, _ := newServerTimeEnv(t, `
    match /bounded/{id} {
      allow create: if request.resource.data.createdAt == request.time
        && request.resource.data.createdAt <= request.time
        && request.resource.data.createdAt >= request.time
        && request.time > timestamp.date(2020, 1, 1)
        && request.time < timestamp.date(2099, 1, 1)
        && request.resource.data.expiresAt > request.time
        && request.resource.data.expiresAt < request.time + duration.value(2, 'h')
        && request.resource.data.createdAt > request.time - duration.value(1, 'm');
    }
`, offClock, 40*time.Millisecond)

		alice := &Claims{Sub: "alice"}

		// Inside the window: expiresAt = now + 1h -> allowed.
		st, body := e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
			Writes: []BatchWrite{{
				Op:         "create",
				Path:       "bounded/" + e.nextID("ok"),
				Data:       map[string]any{"expiresAt": time.Now().UTC().Add(1 * time.Hour).Format(timestampLayout)},
				Transforms: []Transform{{Field: "createdAt", Op: TransformServerTimestamp}},
			}},
		}, nil)
		if st != http.StatusOK {
			t.Fatalf("within duration bounds: HTTP %d %s, want 200", st, body)
		}

		// Past upper bound: expiresAt = now + 3h -> refused by < request.time + 2h.
		st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
			Writes: []BatchWrite{{
				Op:         "create",
				Path:       "bounded/" + e.nextID("toofar"),
				Data:       map[string]any{"expiresAt": time.Now().UTC().Add(3 * time.Hour).Format(timestampLayout)},
				Transforms: []Transform{{Field: "createdAt", Op: TransformServerTimestamp}},
			}},
		}, nil)
		if st != http.StatusForbidden {
			t.Errorf("past +2h bound: HTTP %d %s, want 403", st, body)
		}

		// Below lower bound: expiresAt = now - 10m -> refused by > request.time (even though rules clock is -5h!).
		st, body = e.send(alice, http.MethodPost, "/v1/batch", CommitRequest{
			Writes: []BatchWrite{{
				Op:         "create",
				Path:       "bounded/" + e.nextID("expired"),
				Data:       map[string]any{"expiresAt": time.Now().UTC().Add(-10 * time.Minute).Format(timestampLayout)},
				Transforms: []Transform{{Field: "createdAt", Op: TransformServerTimestamp}},
			}},
		}, nil)
		if st != http.StatusForbidden {
			t.Errorf("already expired (-10m while rules clock -5h): HTTP %d %s, want 403", st, body)
		}
	})

	t.Run("reads_and_list_plan_use_request_time", func(t *testing.T) {
		var clock atomic.Int64
		t0 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
		clock.Store(t0.UnixNano())
		e, eng := newServerTimeEnv(t, `
    match /tickets/{id} {
      allow get: if request.time < resource.data.expiresAt;
      allow list: if request.time < timestamp.date(2026, 8, 1) && resource.data.owner == request.auth.uid;
    }
`, func() time.Time { return time.Unix(0, clock.Load()).UTC() }, 0)

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		alice := Principal{AuthType: event.AuthUser, ID: "alice", UID: "alice"}

		// Before expiry -> get allowed.
		_, ok, err := e.api.Allowed(ctx, alice, "get", "tickets/t1", map[string]any{"expiresAt": "2026-07-01T13:00:00Z"}, nil)
		if err != nil || !ok {
			t.Errorf("get before expiry: ok=%v err=%v, want true", ok, err)
		}
		// After expiry -> get denied.
		_, ok, err = e.api.Allowed(ctx, alice, "get", "tickets/t2", map[string]any{"expiresAt": "2026-07-01T11:00:00Z"}, nil)
		if err != nil || ok {
			t.Errorf("get after expiry: ok=%v err=%v, want false", ok, err)
		}
		// List query planning before 2026-08-01 produces a translatable filter.
		rf, err := e.api.planFilter(ctx, eng, alice, "tickets", 10)
		if err != nil || rf.pred == nil || len(rf.omitted) != 0 {
			t.Errorf("planFilter before deadline: pred=%v omitted=%v err=%v", rf.pred, rf.omitted, err)
		}
		// Advance request clock past 13:00 -> t1 is now denied.
		clock.Store(t0.Add(2 * time.Hour).UnixNano())
		_, ok, err = e.api.Allowed(ctx, alice, "get", "tickets/t1", map[string]any{"expiresAt": "2026-07-01T13:00:00Z"}, nil)
		if err != nil || ok {
			t.Errorf("get after advancing clock past expiry: ok=%v err=%v, want false", ok, err)
		}
		// Advance request clock past 2026-08-01 -> list query is now denied.
		clock.Store(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).UnixNano())
		if _, err := e.api.planFilter(ctx, eng, alice, "tickets", 10); err == nil {
			t.Errorf("planFilter after deadline succeeded, want denied")
		}
	})

	t.Run("native_cedar_context_now_stays_rules_clock", func(t *testing.T) {
		_, js := testenv.NATS(t)
		l := &commitlog.Log{JS: js, Scope: scope}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if err := l.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}

		dir := t.TempDir()
		schema := `entity User;
entity Collection;
entity Item in [Collection] {
  "title"?: String,
};
action "create" appliesTo {
  principal: [User],
  resource: [Item],
  context: {
    "now": datetime,
  },
};
`
		policies := `permit(principal is User, action == Action::"create", resource is Item)
when { context.now < datetime("2025-06-01T00:00:00Z") };
`
		if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "policies.cedar"), []byte(policies), 0o600); err != nil {
			t.Fatal(err)
		}
		rs, err := rules.LoadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var clock atomic.Int64
		clock.Store(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
		eng := rules.New(rs)
		eng.Now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
		rulesSrv := httptest.NewServer(rules.Handler(eng))
		t.Cleanup(rulesSrv.Close)

		api := &API{
			Log:                l,
			Rules:              &rules.Client{BaseURL: rulesSrv.URL},
			Types:              map[string]string{"items": "Item"},
			Source:             "//test/native-cedar-clock",
			TrustPayloadHeader: true,
		}
		srv := httptest.NewServer(api.Handler())
		t.Cleanup(srv.Close)

		e := &serverTimeEnv{t: t, api: api, log: l, srv: srv, client: &http.Client{Timeout: 15 * time.Second}}
		alice := &Claims{Sub: "alice"}

		// Rules clock is in Jan 2025 (< June 2025), while Data API wall clock is later: native Cedar MUST see rules clock -> 201!
		st, body := e.send(alice, http.MethodPost, "/v1/documents/items/i1", map[string]any{"title": "ok"}, nil)
		if st != http.StatusCreated {
			t.Errorf("native Cedar with rules clock in 2025: HTTP %d %s, want 201", st, body)
		}

		// Move rules clock to Dec 2025 (> June 2025): native Cedar MUST refuse -> 403!
		clock.Store(time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC).UnixNano())
		st, body = e.send(alice, http.MethodPost, "/v1/documents/items/i2", map[string]any{"title": "late"}, nil)
		if st != http.StatusForbidden {
			t.Errorf("native Cedar with rules clock in Dec 2025: HTTP %d %s, want 403", st, body)
		}
	})
}
