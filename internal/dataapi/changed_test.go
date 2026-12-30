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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type changedEnv struct {
	t      *testing.T
	api    *API
	srv    *httptest.Server
	client *http.Client
	seq    int
}

func newChangedEnv(t *testing.T) *changedEnv {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	api := &API{Log: l, Source: "//test/changed-fields", TrustPayloadHeader: true}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return &changedEnv{
		t:      t,
		api:    api,
		srv:    srv,
		client: &http.Client{Timeout: 15 * time.Second},
	}
}

func (e *changedEnv) useRules(body string) {
	e.t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + body + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		e.t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	if len(res.Report.Issues) != 0 {
		e.t.Fatalf("unexpected translation issues: %+v\n%s", res.Report.Issues, src)
	}
	dir := e.t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		e.t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		e.t.Fatalf("LoadDir failed: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		e.t.Fatal(err)
	}
	e.api.Rules = rules.New(rs)
	e.api.Firestore = m
}

func (e *changedEnv) nextID(prefix string) string {
	e.seq++
	return fmt.Sprintf("%s-%d-%d", prefix, e.seq, rand.IntN(100000))
}

func (e *changedEnv) sendRaw(who *Claims, method, path, rawJSON string) (int, string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.srv.URL+path, strings.NewReader(rawJSON))
	if err != nil {
		e.t.Fatal(err)
	}
	if rawJSON != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if who != nil {
		req.Header.Set(PayloadHeader, token(*who))
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (e *changedEnv) sendJSON(who *Claims, method, path string, body any) (int, string) {
	e.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.sendRaw(who, method, path, string(raw))
}

func (e *changedEnv) seedRaw(docPath, rawJSON string) uint64 {
	e.t.Helper()
	srvUser := &Claims{Sub: "seed-srv", Kind: "workload"}
	code, body := e.sendRaw(srvUser, http.MethodPut, "/v1/documents/"+docPath, rawJSON)
	if code/100 != 2 {
		e.t.Fatalf("seed %s failed: %d %s", docPath, code, body)
	}
	var wr WriteResult
	if err := json.Unmarshal([]byte(body), &wr); err != nil {
		e.t.Fatalf("decode seed write result: %v (%s)", err, body)
	}
	return wr.Version
}

func (e *changedEnv) seed(docPath string, data map[string]any) uint64 {
	e.t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.seedRaw(docPath, string(raw))
}

func (e *changedEnv) expectStatus(label string, got, want int, body string) {
	e.t.Helper()
	if got != want {
		e.t.Errorf("%s: got HTTP %d, want %d (body: %s)", label, got, want, strings.TrimSpace(body))
	}
}

func (e *changedEnv) useRulesKeepIssues(body string) []firestore.Issue {
	e.t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + body + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		e.t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	dir := e.t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		e.t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		e.t.Fatalf("LoadDir failed: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		e.t.Fatal(err)
	}
	e.api.Rules = rules.New(rs)
	e.api.Firestore = m
	return res.Report.Issues
}

func TestChangedDemo(t *testing.T) {
	e := newChangedEnv(t)
	issues := e.useRulesKeepIssues(`
    match /posts/{id} {
      allow update: if !request.resource.data.diff(resource.data).affectedKeys().hasAny(['owner']);
    }
    match /frozen/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0;
    }
    match /edits/{id} {
      allow update: if request.resource.data.diff(resource.data).changedKeys().hasOnly(['title']);
    }
`)
	alice := &Claims{Sub: "alice"}

	e.seedRaw("posts/p1", `{"owner":"alice","title":"Draft","score":1}`)
	st1, body1 := e.sendRaw(alice, http.MethodPatch, "/v1/documents/posts/p1", `{"owner":"alice","title":"Published","score":1.0}`)

	e.seedRaw("frozen/f1", `{"owner":"alice","score":1}`)
	st2, body2 := e.sendRaw(alice, http.MethodPatch, "/v1/documents/frozen/f1", `{"owner":"alice","score":1.0}`)

	e.seedRaw("edits/e1", `{"owner":"alice","title":"Draft"}`)
	st3, body3 := e.sendRaw(alice, http.MethodPatch, "/v1/documents/edits/e1", `{"owner":"alice","title":"Edited","note":"added"}`)

	fmt.Println("Rule: !request.resource.data.diff(resource.data).affectedKeys().hasAny(['owner'])")
	fmt.Printf("  PATCH posts/p1 (owner unchanged, title changed, score 1 -> 1.0): HTTP %d\n", st1)
	fmt.Println("Rule: request.resource.data.diff(resource.data).affectedKeys().size() == 0")
	fmt.Printf("  PATCH frozen/f1 (owner unchanged, score 1 -> 1.0): HTTP %d\n", st2)
	fmt.Println("Rule: request.resource.data.diff(resource.data).changedKeys().hasOnly(['title'])")
	fmt.Printf("  PATCH edits/e1 (title changed, note added, owner unchanged): HTTP %d\n", st3)

	if len(issues) != 0 {
		t.Errorf("expected 0 import issues, got %+v", issues)
	}
	e.expectStatus("PATCH posts/p1 unchanged owner", st1, http.StatusOK, body1)
	e.expectStatus("PATCH frozen/f1 no-op size()==0", st2, http.StatusOK, body2)
	e.expectStatus("PATCH edits/e1 changedKeys excludes added note", st3, http.StatusOK, body3)
}

func TestChangedWriteModes(t *testing.T) {
	e := newChangedEnv(t)
	e.useRules(`
    match /noowner/{id} {
      allow update: if !request.resource.data.diff(resource.data).affectedKeys().hasAny(['owner']);
    }
    match /musttitle/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().hasAny(['title']);
    }
    match /noop/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0;
    }
`)
	alice := &Claims{Sub: "alice"}
	ownerVal := "owner-" + strconv.Itoa(rand.IntN(100000))
	titleA := "titleA-" + strconv.Itoa(rand.IntN(100000))
	titleB := "titleB-" + strconv.Itoa(rand.IntN(100000))
	otherOwner := "other-" + strconv.Itoa(rand.IntN(100000))

	type modeCase struct {
		name string
		run  func(docPath string, ver uint64, data map[string]any, mask []string) (int, string)
	}
	modes := []modeCase{
		{
			name: "set",
			run: func(docPath string, _ uint64, data map[string]any, _ []string) (int, string) {
				return e.sendJSON(alice, http.MethodPut, "/v1/documents/"+docPath, data)
			},
		},
		{
			name: "update",
			run: func(docPath string, _ uint64, data map[string]any, mask []string) (int, string) {
				u := "/v1/documents/" + docPath
				if len(mask) > 0 {
					u += "?updateMask=" + strings.Join(mask, ",")
				}
				return e.sendJSON(alice, http.MethodPatch, u, data)
			},
		},
		{
			name: "merge",
			run: func(docPath string, _ uint64, data map[string]any, mask []string) (int, string) {
				return e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
					Writes: []BatchWrite{{Op: "merge", Path: docPath, Data: data, UpdateMask: mask}},
				})
			},
		},
		{
			name: "batch-set",
			run: func(docPath string, _ uint64, data map[string]any, _ []string) (int, string) {
				return e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
					Writes: []BatchWrite{{Op: "set", Path: docPath, Data: data}},
				})
			},
		},
		{
			name: "batch-update",
			run: func(docPath string, _ uint64, data map[string]any, mask []string) (int, string) {
				return e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
					Writes: []BatchWrite{{Op: "update", Path: docPath, Data: data, UpdateMask: mask}},
				})
			},
		},
		{
			name: "transaction-merge",
			run: func(docPath string, ver uint64, data map[string]any, mask []string) (int, string) {
				return e.sendJSON(alice, http.MethodPost, "/v1/transactions/commit", CommitRequest{
					Reads:  []ReadVersion{{Path: docPath, Version: ver}},
					Writes: []BatchWrite{{Op: "merge", Path: docPath, Data: data, UpdateMask: mask}},
				})
			},
		},
		{
			name: "transaction-update",
			run: func(docPath string, ver uint64, data map[string]any, mask []string) (int, string) {
				return e.sendJSON(alice, http.MethodPost, "/v1/transactions/commit", CommitRequest{
					Reads:  []ReadVersion{{Path: docPath, Version: ver}},
					Writes: []BatchWrite{{Op: "update", Path: docPath, Data: data, UpdateMask: mask}},
				})
			},
		},
		{
			name: "transaction-set",
			run: func(docPath string, ver uint64, data map[string]any, _ []string) (int, string) {
				return e.sendJSON(alice, http.MethodPost, "/v1/transactions/commit", CommitRequest{
					Reads:  []ReadVersion{{Path: docPath, Version: ver}},
					Writes: []BatchWrite{{Op: "set", Path: docPath, Data: data}},
				})
			},
		},
	}

	for _, m := range modes {
		t.Run(m.name, func(_ *testing.T) {
			// 1. Re-sending unchanged owner with changed title is allowed by !affectedKeys().hasAny(['owner']).
			p1 := "noowner/" + e.nextID(m.name)
			v1 := e.seed(p1, map[string]any{"owner": ownerVal, "title": titleA})
			code, body := m.run(p1, v1, map[string]any{"owner": ownerVal, "title": titleB}, []string{"owner", "title"})
			e.expectStatus(m.name+" unchanged owner allowed", code, http.StatusOK, body)

			// 2. Changing owner is refused by !affectedKeys().hasAny(['owner']).
			p2 := "noowner/" + e.nextID(m.name)
			v2 := e.seed(p2, map[string]any{"owner": ownerVal, "title": titleA})
			code, body = m.run(p2, v2, map[string]any{"owner": otherOwner, "title": titleA}, []string{"owner", "title"})
			e.expectStatus(m.name+" changed owner refused", code, http.StatusForbidden, body)

			// 3. Naming title with the same value is refused by affectedKeys().hasAny(['title']).
			p3 := "musttitle/" + e.nextID(m.name)
			v3 := e.seed(p3, map[string]any{"owner": ownerVal, "title": titleA})
			code, body = m.run(p3, v3, map[string]any{"owner": ownerVal, "title": titleA}, []string{"owner", "title"})
			e.expectStatus(m.name+" same title refused", code, http.StatusForbidden, body)

			// 4. Changing title is allowed by affectedKeys().hasAny(['title']).
			code, body = m.run(p3, v3, map[string]any{"owner": ownerVal, "title": titleB}, []string{"owner", "title"})
			e.expectStatus(m.name+" changed title allowed", code, http.StatusOK, body)

			// 5. No-op write satisfies affectedKeys().size() == 0, while a real change is refused.
			p4 := "noop/" + e.nextID(m.name)
			v4 := e.seed(p4, map[string]any{"owner": ownerVal, "title": titleA})
			code, body = m.run(p4, v4, map[string]any{"owner": ownerVal, "title": titleA}, []string{"owner", "title"})
			e.expectStatus(m.name+" noop allowed", code, http.StatusOK, body)

			code, body = m.run(p4, v4, map[string]any{"owner": ownerVal, "title": titleB}, []string{"owner", "title"})
			e.expectStatus(m.name+" non-noop refused", code, http.StatusForbidden, body)
		})
	}

	// Multi-document batch and transaction: one write allowed, second write violating rule denies whole commit.
	b1 := "noowner/" + e.nextID("multi")
	b2 := "musttitle/" + e.nextID("multi")
	vb1 := e.seed(b1, map[string]any{"owner": ownerVal, "title": titleA})
	vb2 := e.seed(b2, map[string]any{"owner": ownerVal, "title": titleA})

	code, body := e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{
			{Op: "merge", Path: b1, Data: map[string]any{"owner": ownerVal, "title": titleB}},
			{Op: "update", Path: b2, Data: map[string]any{"title": titleA}}, // unchanged -> must fail
		},
	})
	e.expectStatus("multi-write batch fails when second write has unchanged required field", code, http.StatusForbidden, body)

	code, body = e.sendJSON(alice, http.MethodPost, "/v1/transactions/commit", CommitRequest{
		Reads: []ReadVersion{{Path: b1, Version: vb1}, {Path: b2, Version: vb2}},
		Writes: []BatchWrite{
			{Op: "merge", Path: b1, Data: map[string]any{"owner": ownerVal, "title": titleB}},
			{Op: "update", Path: b2, Data: map[string]any{"owner": ownerVal, "title": titleB}},
		},
	})
	e.expectStatus("multi-write transaction succeeds when all diff rules hold", code, http.StatusOK, body)
}

