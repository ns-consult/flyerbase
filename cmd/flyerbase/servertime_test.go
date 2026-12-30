package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestServerTimeRulesReplay(t *testing.T) {
	t.Parallel()

	rulesSrc := `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /posts/{id} {
      allow create: if request.resource.data.createdAt == request.time;
      allow update: if request.resource.data.updatedAt == request.time;
    }
    match /audit/{id} {
      allow create: if request.resource.data.at == request.time
        && getAfter(/databases/$(database)/documents/posts/$(id)).data.createdAt == request.time;
    }
    match /odd/{id} {
      allow create: if request.resource.data['meta.ts'] == request.time
        && request.resource.data['created at'] == request.time;
    }
    match /tickets/{id} {
      allow get: if request.time < resource.data.expiresAt;
    }
  }
}
`
	tmp := t.TempDir()
	rulesPath := filepath.Join(tmp, "firestore.rules")
	if err := os.WriteFile(rulesPath, []byte(rulesSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(tmp, "imported")
	var impOut, impErr bytes.Buffer
	if err := rulesCmd([]string{"import", "-min-coverage", "100", "-out", outDir, rulesPath}, &impOut, &impErr); err != nil {
		t.Fatalf("rules import failed: %v\nstdout: %s\nstderr: %s", err, impOut.String(), impErr.String())
	}

	casesLines := []string{
		// create with serverTimestamps matches request.time.
		`{"id":"create-st","auth":{"uid":"alice"},"writes":[{"create":"posts/p1","data":{"title":"Hi"},"serverTimestamps":["createdAt"]}]}`,
		// set creating new doc with serverTimestamps matches request.time.
		`{"id":"set-create-st","auth":{"uid":"alice"},"writes":[{"set":"posts/p2","data":{"title":"SetNew"},"serverTimestamps":["createdAt"]}]}`,
		// set overwriting existing doc with serverTimestamps matches request.time.
		`{"id":"set-update-st","auth":{"uid":"alice"},"documents":{"posts/p3":{"title":"Old"}},"writes":[{"set":"posts/p3","data":{"title":"New"},"serverTimestamps":["updatedAt"]}]}`,
		// update with data + serverTimestamps matches request.time.
		`{"id":"update-st","auth":{"uid":"alice"},"documents":{"posts/p4":{"title":"Old"}},"writes":[{"update":"posts/p4","data":{"title":"New"},"serverTimestamps":["updatedAt"]}]}`,
		// update with empty data + serverTimestamps matches request.time.
		`{"id":"update-only-st","auth":{"uid":"alice"},"documents":{"posts/p5":{"title":"Old"}},"writes":[{"update":"posts/p5","data":{},"serverTimestamps":["updatedAt"]}]}`,
		// Multi-write batch: both writes get the same answer time and getAfter sees it.
		`{"id":"batch-st","auth":{"uid":"alice"},"writes":[{"create":"posts/b1","data":{"title":"Hi"},"serverTimestamps":["createdAt"]},{"create":"audit/b1","data":{"kind":"post"},"serverTimestamps":["at"]}]}`,
		// Odd top-level field names (dot and space) are treated as whole top-level field names.
		`{"id":"odd-names-st","auth":{"uid":"alice"},"writes":[{"create":"odd/o1","data":{},"serverTimestamps":["meta.ts","created at"]}]}`,
		// Millisecond boundary: client time in same millisecond as answer's at equals request.time.
		`{"id":"same-ms-allowed","auth":{"uid":"alice"},"writes":[{"create":"posts/ms1","data":{"createdAt":"2026-07-01T12:00:00.123000Z"}}]}`,
		// Millisecond boundary: client time +1ms off does NOT equal request.time.
		`{"id":"plus-1ms-denied","auth":{"uid":"alice"},"writes":[{"create":"posts/ms2","data":{"createdAt":"2026-07-01T12:00:00.124000Z"}}]}`,
		// Millisecond boundary: client time -1ms off does NOT equal request.time.
		`{"id":"minus-1ms-denied","auth":{"uid":"alice"},"writes":[{"create":"posts/ms3","data":{"createdAt":"2026-07-01T12:00:00.122999Z"}}]}`,
		// Read uses answer's at as request.time (both allowed and denied sides).
		`{"id":"read-before-exp","auth":{"uid":"alice"},"documents":{"tickets/t1":{"expiresAt":"2026-07-01T13:00:00Z"}},"get":"tickets/t1"}`,
		`{"id":"read-after-exp","auth":{"uid":"alice"},"documents":{"tickets/t2":{"expiresAt":"2026-07-01T11:00:00Z"}},"get":"tickets/t2"}`,
	}
	answersLines := []string{
		`{"id":"create-st","allowed":true,"at":"2026-07-01T12:00:00.123456Z"}`,
		`{"id":"set-create-st","allowed":true,"at":"2026-07-01T12:00:00.123456Z"}`,
		`{"id":"set-update-st","allowed":true,"at":"2026-07-01T12:00:00.123456Z"}`,
		`{"id":"update-st","allowed":true,"at":"2026-07-01T12:00:00.123456Z"}`,
		`{"id":"update-only-st","allowed":true,"at":"2026-07-01T12:00:00.123456Z"}`,
		`{"id":"batch-st","allowed":true,"at":"2026-07-01T12:00:00.123456Z"}`,
		`{"id":"odd-names-st","allowed":true,"at":"2026-07-01T12:00:00.123456Z"}`,
		`{"id":"same-ms-allowed","allowed":true,"at":"2026-07-01T12:00:00.123999Z"}`,
		`{"id":"plus-1ms-denied","allowed":false,"at":"2026-07-01T12:00:00.123456Z"}`,
		`{"id":"minus-1ms-denied","allowed":false,"at":"2026-07-01T12:00:00.123456Z"}`,
		`{"id":"read-before-exp","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"read-after-exp","allowed":false,"at":"2026-07-01T12:00:00Z"}`,
	}

	casesPath := filepath.Join(tmp, "cases.jsonl")
	answersPath := filepath.Join(tmp, "answers.jsonl")
	if err := os.WriteFile(casesPath, []byte(strings.Join(casesLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(answersPath, []byte(strings.Join(answersLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var repOut, repErr bytes.Buffer
	if err := rulesCmd([]string{"replay", "-strict", "-json", "-cases", casesPath, "-firestore", answersPath, outDir}, &repOut, &repErr); err != nil {
		t.Fatalf("rules replay -strict failed: %v\nstdout:\n%s\nstderr:\n%s", err, repOut.String(), repErr.String())
	}
	var rep replayReport
	if err := json.Unmarshal(repOut.Bytes(), &rep); err != nil {
		t.Fatalf("decode replay JSON: %v\n%s", err, repOut.String())
	}
	if rep.Cases != len(casesLines) || rep.Agree != len(casesLines) || len(rep.Rest) != 0 {
		t.Fatalf("replay did not agree on all cases: %+v", rep)
	}
}

func TestServerTimeRulesRecord(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var userCommits [][]map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, ":securityRules"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}\n")
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/databases/(default)/documents"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}\n")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":commit"):
			var body struct {
				Writes []map[string]any `json:"writes"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.Header.Get("Authorization") != "Bearer owner" {
				mu.Lock()
				userCommits = append(userCommits, body.Writes)
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"writeResults":[]}`+"\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	tmp := t.TempDir()
	rulesPath := filepath.Join(tmp, "firestore.rules")
	if err := os.WriteFile(rulesPath, []byte("rules_version = '2';\nservice cloud.firestore { match /databases/{d}/documents { match /{p=**} { allow read, write: if true; } } }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	casesLines := []string{
		`{"id":"c1","auth":{"uid":"alice"},"writes":[{"create":"posts/p1","data":{"title":"Hi"},"serverTimestamps":["createdAt"]}]}`,
		`{"id":"c2","auth":{"uid":"alice"},"writes":[{"set":"posts/p2","data":{"title":"Set"},"serverTimestamps":["createdAt","updatedAt"]}]}`,
		`{"id":"c3","auth":{"uid":"alice"},"documents":{"posts/p3":{"title":"Old"}},"writes":[{"update":"posts/p3","data":{"title":"New"},"serverTimestamps":["updatedAt"]}]}`,
		`{"id":"c4","auth":{"uid":"alice"},"documents":{"posts/p4":{"title":"Old"}},"writes":[{"update":"posts/p4","data":{},"serverTimestamps":["meta.ts"]}]}`,
	}
	casesPath := filepath.Join(tmp, "cases.jsonl")
	outPath := filepath.Join(tmp, "answers.jsonl")
	if err := os.WriteFile(casesPath, []byte(strings.Join(casesLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	addr := strings.TrimPrefix(srv.URL, "http://")
	var out, errOut bytes.Buffer
	if err := rulesCmd([]string{"record", "-cases", casesPath, "-out", outPath, "-emulator", addr, rulesPath}, &out, &errOut); err != nil {
		t.Fatalf("rules record failed: %v\nstdout: %s\nstderr: %s", err, out.String(), errOut.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(userCommits) != 4 {
		t.Fatalf("got %d user commits to emulator, want 4", len(userCommits))
	}

	checkServerTimestamps := func(label string, write map[string]any, wantFieldPaths []string, forbiddenInData []string) {
		t.Helper()
		upd, _ := write["update"].(map[string]any)
		fields, _ := upd["fields"].(map[string]any)
		for _, k := range forbiddenInData {
			if _, ok := fields[k]; ok {
				t.Errorf("%s: serverTimestamp field %q should not be in update.fields", label, k)
			}
		}
		rawTransforms, _ := write["updateTransforms"].([]any)
		if len(rawTransforms) != len(wantFieldPaths) {
			t.Fatalf("%s: updateTransforms=%v, want %d entries (%v)", label, rawTransforms, len(wantFieldPaths), wantFieldPaths)
		}
		got := map[string]string{}
		for _, item := range rawTransforms {
			m, _ := item.(map[string]any)
			fp, _ := m["fieldPath"].(string)
			sv, _ := m["setToServerValue"].(string)
			got[fp] = sv
		}
		for _, fp := range wantFieldPaths {
			if got[fp] != "REQUEST_TIME" {
				t.Errorf("%s: updateTransforms[%q]=%q, want REQUEST_TIME (all=%v)", label, fp, got[fp], got)
			}
		}
	}

	checkServerTimestamps("create c1", userCommits[0][0], []string{"createdAt"}, []string{"createdAt"})
	checkServerTimestamps("set c2", userCommits[1][0], []string{"createdAt", "updatedAt"}, []string{"createdAt", "updatedAt"})
	checkServerTimestamps("update c3", userCommits[2][0], []string{"updatedAt"}, []string{"updatedAt"})
	checkServerTimestamps("update c4 dotted field", userCommits[3][0], []string{"`meta.ts`"}, []string{"meta.ts"})

	// Verify update commits still include currentDocument.exists=true and updateMask.
	for i, label := range []string{"update c3", "update c4"} {
		w := userCommits[i+2][0]
		cd, _ := w["currentDocument"].(map[string]any)
		if cd["exists"] != true {
			t.Errorf("%s: currentDocument=%v, want exists:true", label, cd)
		}
		if _, ok := w["updateMask"].(map[string]any); !ok {
			t.Errorf("%s: missing updateMask on update write: %v", label, w)
		}
	}

	ansRaw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(ansRaw)), "\n"); len(lines) != 4 {
		t.Errorf("recorded %d answers, want 4:\n%s", len(lines), string(ansRaw))
	}
}

func TestServerTimeCaseErrorsWithLine(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	rulesPath := filepath.Join(tmp, "firestore.rules")
	if err := os.WriteFile(rulesPath, []byte("rules_version = '2';\nservice cloud.firestore { match /databases/{d}/documents { match /posts/{id} { allow read, write: if true; } } }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(tmp, "imported")
	var buf bytes.Buffer
	if err := rulesCmd([]string{"import", "-out", outDir, rulesPath}, &buf, &buf); err != nil {
		t.Fatalf("rules import: %v\n%s", err, buf.String())
	}
	answersPath := filepath.Join(tmp, "answers.jsonl")
	if err := os.WriteFile(answersPath, []byte(`{"id":"ok","allowed":true,"at":"2026-07-01T12:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Positive anchor: a valid write with serverTimestamps is accepted by replay.
	validPath := filepath.Join(tmp, "valid.jsonl")
	if err := os.WriteFile(validPath, []byte(`{"id":"ok","writes":[{"create":"posts/p1","data":{"title":"Hi"},"serverTimestamps":["createdAt"]}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var anchorOut, anchorErr bytes.Buffer
	if err := rulesCmd([]string{"replay", "-strict", "-cases", validPath, "-firestore", answersPath, outDir}, &anchorOut, &anchorErr); err != nil {
		t.Fatalf("valid serverTimestamps case should succeed on replay: %v\n%s\n%s", err, anchorOut.String(), anchorErr.String())
	}

	badFiles := []struct {
		name     string
		wantLine string
		content  string
	}{
		{
			name:     "field_in_both_data_and_serverTimestamps",
			wantLine: ":3:",
			content: strings.Join([]string{
				`# comment line 1`,
				`{"id":"ok","writes":[{"create":"posts/p1","data":{"title":"Hi"}}]}`,
				`{"id":"dup","writes":[{"create":"posts/p2","data":{"createdAt":"2026-01-01T00:00:00Z"},"serverTimestamps":["createdAt"]}]}`,
			}, "\n") + "\n",
		},
		{
			name:     "serverTimestamps_on_delete",
			wantLine: ":4:",
			content: strings.Join([]string{
				`# line 1`,
				`# line 2`,
				`{"id":"ok","writes":[{"create":"posts/p1","data":{"title":"Hi"}}]}`,
				`{"id":"del-st","documents":{"posts/p1":{"title":"Hi"}},"writes":[{"delete":"posts/p1","serverTimestamps":["deletedAt"]}]}`,
			}, "\n") + "\n",
		},
		{
			name:     "serverTimestamps_not_a_list",
			wantLine: ":2:",
			content: strings.Join([]string{
				`{"id":"ok","writes":[{"create":"posts/p1","data":{"title":"Hi"}}]}`,
				`{"id":"not-list","writes":[{"create":"posts/p2","data":{},"serverTimestamps":"createdAt"}]}`,
			}, "\n") + "\n",
		},
		{
			name:     "serverTimestamps_empty_name",
			wantLine: ":2:",
			content: strings.Join([]string{
				`{"id":"ok","writes":[{"create":"posts/p1","data":{"title":"Hi"}}]}`,
				`{"id":"empty-name","writes":[{"create":"posts/p2","data":{},"serverTimestamps":[""]}]}`,
			}, "\n") + "\n",
		},
	}

	for _, tc := range badFiles {
		t.Run(tc.name, func(t *testing.T) {
			casesPath := filepath.Join(tmp, tc.name+".jsonl")
			if err := os.WriteFile(casesPath, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}

			var out, errOut bytes.Buffer
			err := rulesCmd([]string{"replay", "-cases", casesPath, "-firestore", answersPath, outDir}, &out, &errOut)
			if err == nil {
				t.Fatalf("replay expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantLine) {
				t.Errorf("replay error %q should include line %q", err.Error(), tc.wantLine)
			}

			out.Reset()
			errOut.Reset()
			err = rulesCmd([]string{"record", "-cases", casesPath, "-out", filepath.Join(tmp, tc.name+"-out.jsonl"), "-emulator", "127.0.0.1:1", rulesPath}, &out, &errOut)
			if err == nil {
				t.Fatalf("record expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantLine) {
				t.Errorf("record error %q should include line %q", err.Error(), tc.wantLine)
			}
		})
	}
}