func TestChangedAddedRemovedNull(t *testing.T) {
	e := newChangedEnv(t)
	e.useRules(`
    match /addcheck/{id} {
      allow update: if request.resource.data.diff(resource.data).addedKeys().hasOnly(['extra'])
        && request.resource.data.diff(resource.data).addedKeys().hasAll(['extra'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['extra'])
        && request.resource.data.diff(resource.data).changedKeys().size() == 0
        && request.resource.data.diff(resource.data).removedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().hasOnly(['owner']);
    }
    match /remcheck/{id} {
      allow update: if request.resource.data.diff(resource.data).removedKeys().hasOnly(['gone'])
        && request.resource.data.diff(resource.data).removedKeys().hasAll(['gone'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['gone'])
        && request.resource.data.diff(resource.data).changedKeys().size() == 0
        && request.resource.data.diff(resource.data).addedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().hasOnly(['owner']);
    }
    match /nullcheck/{id} {
      allow update: if request.resource.data.diff(resource.data).changedKeys().hasOnly(['val'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['val'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['val'])
        && request.resource.data.diff(resource.data).addedKeys().size() == 0
        && request.resource.data.diff(resource.data).removedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().hasOnly(['owner']);
    }
    match /samecheck/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['owner', 'val']);
    }
    match /mixed/{id} {
      allow update: if request.resource.data.diff(resource.data).addedKeys().hasOnly(['a'])
        && request.resource.data.diff(resource.data).addedKeys().hasAll(['a'])
        && request.resource.data.diff(resource.data).removedKeys().hasOnly(['r'])
        && request.resource.data.diff(resource.data).removedKeys().hasAll(['r'])
        && request.resource.data.diff(resource.data).changedKeys().hasOnly(['c'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['c'])
        && request.resource.data.diff(resource.data).unchangedKeys().hasOnly(['u'])
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['u'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['a', 'r', 'c'])
        && request.resource.data.diff(resource.data).affectedKeys().hasAll(['a', 'r', 'c']);
    }
    match /empty/{id} {
      allow update: if request.resource.data.diff(resource.data).removedKeys().hasOnly(['owner'])
        && request.resource.data.diff(resource.data).removedKeys().hasAll(['owner'])
        && request.resource.data.diff(resource.data).unchangedKeys().size() == 0;
    }
`)
	alice := &Claims{Sub: "alice"}

	// Added field (non-null) via PATCH.
	p1 := "addcheck/" + e.nextID("add")
	e.seed(p1, map[string]any{"owner": "alice"})
	code, body := e.sendJSON(alice, http.MethodPatch, "/v1/documents/"+p1, map[string]any{"owner": "alice", "extra": "hi"})
	e.expectStatus("added non-null field", code, http.StatusOK, body)

	// Added field with null value via PATCH: counts in addedKeys and affectedKeys, NOT changedKeys.
	p2 := "addcheck/" + e.nextID("addnull")
	e.seed(p2, map[string]any{"owner": "alice"})
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p2, `{"owner":"alice","extra":null}`)
	e.expectStatus("added null field", code, http.StatusOK, body)

	// Counter-check: modifying existing field must fail addcheck (it's in changedKeys, not addedKeys).
	p3 := "addcheck/" + e.nextID("notadd")
	e.seed(p3, map[string]any{"owner": "alice", "extra": "old"})
	code, body = e.sendJSON(alice, http.MethodPatch, "/v1/documents/"+p3, map[string]any{"owner": "alice", "extra": "new"})
	e.expectStatus("modifying existing field fails addedKeys check", code, http.StatusForbidden, body)

	// Removed field via set (PUT omitting 'gone').
	p4 := "remcheck/" + e.nextID("remset")
	e.seed(p4, map[string]any{"owner": "alice", "gone": "bye"})
	code, body = e.sendJSON(alice, http.MethodPut, "/v1/documents/"+p4, map[string]any{"owner": "alice"})
	e.expectStatus("removed field via set", code, http.StatusOK, body)

	// Removed field via updateMask omitting key from data (PATCH).
	p5 := "remcheck/" + e.nextID("rempatch")
	e.seed(p5, map[string]any{"owner": "alice", "gone": nil})
	code, body = e.sendJSON(alice, http.MethodPatch, "/v1/documents/"+p5+"?updateMask=owner,gone", map[string]any{"owner": "alice"})
	e.expectStatus("removed null field via PATCH updateMask", code, http.StatusOK, body)

	// Removed field via merge with updateMask omitting key from data.
	p6 := "remcheck/" + e.nextID("remmerge")
	e.seed(p6, map[string]any{"owner": "alice", "gone": 42})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{Op: "merge", Path: p6, Data: map[string]any{"owner": "alice"}, UpdateMask: []string{"owner", "gone"}}},
	})
	e.expectStatus("removed field via merge updateMask", code, http.StatusOK, body)

	// Value becoming null: counts in changedKeys and affectedKeys, NOT removedKeys.
	p7 := "nullcheck/" + e.nextID("tonull")
	e.seed(p7, map[string]any{"owner": "alice", "val": "present"})
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p7, `{"owner":"alice","val":null}`)
	e.expectStatus("value becoming null counts in changedKeys+affectedKeys", code, http.StatusOK, body)

	// Null becoming non-null: counts in changedKeys and affectedKeys, NOT addedKeys.
	p8 := "nullcheck/" + e.nextID("fromnull")
	e.seedRaw(p8, `{"owner":"alice","val":null}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p8, `{"owner":"alice","val":"back"}`)
	e.expectStatus("null becoming non-null counts in changedKeys+affectedKeys", code, http.StatusOK, body)

	// Null staying null: unchanged!
	p9 := "samecheck/" + e.nextID("nullsame")
	e.seedRaw(p9, `{"owner":"alice","val":null}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p9, `{"owner":"alice","val":null}`)
	e.expectStatus("null staying null is unchanged", code, http.StatusOK, body)

	// Counter-check: value becoming null fails samecheck (affectedKeys().size() == 0).
	p10 := "samecheck/" + e.nextID("nullnotfree")
	e.seedRaw(p10, `{"owner":"alice","val":"x"}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p10, `{"owner":"alice","val":null}`)
	e.expectStatus("value becoming null fails affectedKeys().size() == 0", code, http.StatusForbidden, body)

	// All four partitions simultaneously (added 'a', removed 'r', changed 'c' -> null, unchanged 'u').
	p11 := "mixed/" + e.nextID("mix")
	e.seedRaw(p11, `{"r":1,"c":"before","u":"same"}`)
	code, body = e.sendRaw(alice, http.MethodPut, "/v1/documents/"+p11, `{"a":true,"c":null,"u":"same"}`)
	e.expectStatus("all four partitions in one set", code, http.StatusOK, body)

	// Emptying a document completely via PUT {}.
	p12 := "empty/" + e.nextID("clear")
	e.seedRaw(p12, `{"owner":"alice"}`)
	code, body = e.sendRaw(alice, http.MethodPut, "/v1/documents/"+p12, `{}`)
	e.expectStatus("clearing all fields via PUT {}", code, http.StatusOK, body)
}

func TestChangedTransforms(t *testing.T) {
	e := newChangedEnv(t)
	e.useRules(`
    match /changed/{id} {
      allow update: if request.resource.data.diff(resource.data).changedKeys().hasOnly(['target'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['target'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['target'])
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['owner']);
    }
    match /added/{id} {
      allow update: if request.resource.data.diff(resource.data).addedKeys().hasOnly(['target'])
        && request.resource.data.diff(resource.data).addedKeys().hasAll(['target'])
        && request.resource.data.diff(resource.data).changedKeys().size() == 0;
    }
    match /noop/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['owner', 'target']);
    }
`)
	alice := &Claims{Sub: "alice"}

	// 1. serverTimestamp changing existing field -> changedKeys + affectedKeys.
	p1 := "changed/" + e.nextID("ts")
	e.seed(p1, map[string]any{"owner": "alice", "target": "2020-01-01T00:00:00.000000Z"})
	code, body := e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p1,
			Transforms: []Transform{{Field: "target", Op: TransformServerTimestamp}},
		}},
	})
	e.expectStatus("serverTimestamp on existing field counts as changed", code, http.StatusOK, body)

	// 2. serverTimestamp adding new field -> addedKeys + affectedKeys.
	p2 := "added/" + e.nextID("tsadd")
	e.seed(p2, map[string]any{"owner": "alice"})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p2,
			Transforms: []Transform{{Field: "target", Op: TransformServerTimestamp}},
		}},
	})
	e.expectStatus("serverTimestamp on missing field counts as added", code, http.StatusOK, body)

	// 3. Nested serverTimestamp (target.at) counts top-level 'target' as changed.
	p3 := "changed/" + e.nextID("tsnested")
	e.seed(p3, map[string]any{"owner": "alice", "target": map[string]any{"at": "2020-01-01T00:00:00.000000Z"}})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "merge",
			Path:       p3,
			Transforms: []Transform{{Field: "target.at", Op: TransformServerTimestamp}},
		}},
	})
	e.expectStatus("nested serverTimestamp counts top-level field as changed", code, http.StatusOK, body)

	// 4. increment(1) changes count; increment(0) and increment(0.0) leave count unchanged.
	p4 := "changed/" + e.nextID("inc")
	e.seed(p4, map[string]any{"owner": "alice", "target": 5})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p4,
			Transforms: []Transform{{Field: "target", Op: TransformIncrement, Value: 1}},
		}},
	})
	e.expectStatus("increment(1) counts as changed", code, http.StatusOK, body)

	p5 := "noop/" + e.nextID("inc0")
	e.seed(p5, map[string]any{"owner": "alice", "target": 5})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p5,
			Transforms: []Transform{{Field: "target", Op: TransformIncrement, Value: 0}},
		}},
	})
	e.expectStatus("increment(0) is unchanged", code, http.StatusOK, body)

	// increment(0) on a missing field creates 0 -> addedKeys!
	p5b := "added/" + e.nextID("inc0add")
	e.seed(p5b, map[string]any{"owner": "alice"})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p5b,
			Transforms: []Transform{{Field: "target", Op: TransformIncrement, Value: 0}},
		}},
	})
	e.expectStatus("increment(0) on missing field counts as added", code, http.StatusOK, body)

	// 5. arrayUnion: new element changes, already-present element is unchanged.
	p6 := "changed/" + e.nextID("au")
	e.seed(p6, map[string]any{"owner": "alice", "target": []any{"a"}})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p6,
			Transforms: []Transform{{Field: "target", Op: TransformArrayUnion, Value: []any{"b"}}},
		}},
	})
	e.expectStatus("arrayUnion adding new element counts as changed", code, http.StatusOK, body)

	p7 := "noop/" + e.nextID("aunoop")
	e.seed(p7, map[string]any{"owner": "alice", "target": []any{"a"}})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p7,
			Transforms: []Transform{{Field: "target", Op: TransformArrayUnion, Value: []any{"a"}}},
		}},
	})
	e.expectStatus("arrayUnion with existing element is unchanged", code, http.StatusOK, body)

	// 6. arrayRemove: present element changes, absent element is unchanged.
	p8 := "changed/" + e.nextID("ar")
	e.seed(p8, map[string]any{"owner": "alice", "target": []any{"a", "b"}})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p8,
			Transforms: []Transform{{Field: "target", Op: TransformArrayRemove, Value: []any{"b"}}},
		}},
	})
	e.expectStatus("arrayRemove removing present element counts as changed", code, http.StatusOK, body)

	p9 := "noop/" + e.nextID("arnoop")
	e.seed(p9, map[string]any{"owner": "alice", "target": []any{"a"}})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p9,
			Transforms: []Transform{{Field: "target", Op: TransformArrayRemove, Value: []any{"z"}}},
		}},
	})
	e.expectStatus("arrayRemove with absent element is unchanged", code, http.StatusOK, body)

	// 7. maximum and minimum: both changed and unchanged sides, including inside a transaction.
	p10 := "changed/" + e.nextID("max")
	v10 := e.seed(p10, map[string]any{"owner": "alice", "target": 5})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/transactions/commit", CommitRequest{
		Reads: []ReadVersion{{Path: p10, Version: v10}},
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p10,
			Transforms: []Transform{{Field: "target", Op: TransformMaximum, Value: 10}},
		}},
	})
	e.expectStatus("maximum(10) on 5 counts as changed", code, http.StatusOK, body)

	p11 := "noop/" + e.nextID("maxnoop")
	e.seed(p11, map[string]any{"owner": "alice", "target": 5})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p11,
			Transforms: []Transform{{Field: "target", Op: TransformMaximum, Value: 3}},
		}},
	})
	e.expectStatus("maximum(3) on 5 is unchanged", code, http.StatusOK, body)

	p12 := "changed/" + e.nextID("min")
	e.seed(p12, map[string]any{"owner": "alice", "target": 5})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p12,
			Transforms: []Transform{{Field: "target", Op: TransformMinimum, Value: 2}},
		}},
	})
	e.expectStatus("minimum(2) on 5 counts as changed", code, http.StatusOK, body)

	p13 := "noop/" + e.nextID("minnoop")
	e.seed(p13, map[string]any{"owner": "alice", "target": 5})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p13,
			Transforms: []Transform{{Field: "target", Op: TransformMinimum, Value: 9}},
		}},
	})
	e.expectStatus("minimum(9) on 5 is unchanged", code, http.StatusOK, body)

	// Counter-check: serverTimestamp must be refused by noop rule (affectedKeys().size() == 0).
	p14 := "noop/" + e.nextID("tsrefused")
	e.seed(p14, map[string]any{"owner": "alice", "target": "2020-01-01T00:00:00.000000Z"})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       p14,
			Transforms: []Transform{{Field: "target", Op: TransformServerTimestamp}},
		}},
	})
	e.expectStatus("serverTimestamp refused by affectedKeys().size() == 0", code, http.StatusForbidden, body)
}

func TestChangedNestedMapsAndLists(t *testing.T) {
	e := newChangedEnv(t)
	e.useRules(`
    match /metaonly/{id} {
      allow update: if request.resource.data.diff(resource.data).changedKeys().hasOnly(['meta'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['meta'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['meta'])
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['owner']);
    }
    match /tagsonly/{id} {
      allow update: if request.resource.data.diff(resource.data).changedKeys().hasOnly(['tags'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['tags'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['tags'])
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['owner']);
    }
    match /noop/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0;
    }
`)
	alice := &Claims{Sub: "alice"}

	// Deep nested map change via dotted updateMask counts top-level 'meta'.
	p1 := "metaonly/" + e.nextID("deep")
	e.seedRaw(p1, `{"owner":"alice","meta":{"inner":{"x":1,"y":2}}}`)
	code, body := e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p1+"?updateMask=meta.inner.x", `{"meta":{"inner":{"x":9}}}`)
	e.expectStatus("deep nested map update counts top-level meta", code, http.StatusOK, body)

	// Deleting a nested key inside a map counts top-level 'meta' as changed (not removed!).
	p2 := "metaonly/" + e.nextID("delnested")
	e.seedRaw(p2, `{"owner":"alice","meta":{"a":1,"b":2}}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p2+"?updateMask=meta.b", `{"meta":{}}`)
	e.expectStatus("deleting nested map key counts top-level meta as changed", code, http.StatusOK, body)

	// Adding a nested key with null value counts top-level 'meta' as changed.
	p3 := "metaonly/" + e.nextID("nullnested")
	e.seedRaw(p3, `{"owner":"alice","meta":{"a":1}}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p3, `{"owner":"alice","meta":{"a":1,"b":null}}`)
	e.expectStatus("adding nested null key counts top-level meta as changed", code, http.StatusOK, body)

	// Map with identical entries in different key order (including nested inside map and list) is UNCHANGED.
	p4 := "noop/" + e.nextID("maporder")
	e.seedRaw(p4, `{"owner":"alice","meta":{"a":1,"b":{"k1":"v1","k2":"v2"}},"tags":[{"x":1,"y":2}]}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p4, `{"tags":[{"y":2,"x":1}],"meta":{"b":{"k2":"v2","k1":"v1"},"a":1},"owner":"alice"}`)
	e.expectStatus("reordered map keys are unchanged", code, http.StatusOK, body)

	// Counter-check: reordered map keys must NOT satisfy metaonly (changedKeys must be empty).
	p5 := "metaonly/" + e.nextID("maporderno")
	e.seedRaw(p5, `{"owner":"alice","meta":{"a":1,"b":2}}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p5, `{"owner":"alice","meta":{"b":2,"a":1}}`)
	e.expectStatus("reordered map keys refused when meta must change", code, http.StatusForbidden, body)

	// List order matters: swapping elements counts top-level 'tags' as changed.
	p6 := "tagsonly/" + e.nextID("listorder")
	e.seedRaw(p6, `{"owner":"alice","tags":["a","b"]}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p6, `{"owner":"alice","tags":["b","a"]}`)
	e.expectStatus("reordered list counts as changed", code, http.StatusOK, body)

	// Counter-check: reordered list is refused by noop rule (affectedKeys().size() == 0).
	p7 := "noop/" + e.nextID("listorderno")
	e.seedRaw(p7, `{"owner":"alice","tags":[1,2]}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p7, `{"owner":"alice","tags":[2,1]}`)
	e.expectStatus("reordered list refused by affectedKeys().size() == 0", code, http.StatusForbidden, body)

	// Change inside a map nested inside a list counts top-level 'tags'.
	p8 := "tagsonly/" + e.nextID("listnested")
	e.seedRaw(p8, `{"owner":"alice","tags":[{"id":1,"v":"a"}]}`)
	code, body = e.sendRaw(alice, http.MethodPut, "/v1/documents/"+p8, `{"owner":"alice","tags":[{"id":1,"v":"b"}]}`)
	e.expectStatus("nested change inside list counts top-level tags", code, http.StatusOK, body)

	// Identical list in same order is unchanged.
	p9 := "noop/" + e.nextID("listsame")
	e.seedRaw(p9, `{"owner":"alice","tags":["a","b"]}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p9, `{"owner":"alice","tags":["a","b"]}`)
	e.expectStatus("identical list in same order is unchanged", code, http.StatusOK, body)
}

func TestChangedOneAndOnePointZero(t *testing.T) {
	e := newChangedEnv(t)
	e.useRules(`
    match /noop/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['n']);
    }
    match /mustchange/{id} {
      allow update: if request.resource.data.diff(resource.data).changedKeys().hasOnly(['n'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['n']);
    }
`)
	alice := &Claims{Sub: "alice"}

	// 1 -> 1.0 via PATCH (raw JSON).
	p1 := "noop/" + e.nextID("int2float")
	e.seedRaw(p1, `{"n":1}`)
	code, body := e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p1, `{"n":1.0}`)
	e.expectStatus("PATCH 1 -> 1.0 is unchanged", code, http.StatusOK, body)

	// 1 -> 1.0 with explicit double type via set in batch (tests type-only change on set too!).
	p2 := "noop/" + e.nextID("setdouble")
	e.seedRaw(p2, `{"n":1}`)
	code, body = e.sendRaw(alice, http.MethodPost, "/v1/batch", `{"writes":[{"op":"set","path":"`+p2+`","data":{"n":1.0},"types":{"n":"double"}}]}`)
	e.expectStatus("batch set 1 -> 1.0 (type double) is unchanged", code, http.StatusOK, body)

	// 1.0 (stored as double) -> 1 (int) via merge.
	p3 := "noop/" + e.nextID("double2int")
	codeSeed, bodySeed := e.sendRaw(&Claims{Sub: "srv", Kind: "workload"}, http.MethodPost, "/v1/batch",
		`{"writes":[{"op":"set","path":"`+p3+`","data":{"n":1.0},"types":{"n":"double"}}]}`)
	if codeSeed/100 != 2 {
		t.Fatalf("seed double failed: %d %s", codeSeed, bodySeed)
	}
	code, body = e.sendRaw(alice, http.MethodPost, "/v1/batch", `{"writes":[{"op":"merge","path":"`+p3+`","data":{"n":1}}]}`)
	e.expectStatus("merge 1.0 (double) -> 1 (int) is unchanged", code, http.StatusOK, body)

	// 1 vs 1.0 inside a nested map and inside a list.
	p4 := "noop/" + e.nextID("nestednum")
	e.seedRaw(p4, `{"n":{"a":1,"b":[0,1,2]}}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p4, `{"n":{"b":[0.0,1.0,2.0],"a":1.0}}`)
	e.expectStatus("nested 1 vs 1.0 in map and list is unchanged", code, http.StatusOK, body)

	// Counter-check: 1 -> 1.0 must NOT satisfy mustchange.
	p5 := "mustchange/" + e.nextID("same1")
	e.seedRaw(p5, `{"n":1}`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p5, `{"n":1.0}`)
	e.expectStatus("1 -> 1.0 refused when n must change", code, http.StatusForbidden, body)

	// Both sides of the boundary: 1 -> 1.5, 1 -> "1", 1 -> true, and large int 2^53 vs 2^53+1 all count as changed.
	for _, tc := range []struct {
		name string
		old  string
		next string
	}{
		{"1_to_1.5", `{"n":1}`, `{"n":1.5}`},
		{"1_to_string_1", `{"n":1}`, `{"n":"1"}`},
		{"1_to_bool_true", `{"n":1}`, `{"n":true}`},
		{"large_int_past_2_53", `{"n":9007199254740992}`, `{"n":9007199254740993}`},
	} {
		p := "mustchange/" + e.nextID(tc.name)
		e.seedRaw(p, tc.old)
		code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+p, tc.next)
		e.expectStatus(tc.name+" counts as changed", code, http.StatusOK, body)

		pn := "noop/" + e.nextID(tc.name)
		e.seedRaw(pn, tc.old)
		code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+pn, tc.next)
		e.expectStatus(tc.name+" refused by noop rule", code, http.StatusForbidden, body)
	}
}

func TestChangedAllFiveOperationsAndOddNames(t *testing.T) {
	e := newChangedEnv(t)
	e.useRules(`
    match /ops/{id} {
      allow write: if !('owner' in request.resource.data.diff(resource.data).affectedKeys())
        && 'title' in request.resource.data.diff(resource.data).changedKeys()
        && request.resource.data.diff(resource.data).addedKeys().size() > 0
        && request.resource.data.diff(resource.data).removedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().size() >= 1;
    }
    match /odd/{id} {
      allow update: if !request.resource.data.diff(resource.data).affectedKeys().hasAny(['first name', 'a.b', 'café'])
        && request.resource.data.diff(resource.data).changedKeys().hasOnly(['k-1'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['k-1']);
    }
`)
	alice := &Claims{Sub: "alice"}

	// Create on an `allow write` rule using diff() must fail closed (403, not 201 or 500).
	pCreate := "ops/" + e.nextID("create")
	code, body := e.sendJSON(alice, http.MethodPost, "/v1/documents/"+pCreate, map[string]any{"owner": "alice", "title": "hi"})
	e.expectStatus("create on diff() rule fails closed", code, http.StatusForbidden, body)

	// Update satisfying all five methods with 'in', 'size() > 0', 'size() == 0', 'size() >= 1'.
	pOps := "ops/" + e.nextID("ok")
	e.seed(pOps, map[string]any{"owner": "alice", "title": "old"})
	code, body = e.sendJSON(alice, http.MethodPatch, "/v1/documents/"+pOps, map[string]any{"owner": "alice", "title": "new", "extra": 1})
	e.expectStatus("all five diff operations satisfied", code, http.StatusOK, body)

	// Missing added key fails addedKeys().size() > 0.
	pOps2 := "ops/" + e.nextID("noadd")
	e.seed(pOps2, map[string]any{"owner": "alice", "title": "old"})
	code, body = e.sendJSON(alice, http.MethodPatch, "/v1/documents/"+pOps2, map[string]any{"owner": "alice", "title": "new"})
	e.expectStatus("no added key fails addedKeys().size() > 0", code, http.StatusForbidden, body)

	// Odd characters in field names: spaces, dots (escaped in updateMask), hyphens, unicode.
	pOdd := "odd/" + e.nextID("odd")
	e.seed(pOdd, map[string]any{"first name": "Ada", "a.b": 1, "café": "yes", "k-1": "old"})
	code, body = e.sendJSON(alice, http.MethodPatch, "/v1/documents/"+pOdd, map[string]any{
		"first name": "Ada",
		"a.b":        1.0,
		"café":       "yes",
		"k-1":        "new",
	})
	e.expectStatus("odd field names unchanged except k-1 allowed", code, http.StatusOK, body)

	// Changing dotted key 'a.b' via backticked updateMask must be caught as affected!
	pOdd2 := "odd/" + e.nextID("odddot")
	e.seed(pOdd2, map[string]any{"first name": "Ada", "a.b": 1, "café": "yes", "k-1": "old"})
	code, body = e.sendJSON(alice, http.MethodPost, "/v1/batch", CommitRequest{
		Writes: []BatchWrite{{
			Op:         "update",
			Path:       pOdd2,
			Data:       map[string]any{"a.b": 2, "k-1": "new"},
			UpdateMask: []string{"`a.b`", "`k-1`"},
		}},
	})
	e.expectStatus("changing dotted top-level field a.b refused", code, http.StatusForbidden, body)
}

// TestChangedOldImportedAndNativeCedarUnchanged verifies that:
//  1. Native Cedar rulesets (not imported from Firestore) still receive every field
//     the write names in context.updateMask.
//  2. Rules imported before this change (whose compiled Cedar reads context.updateMask)
//     keep their answers until they are imported again.
func TestChangedOldImportedAndNativeCedarUnchanged(t *testing.T) {
	alice := &Claims{Sub: "alice"}

	t.Run("native_cedar_updateMask", func(t *testing.T) {
		e := newChangedEnv(t)
		dir := t.TempDir()
		schema := `entity User;
entity Workload;
entity Collection;
entity Doc in [Collection] {
  "owner"?: String,
  "title"?: String,
};
action "create" appliesTo {
  principal: [User, Workload],
  resource: [Doc],
  context: {},
};
action "update" appliesTo {
  principal: [User, Workload],
  resource: [Doc],
  context: {
    "updateMask"?: Set<String>,
  },
};
`
		policies := `permit(principal is Workload, action == Action::"create", resource is Doc);
permit(principal is User, action == Action::"update", resource is Doc)
when { context has updateMask && context.updateMask.contains("owner") };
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
		e.api.Rules = rules.New(rs)
		e.api.Types = map[string]string{"docs": "Doc"}
		e.api.Firestore = nil

		e.seedRaw("docs/d1", `{"owner":"alice","title":"old"}`)

		// PATCH naming unchanged 'owner' MUST still include "owner" in context.updateMask.
		code, body := e.sendRaw(alice, http.MethodPatch, "/v1/documents/docs/d1", `{"owner":"alice","title":"new"}`)
		e.expectStatus("native Cedar still sees named unchanged owner in context.updateMask", code, http.StatusOK, body)

		// PATCH not naming 'owner' does NOT include "owner" in context.updateMask.
		code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/docs/d1", `{"title":"newer"}`)
		e.expectStatus("native Cedar rejects when owner omitted from updateMask", code, http.StatusForbidden, body)
	})

	t.Run("old_imported_rules_keep_answers", func(t *testing.T) {
		e := newChangedEnv(t)
		dir := t.TempDir()
		schema := `entity User;
entity Agent;
entity Function;
entity Workload;
entity Anonymous;
entity Operator;
entity System;
entity Collection;
type FirestoreContext = {
  "params"?: {
    "__id__"?: String,
    "id"?: String,
  },
  "paramSizes"?: {
    "__id__"?: Long,
    "id"?: Long,
  },
  "updateMask"?: Set<String>,
  "limit"?: Long,
  "search"?: Bool,
};
entity Posts in [Collection] {
  "__keys__"?: Set<String>,
  "owner"?: String,
  "title"?: String,
  "__next__"?: {
    "__keys__"?: Set<String>,
    "owner"?: String,
    "title"?: String,
  },
};
action "create" appliesTo {
  principal: [User, Agent, Function, Workload, Anonymous, Operator, System],
  resource: [Posts],
  context: FirestoreContext,
};
action "update" appliesTo {
  principal: [User, Agent, Function, Workload, Anonymous, Operator, System],
  resource: [Posts],
  context: FirestoreContext,
};
`
		policies := `permit(principal is Workload, action == Action::"create", resource is Posts);
permit(principal is User, action == Action::"update", resource is Posts)
when { context has updateMask && !(context.updateMask.containsAny(["owner"])) };
`
		manifest := `{
  "version": 1,
  "workloads": true,
  "types": [
    {
      "name": "Posts",
      "template": "posts/{id}",
      "collection": "posts",
      "fields": {
        "owner": {"kind": "String"},
        "title": {"kind": "String"}
      }
    }
  ],
  "matches": ["posts/{id}"]
}
`
		if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "policies.cedar"), []byte(policies), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "paths.json"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		rs, err := rules.LoadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		m, err := firestore.LoadManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		e.api.Rules = rules.New(rs)
		e.api.Firestore = m

		e.seedRaw("posts/old1", `{"owner":"alice","title":"old"}`)

		// Pre-change imported rules read context.updateMask: PATCH naming unchanged 'owner' MUST still be refused.
		code, body := e.sendRaw(alice, http.MethodPatch, "/v1/documents/posts/old1", `{"owner":"alice","title":"new"}`)
		e.expectStatus("previously imported rules keep refusing unchanged named owner", code, http.StatusForbidden, body)

		// PATCH naming only 'title' still succeeds.
		code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/posts/old1", `{"title":"new"}`)
		e.expectStatus("previously imported rules allow update omitting owner", code, http.StatusOK, body)
	})
}
