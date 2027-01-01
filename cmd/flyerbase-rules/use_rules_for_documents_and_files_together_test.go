package main_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	storagerules "github.com/ns-consult/flyerbase/internal/rules/storage"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var (
	docsAndFilesBinOnce sync.Once
	docsAndFilesBinPath string
	docsAndFilesBinErr  error
)

func docsAndFilesBinary(t *testing.T) string {
	t.Helper()
	docsAndFilesBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "docs-and-files-rules-*")
		if err != nil {
			docsAndFilesBinErr = err
			return
		}
		docsAndFilesBinPath = filepath.Join(dir, "flyerbase-rules")
		out, err := exec.Command("go", "build", "-ldflags=-s -w", "-o", docsAndFilesBinPath, ".").CombinedOutput()
		if err != nil {
			docsAndFilesBinErr = fmt.Errorf("build flyerbase-rules: %w\n%s", err, out)
		}
	})
	if docsAndFilesBinErr != nil {
		t.Fatal(docsAndFilesBinErr)
	}
	return docsAndFilesBinPath
}

func docsAndFilesRand(t *testing.T) string {
	t.Helper()
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

type docsAndFilesSafeBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *docsAndFilesSafeBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *docsAndFilesSafeBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *docsAndFilesSafeBuf) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *docsAndFilesSafeBuf) Since(pos int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	if pos >= len(s) {
		return ""
	}
	return s[pos:]
}

type docsAndFilesProc struct {
	addr    string
	baseURL string
	cmd     *exec.Cmd
	logs    *docsAndFilesSafeBuf
	exited  chan struct{}
	waitErr error
	once    sync.Once
}

func (p *docsAndFilesProc) stop() {
	p.once.Do(func() {
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		if p.exited != nil {
			<-p.exited
		}
	})
}

func (p *docsAndFilesProc) sighup(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("SIGHUP flyerbase-rules: %v", err)
	}
}

func (p *docsAndFilesProc) healthzRev(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("GET /healthz: %v\nlogs:\n%s", err, p.logs.String())
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status %d\nlogs:\n%s", res.StatusCode, p.logs.String())
	}
	var body struct {
		Status   string `json:"status"`
		Revision string `json:"rulesetRevision"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if body.Status != "ok" || body.Revision == "" {
		t.Fatalf("unexpected /healthz body: %+v", body)
	}
	return body.Revision
}

func (p *docsAndFilesProc) waitRevChange(t *testing.T, oldRev string) string {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		rev := p.healthzRev(t)
		if rev != oldRev {
			return rev
		}
		if time.Now().After(deadline) {
			t.Fatalf("rulesetRevision stayed %s after reload\nlogs:\n%s", oldRev, p.logs.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (p *docsAndFilesProc) waitLog(t *testing.T, pos int, check func(string) bool, desc string) string {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		s := p.logs.Since(pos)
		if check(s) {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for log (%s); got:\n%s", desc, s)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func docsAndFilesFirstLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}
	return ""
}

func docsAndFilesTryStart(t *testing.T, args ...string) (*docsAndFilesProc, string, error) {
	t.Helper()
	bin := docsAndFilesBinary(t)
	addr := testenv.FreeAddr(t)
	full := append([]string{"-addr", addr}, args...)
	cmd := exec.Command(bin, full...)
	logs := &docsAndFilesSafeBuf{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	p := &docsAndFilesProc{
		addr:    addr,
		baseURL: "http://" + addr,
		cmd:     cmd,
		logs:    logs,
		exited:  make(chan struct{}),
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(p.stop)

	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(15 * time.Second)
	for {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.baseURL+"/healthz", nil)
		if err != nil {
			p.stop()
			return nil, "", err
		}
		if res, err := client.Do(req); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return p, "", nil
			}
		}
		select {
		case <-p.exited:
			out := logs.String()
			return nil, docsAndFilesFirstLine(out), fmt.Errorf("flyerbase-rules exited (%w):\n%s", p.waitErr, out)
		default:
		}
		if time.Now().After(deadline) {
			p.stop()
			out := logs.String()
			return nil, docsAndFilesFirstLine(out), fmt.Errorf("flyerbase-rules did not answer /healthz:\n%s", out)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func docsAndFilesStart(t *testing.T, args ...string) *docsAndFilesProc {
	t.Helper()
	p, _, err := docsAndFilesTryStart(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func docsAndFilesRunExpectFail(t *testing.T, args ...string) string {
	t.Helper()
	bin := docsAndFilesBinary(t)
	addr := testenv.FreeAddr(t)
	full := append([]string{"-addr", addr}, args...)
	cmd := exec.Command(bin, full...)
	logs := &docsAndFilesSafeBuf{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var waitErr error
	exited := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(exited)
	}()
	defer func() {
		_ = cmd.Process.Kill()
		<-exited
	}()

	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-exited:
			out := logs.String()
			if waitErr == nil {
				t.Fatalf("flyerbase-rules %v exited 0, want error\noutput:\n%s", args, out)
			}
			return out
		default:
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := client.Do(req); err == nil {
			_ = res.Body.Close()
			t.Fatalf("flyerbase-rules %v started serving instead of failing\noutput:\n%s", args, logs.String())
		}
		if time.Now().After(deadline) {
			t.Fatalf("flyerbase-rules %v hung instead of failing\noutput:\n%s", args, logs.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func docsAndFilesCopyDir(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func docsAndFilesWriteFirestore(t *testing.T, dir, body string, workloads bool) *firestore.Result {
	t.Helper()
	opts := firestore.DefaultOptions()
	opts.Workloads = workloads
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + body + "\n  }\n}\n"
	res, err := firestore.Translate(src, opts)
	if err != nil {
		t.Fatalf("translate firestore rules: %v", err)
	}
	if res.Report.Dropped > 0 {
		t.Fatalf("firestore rules had dropped allows:\n%s", res.Report.Markdown())
	}
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	return res
}

func docsAndFilesWriteStorage(t *testing.T, dir, body string, workloads bool) *firestore.Result {
	t.Helper()
	opts := firestore.DefaultOptions()
	opts.Source = "storage.rules"
	opts.Workloads = workloads
	src := "rules_version = '2';\nservice firebase.storage {\n  match /b/{bucket}/o {\n" + body + "\n  }\n}\n"
	f, err := firestore.Parse(src)
	if err != nil {
		t.Fatalf("parse storage rules: %v", err)
	}
	res, err := storagerules.TranslateFile(f, opts)
	if err != nil {
		t.Fatalf("translate storage rules: %v", err)
	}
	if res.Report.Dropped > 0 {
		t.Fatalf("storage rules had dropped allows:\n%s", res.Report.Markdown())
	}
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	return res
}

func docsAndFilesWriteNative(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	schema := `entity User;
entity Doc;
action get appliesTo {
  principal: [User],
  resource: [Doc],
  context: { "now": datetime },
};
`
	policy := `@id("allow-get")
permit (principal is User, action == Action::"get", resource is Doc);
`
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "policies.cedar"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
}

func docsAndFilesUser(uid string, claims map[string]any) caller.Principal {
	return caller.Principal{AuthType: event.AuthUser, ID: uid, UID: uid, Token: claims}
}

func docsAndFilesGuest() caller.Principal {
	return caller.Principal{AuthType: event.AuthUnauthenticated}
}

func docsAndFilesWorkload() caller.Principal {
	return caller.Principal{AuthType: event.AuthWorkload, ID: "worker"}
}

func docsAndFilesAgent(id, obo string) caller.Principal {
	return caller.Principal{AuthType: event.AuthAgent, ID: id, OnBehalfOf: obo, Hops: 1}
}

func docsAndFilesNewDataAPI(t *testing.T, log *commitlog.Log, client *rules.Client, docsDir string) *dataapi.API {
	t.Helper()
	ms, err := dataapi.NewManifests(client, docsDir)
	if err != nil {
		t.Fatal(err)
	}
	return &dataapi.API{
		Log:       log,
		Rules:     client,
		Firestore: ms.Live(),
		Manifests: ms,
		Source:    "//test/data",
	}
}

func docsAndFilesNewStorageAPI(t *testing.T, js jetstream.JetStream, store *storage.LocalStore, client *rules.Client, filesDir, project, env string) *storage.API {
	t.Helper()
	m, err := storagerules.Load(filesDir)
	if err != nil {
		t.Fatal(err)
	}
	api := &storage.API{
		Blobs:    store,
		Rules:    client,
		JS:       js,
		Project:  project,
		Env:      env,
		Source:   "//test/storage",
		Firebase: m,
	}
	if err := api.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	return api
}

func docsAndFilesNewLocalStore(t *testing.T) *storage.LocalStore {
	t.Helper()
	store, err := storage.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store.BaseURL = func(context.Context) string { return "https://files.invalid" }
	return store
}

func docsAndFilesSeedBlob(t *testing.T, store *storage.LocalStore, bucket, name, ctype, content string) {
	t.Helper()
	if err := store.PutGeneration(t.Context(), bucket+"/"+name, strings.NewReader(content), int64(len(content)), ctype, "gen-"+docsAndFilesRand(t)); err != nil {
		t.Fatal(err)
	}
}

func docsAndFilesCommitDoc(t *testing.T, log *commitlog.Log, path string, data map[string]any) {
	t.Helper()
	kind := event.DocumentUpdated
	if data == nil {
		kind = event.DocumentDeleted
	}
	ev, err := event.New(kind, "documents/"+path, event.Origin{Source: "//test/docs", AuthType: event.AuthSystem}, event.DocumentData{New: data})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(t.Context(), path, commitlog.Any, ev); err != nil {
		t.Fatal(err)
	}
}

func docsAndFilesSetupLog(t *testing.T, project, env string) (*nats.Conn, jetstream.JetStream, *commitlog.Log) {
	t.Helper()
	nc, js := testenv.NATS(t)
	scope := subject.Scope{Project: project, Env: env, Database: "default"}
	log := &commitlog.Log{JS: js, Scope: scope}
	if err := log.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	return nc, js, log
}

func docsAndFilesFindDecision(t *testing.T, stream jetstream.Stream, id string) *event.Event {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		info, err := stream.Info(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for seq := info.State.FirstSeq; seq <= info.State.LastSeq && info.State.Msgs > 0; seq++ {
			msg, err := stream.GetMsg(t.Context(), seq)
			if err != nil {
				continue
			}
			var ev event.Event
			if err := json.Unmarshal(msg.Data, &ev); err != nil {
				t.Fatalf("unmarshal decision event: %v", err)
			}
			if ev.ID == id {
				return &ev
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("decision %s not found in decision log (stream msgs=%d)", id, info.State.Msgs)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func docsAndFilesContainsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if sub != "" && strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// TestDocsAndFilesDemo demonstrates running a single flyerbase-rules service
// with imported Firestore and Storage rules together.
func TestDocsAndFilesDemo(t *testing.T) {
	nc, js, log := docsAndFilesSetupLog(t, "demo", "dev")
	root := t.TempDir()
	docsDir := filepath.Join(root, "records-"+docsAndFilesRand(t))
	filesDir := filepath.Join(root, "assets-"+docsAndFilesRand(t))
	docsAndFilesWriteFirestore(t, docsDir, `
    match /orders/{orderId} {
      allow read, write: if request.auth != null && request.auth.token.team == 'billing';
    }`, true)
	docsAndFilesWriteStorage(t, filesDir, `
    match /orders/{orderId}/{file} {
      allow get: if request.auth != null
        && request.auth.token.team in firestore.get(/databases/(default)/documents/orders/$(orderId)).data.teams;
    }`, true)

	fmt.Println("$ flyerbase-rules -rules documents/ -imported -storage-rules files/")
	proc, firstErr, err := docsAndFilesTryStart(t,
		"-rules", docsDir, "-imported", "-storage-rules", filesDir,
		"-nats", nc.ConnectedUrl(), "-project", "demo", "-env", "dev",
	)
	if err != nil {
		if firstErr != "" {
			fmt.Println(firstErr)
		}
		t.Fatal(err)
	}

	client := &rules.Client{BaseURL: proc.baseURL}
	dataAPI := docsAndFilesNewDataAPI(t, log, client, docsDir)
	store := docsAndFilesNewLocalStore(t)
	stAPI := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "demo", "dev")
	docsAndFilesSeedBlob(t, store, "uploads", "orders/o1/bill.pdf", "application/pdf", "invoice")

	ann := docsAndFilesUser("ann", map[string]any{"team": "billing"})
	bob := docsAndFilesUser("bob", map[string]any{"team": "sales"})
	ctx := t.Context()

	_, annWriteErr := dataAPI.Create(ctx, ann, "orders/o1", map[string]any{"teams": []any{"billing"}}, "")
	if annWriteErr == nil {
		fmt.Println("document write orders/o1 (billing): allowed")
	} else {
		fmt.Printf("document write orders/o1 (billing): %v\n", annWriteErr)
	}

	_, bobWriteErr := dataAPI.Update(ctx, bob, "orders/o1", map[string]any{"teams": []any{"sales"}}, []string{"teams"}, commitlog.Any, "")
	if errors.Is(bobWriteErr, dataapi.ErrDenied) {
		fmt.Println("document write orders/o1 (sales): denied")
	} else {
		fmt.Printf("document write orders/o1 (sales): %v\n", bobWriteErr)
	}

	_, _, annFileErr := stAPI.SignedURL(ctx, ann, "uploads", "orders/o1/bill.pdf")
	if annFileErr == nil {
		fmt.Println("file read orders/o1/bill.pdf (billing): allowed")
	} else {
		fmt.Printf("file read orders/o1/bill.pdf (billing): %v\n", annFileErr)
	}

	_, _, bobFileErr := stAPI.SignedURL(ctx, bob, "uploads", "orders/o1/bill.pdf")
	if errors.Is(bobFileErr, storage.ErrDenied) {
		fmt.Println("file read orders/o1/bill.pdf (sales): denied")
	} else {
		fmt.Printf("file read orders/o1/bill.pdf (sales): %v\n", bobFileErr)
	}

	if annWriteErr != nil {
		t.Fatalf("billing user document create failed: %v", annWriteErr)
	}
	if !errors.Is(bobWriteErr, dataapi.ErrDenied) {
		t.Fatalf("sales user document update: got %v, want ErrDenied", bobWriteErr)
	}
	if annFileErr != nil {
		t.Fatalf("billing user file read failed: %v", annFileErr)
	}
	if !errors.Is(bobFileErr, storage.ErrDenied) {
		t.Fatalf("sales user file read: got %v, want ErrDenied", bobFileErr)
	}

	// Verify realtime-style document checks and query plans on the same service.
	if _, ok, err := dataAPI.Allowed(ctx, ann, "get", "orders/o1", map[string]any{"teams": []any{"billing"}}, nil); err != nil || !ok {
		t.Fatalf("realtime Allowed(ann): ok=%v err=%v", ok, err)
	}
	if _, ok, err := dataAPI.Allowed(ctx, bob, "get", "orders/o1", map[string]any{"teams": []any{"billing"}}, nil); err != nil || ok {
		t.Fatalf("realtime Allowed(bob): ok=%v err=%v", ok, err)
	}
}

// TestDocsAndFilesIsolation verifies that Firestore and Storage rules never
// mix: neither match /{all=**} nor workloads cross over, and identical
// function, collection, and folder names work independently.
func TestDocsAndFilesIsolation(t *testing.T) {
	ctx := t.Context()

	t.Run("wide-open-storage-never-opens-documents", func(t *testing.T) {
		nc, js, log := docsAndFilesSetupLog(t, "iso1", "dev")
		coll := "c" + docsAndFilesRand(t)
		otherColl := "other" + docsAndFilesRand(t)
		bucket := "b" + docsAndFilesRand(t)
		docUser := docsAndFilesUser("u-"+docsAndFilesRand(t), map[string]any{"pass": "yes"})
		outsider := docsAndFilesUser("u-"+docsAndFilesRand(t), map[string]any{"pass": "no"})

		root := t.TempDir()
		docsDir := filepath.Join(root, "records-"+docsAndFilesRand(t))
		filesDir := filepath.Join(root, "assets-"+docsAndFilesRand(t))
		// Firestore imported with -no-workloads and strict check; Storage wide open with workloads.
		docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`
    match /%s/{id} {
      allow read, write: if request.auth != null && request.auth.uid == '%s';
    }`, coll, docUser.UID), false)
		docsAndFilesWriteStorage(t, filesDir, `
    match /{all=**} {
      allow read, write: if true;
    }`, true)

		proc := docsAndFilesStart(t,
			"-rules", docsDir, "-imported", "-storage-rules", filesDir,
			"-nats", nc.ConnectedUrl(), "-project", "iso1", "-env", "dev",
		)
		client := &rules.Client{BaseURL: proc.baseURL}
		dataAPI := docsAndFilesNewDataAPI(t, log, client, docsDir)
		store := docsAndFilesNewLocalStore(t)
		stAPI := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "iso1", "dev")

		// Storage allows everyone, including guest and workload.
		for _, p := range []caller.Principal{docsAndFilesGuest(), outsider, docUser, docsAndFilesWorkload()} {
			name := coll + "/" + docsAndFilesRand(t) + ".txt"
			if _, err := stAPI.Upload(ctx, p, bucket, name, strings.NewReader("hi"), 2, "text/plain"); err != nil {
				t.Fatalf("storage upload for %s: %v", p.AuthType, err)
			}
			if _, _, err := stAPI.SignedURL(ctx, p, bucket, name); err != nil {
				t.Fatalf("storage read for %s: %v", p.AuthType, err)
			}
		}

		// Documents must reject guest, outsider, AND workload (because firestore used -no-workloads).
		for _, p := range []caller.Principal{docsAndFilesGuest(), outsider, docsAndFilesWorkload()} {
			if _, err := dataAPI.Create(ctx, p, coll+"/d-"+docsAndFilesRand(t), map[string]any{"x": 1}, ""); !errors.Is(err, dataapi.ErrDenied) {
				t.Fatalf("document create in %s for %s: got %v, want ErrDenied", coll, p.AuthType, err)
			}
			if _, err := dataAPI.Create(ctx, p, otherColl+"/d-"+docsAndFilesRand(t), map[string]any{"x": 1}, ""); !errors.Is(err, dataapi.ErrDenied) {
				t.Fatalf("document create in %s for %s: got %v, want ErrDenied", otherColl, p.AuthType, err)
			}
			if _, ok, err := dataAPI.Allowed(ctx, p, "get", coll+"/d1", map[string]any{"x": 1}, nil); err != nil || ok {
				t.Fatalf("document Allowed for %s: ok=%v err=%v", p.AuthType, ok, err)
			}
		}
		// Even smuggling Storage's context.matches into a document request must not open it.
		docManifest, err := firestore.LoadManifest(docsDir)
		if err != nil {
			t.Fatal(err)
		}
		docRes, docCtx, err := docManifest.Request(firestore.Op{Path: coll + "/d1", Old: map[string]any{"x": 1}, UID: outsider.UID})
		if err != nil {
			t.Fatal(err)
		}
		docCtx["matches"] = []any{"b/{bucket}/o/{all=**}"}
		if d, err := client.Evaluate(ctx, rules.Request{
			Subject:  outsider.Ref(),
			Action:   "get",
			Resource: docRes,
			Context:  docCtx,
		}); err == nil && d.Allow {
			t.Fatal("storage match /{all=**} opened a document via context.matches")
		}
		// Authorized document user still succeeds.
		if _, err := dataAPI.Create(ctx, docUser, coll+"/mine", map[string]any{"x": 1}, ""); err != nil {
			t.Fatalf("authorized document create: %v", err)
		}
	})

	t.Run("wide-open-firestore-never-opens-files", func(t *testing.T) {
		nc, js, log := docsAndFilesSetupLog(t, "iso2", "dev")
		folder := "f" + docsAndFilesRand(t)
		otherFolder := "other" + docsAndFilesRand(t)
		bucket := "b" + docsAndFilesRand(t)
		fileUser := docsAndFilesUser("u-"+docsAndFilesRand(t), nil)
		outsider := docsAndFilesUser("u-"+docsAndFilesRand(t), nil)

		root := t.TempDir()
		docsDir := filepath.Join(root, "ledger-"+docsAndFilesRand(t))
		filesDir := filepath.Join(root, "media-"+docsAndFilesRand(t))
		// Firestore wide open with workloads; Storage restricted and -no-workloads.
		docsAndFilesWriteFirestore(t, docsDir, `
    match /{document=**} {
      allow read, write: if true;
    }`, true)
		docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`
    match /%s/{file} {
      allow get, create, delete, list: if request.auth != null && request.auth.uid == '%s';
    }`, folder, fileUser.UID), false)

		proc := docsAndFilesStart(t,
			"-rules", docsDir, "-imported", "-storage-rules", filesDir,
			"-nats", nc.ConnectedUrl(), "-project", "iso2", "-env", "dev",
		)
		client := &rules.Client{BaseURL: proc.baseURL}
		dataAPI := docsAndFilesNewDataAPI(t, log, client, docsDir)
		store := docsAndFilesNewLocalStore(t)
		stAPI := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "iso2", "dev")

		// Documents allow everyone including guest and workload.
		for _, p := range []caller.Principal{docsAndFilesGuest(), outsider, fileUser, docsAndFilesWorkload()} {
			if _, err := dataAPI.Create(ctx, p, folder+"/d-"+docsAndFilesRand(t), map[string]any{"ok": true}, ""); err != nil {
				t.Fatalf("document create for %s: %v", p.AuthType, err)
			}
		}

		// Files reject guest, outsider, AND workload (storage used -no-workloads).
		docsAndFilesSeedBlob(t, store, bucket, folder+"/a.txt", "text/plain", "secret")
		docsAndFilesSeedBlob(t, store, bucket, otherFolder+"/b.txt", "text/plain", "secret")
		for _, p := range []caller.Principal{docsAndFilesGuest(), outsider, docsAndFilesWorkload()} {
			if _, _, err := stAPI.SignedURL(ctx, p, bucket, folder+"/a.txt"); !errors.Is(err, storage.ErrDenied) {
				t.Fatalf("file read in %s for %s: got %v, want ErrDenied", folder, p.AuthType, err)
			}
			if _, err := stAPI.Upload(ctx, p, bucket, otherFolder+"/x-"+docsAndFilesRand(t)+".txt", strings.NewReader("no"), 2, "text/plain"); !errors.Is(err, storage.ErrDenied) {
				t.Fatalf("file upload in %s for %s: got %v, want ErrDenied", otherFolder, p.AuthType, err)
			}
			if _, err := stAPI.Delete(ctx, p, bucket, folder+"/a.txt"); !errors.Is(err, storage.ErrDenied) {
				t.Fatalf("file delete for %s: got %v, want ErrDenied", p.AuthType, err)
			}
			listed, err := stAPI.List(ctx, p, bucket, folder, storage.ListOptions{PageSize: 10})
			if err != nil || len(listed.Files) != 0 {
				t.Fatalf("file list for %s: got %d files, err=%v", p.AuthType, len(listed.Files), err)
			}
		}
		// Authorized file user still succeeds.
		if _, _, err := stAPI.SignedURL(ctx, fileUser, bucket, folder+"/a.txt"); err != nil {
			t.Fatalf("authorized file read: %v", err)
		}
		if listed, err := stAPI.List(ctx, fileUser, bucket, folder, storage.ListOptions{PageSize: 10}); err != nil || len(listed.Files) != 1 {
			t.Fatalf("authorized file list: got %d files, err=%v", len(listed.Files), err)
		}
	})

	t.Run("same-function-collection-and-folder-names", func(t *testing.T) {
		nc, js, log := docsAndFilesSetupLog(t, "iso3", "dev")
		shared := "shared" + docsAndFilesRand(t)
		fnName := "canAccess" + docsAndFilesRand(t)
		group := "g" + docsAndFilesRand(t)
		bucket := "b" + docsAndFilesRand(t)
		docToken := "d-" + docsAndFilesRand(t)
		fileToken := "f-" + docsAndFilesRand(t)

		root := t.TempDir()
		docsDir := filepath.Join(root, "store-"+docsAndFilesRand(t))
		filesDir := filepath.Join(root, "blobs-"+docsAndFilesRand(t))
		docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`
    function %s(tag) {
      return request.auth != null && request.auth.token.docTag == tag;
    }
    match /%s/{id} {
      allow read, write: if %s('%s');
    }
    match /nested/{grp}/%s/{id} {
      allow get: if exists(/databases/$(database)/documents/grants/$(grp));
    }`, fnName, shared, fnName, docToken, shared), true)
		docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`
    function %s(tag) {
      return request.auth != null && request.auth.token.fileTag == tag;
    }
    match /%s/{file} {
      allow get, create, delete, list: if %s('%s');
    }
    match /nested/{grp}/{file} {
      allow get: if firestore.get(/databases/(default)/documents/grants/$(grp)).data.files == true;
    }`, fnName, shared, fnName, fileToken), true)

		proc := docsAndFilesStart(t,
			"-rules", docsDir, "-imported", "-storage-rules", filesDir,
			"-nats", nc.ConnectedUrl(), "-project", "iso3", "-env", "dev",
		)
		client := &rules.Client{BaseURL: proc.baseURL}
		dataAPI := docsAndFilesNewDataAPI(t, log, client, docsDir)
		store := docsAndFilesNewLocalStore(t)
		stAPI := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "iso3", "dev")

		docOnly := docsAndFilesUser("u-doc", map[string]any{"docTag": docToken})
		fileOnly := docsAndFilesUser("u-file", map[string]any{"fileTag": fileToken})
		both := docsAndFilesUser("u-both", map[string]any{"docTag": docToken, "fileTag": fileToken})
		neither := docsAndFilesUser("u-none", map[string]any{"docTag": fileToken, "fileTag": docToken})

		docsAndFilesSeedBlob(t, store, bucket, shared+"/doc.txt", "text/plain", "body")
		docsAndFilesSeedBlob(t, store, bucket, "nested/"+group+"/pic.png", "image/png", "png")

		for _, tc := range []struct {
			name     string
			p        caller.Principal
			wantDoc  bool
			wantFile bool
		}{
			{"docOnly", docOnly, true, false},
			{"fileOnly", fileOnly, false, true},
			{"both", both, true, true},
			{"neither", neither, false, false},
			{"guest", docsAndFilesGuest(), false, false},
		} {
			_, docErr := dataAPI.Create(ctx, tc.p, shared+"/d-"+docsAndFilesRand(t), map[string]any{"v": 1}, "")
			if (docErr == nil) != tc.wantDoc {
				t.Errorf("%s document create: err=%v, wantAllow=%v", tc.name, docErr, tc.wantDoc)
			}
			_, _, fileErr := stAPI.SignedURL(ctx, tc.p, bucket, shared+"/doc.txt")
			if (fileErr == nil) != tc.wantFile {
				t.Errorf("%s file read: err=%v, wantAllow=%v", tc.name, fileErr, tc.wantFile)
			}
		}

		// Same grant document controls nested document and nested file with different predicates.
		docsAndFilesCommitDoc(t, log, "grants/"+group, map[string]any{"files": false})
		if _, ok, err := dataAPI.Allowed(ctx, neither, "get", "nested/"+group+"/"+shared+"/d1", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("nested doc with grant(files=false): ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPI.SignedURL(ctx, neither, bucket, "nested/"+group+"/pic.png"); !errors.Is(err, storage.ErrDenied) {
			t.Fatalf("nested file with grant(files=false): got %v, want ErrDenied", err)
		}
		docsAndFilesCommitDoc(t, log, "grants/"+group, map[string]any{"files": true})
		if _, _, err := stAPI.SignedURL(ctx, neither, bucket, "nested/"+group+"/pic.png"); err != nil {
			t.Fatalf("nested file with grant(files=true): %v", err)
		}
		docsAndFilesCommitDoc(t, log, "grants/"+group, nil)
		if _, ok, err := dataAPI.Allowed(ctx, neither, "get", "nested/"+group+"/"+shared+"/d1", map[string]any{}, nil); err != nil || ok {
			t.Fatalf("nested doc after grant deleted: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPI.SignedURL(ctx, neither, bucket, "nested/"+group+"/pic.png"); !errors.Is(err, storage.ErrDenied) {
			t.Fatalf("nested file after grant deleted: got %v, want ErrDenied", err)
		}
	})
}

// TestDocsAndFilesMatchesStandalone compares every answer of the combined
// service against serving each ruleset alone across dataapi, realtime checks,
// query plans, manifests, batches, and storage operations (including lookups).
func TestDocsAndFilesMatchesStandalone(t *testing.T) {
	ctx := t.Context()
	nc, js, log := docsAndFilesSetupLog(t, "eq", "dev")

	ordersColl := "orders" + docsAndFilesRand(t)
	notesColl := "notes" + docsAndFilesRand(t)
	rolesColl := "roles" + docsAndFilesRand(t)
	flagsColl := "flags" + docsAndFilesRand(t)
	bucket := "b" + docsAndFilesRand(t)
	teamA, teamB := "t-"+docsAndFilesRand(t), "t-"+docsAndFilesRand(t)
	uidA, uidB := "u-"+docsAndFilesRand(t), "u-"+docsAndFilesRand(t)
	orderID := "ord-" + docsAndFilesRand(t)

	root := t.TempDir()
	docsDir := filepath.Join(root, "records-"+docsAndFilesRand(t))
	filesDir := filepath.Join(root, "media-"+docsAndFilesRand(t))

	docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`
    match /%s/{id} {
      allow get, list: if request.auth != null && (resource.data.owner == request.auth.uid || resource.data.public == true);
      allow create: if request.auth != null && request.resource.data.owner == request.auth.uid;
      allow update: if request.auth != null && resource.data.owner == request.auth.uid;
      allow delete: if request.auth != null && get(/databases/$(database)/documents/%s/$(request.auth.uid)).data.admin == true;
    }
    match /%s/{id} {
      allow read: if request.auth != null && request.auth.token.team in resource.data.teams;
      allow write: if request.auth != null && request.auth.token.team == '%s';
    }
    match /%s/{uid} {
      allow read: if request.auth != null && request.auth.uid == uid;
    }`, notesColl, rolesColl, ordersColl, teamA, rolesColl), true)

	docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`
    match /%s/{orderId}/{file} {
      allow read: if request.auth != null
        && request.auth.token.team in firestore.get(/databases/(default)/documents/%s/$(orderId)).data.teams;
      allow create: if request.auth != null
        && request.resource.size < 16
        && request.resource.contentType == 'text/plain'
        && firestore.exists(/databases/(default)/documents/%s/$(orderId));
      allow delete: if firestore.get(/databases/(default)/documents/%s/$(orderId)).data.status == 'draft';
    }
    match /gated/{flagId}/{file} {
      allow get: if firestore.exists(/databases/(default)/documents/%s/$(flagId));
    }
    match /public/{file} {
      allow get: if resource.size < 100;
    }`, ordersColl, ordersColl, ordersColl, ordersColl, flagsColl), true)

	// Start combined service AND both standalone services (without -storage-rules).
	combined := docsAndFilesStart(t,
		"-rules", docsDir, "-imported", "-storage-rules", filesDir,
		"-nats", nc.ConnectedUrl(), "-project", "eq", "-env", "dev",
	)
	soloDocs := docsAndFilesStart(t,
		"-rules", docsDir, "-imported",
		"-nats", nc.ConnectedUrl(), "-project", "eq", "-env", "dev",
	)
	soloFiles := docsAndFilesStart(t,
		"-rules", filesDir, "-imported",
		"-nats", nc.ConnectedUrl(), "-project", "eq", "-env", "dev",
	)

	combClient := &rules.Client{BaseURL: combined.baseURL}
	soloDocsClient := &rules.Client{BaseURL: soloDocs.baseURL}
	soloFilesClient := &rules.Client{BaseURL: soloFiles.baseURL}

	// Manifest endpoint must serve the Firestore manifest identically to standalone.
	combManifest, combMID, err := combClient.Manifest(ctx, "")
	if err != nil {
		t.Fatalf("combined Manifest(\"\"): %v", err)
	}
	soloManifest, soloMID, err := soloDocsClient.Manifest(ctx, "")
	if err != nil {
		t.Fatalf("standalone Manifest(\"\"): %v", err)
	}
	if combMID != soloMID || !bytes.Equal(combManifest, soloManifest) {
		t.Fatalf("manifest mismatch: combined id=%s, standalone id=%s", combMID, soloMID)
	}
	if _, gotID, err := combClient.Manifest(ctx, combMID); err != nil || gotID != combMID {
		t.Fatalf("combined Manifest(%s): id=%s err=%v", combMID, gotID, err)
	}
	if _, _, err := combClient.Manifest(ctx, "m-000000000000"); !errors.Is(err, rules.ErrNoManifest) {
		t.Fatalf("combined Manifest(unknown): got %v, want ErrNoManifest", err)
	}

	// Stale manifest on document request must return ManifestError{Want: combMID}.
	var me *rules.ManifestError
	if _, err := combClient.Evaluate(ctx, rules.Request{
		Subject:  docsAndFilesUser(uidA, nil).Ref(),
		Action:   "get",
		Manifest: "m-stale0000000",
	}); !errors.As(err, &me) || me.Want != combMID {
		t.Fatalf("stale manifest probe: got %v, want ManifestError{Want: %s}", err, combMID)
	}
	// Valid manifest uncovered-path probe must return deny without error.
	if d, err := combClient.Evaluate(ctx, rules.Request{
		Subject:  docsAndFilesUser(uidA, nil).Ref(),
		Action:   "get",
		Manifest: combMID,
	}); err != nil || d.Allow {
		t.Fatalf("valid manifest probe: decision=%+v err=%v", d, err)
	}

	combData := docsAndFilesNewDataAPI(t, log, combClient, docsDir)
	soloData := docsAndFilesNewDataAPI(t, log, soloDocsClient, docsDir)

	userA := docsAndFilesUser(uidA, map[string]any{"team": teamA})
	userB := docsAndFilesUser(uidB, map[string]any{"team": teamB})
	agentA := docsAndFilesAgent("ag-"+docsAndFilesRand(t), uidA)
	callers := []struct {
		name string
		p    caller.Principal
	}{
		{"guest", docsAndFilesGuest()},
		{"userA", userA},
		{"userB", userB},
		{"agentA", agentA},
		{"workload", docsAndFilesWorkload()},
	}

	// Seed role and order via combined dataapi so the commit log holds them.
	docsAndFilesCommitDoc(t, log, rolesColl+"/"+uidB, map[string]any{"admin": true})
	if _, err := combData.Create(ctx, userA, ordersColl+"/"+orderID, map[string]any{"teams": []any{teamA}, "status": "draft"}, ""); err != nil {
		t.Fatalf("create order via combined dataapi: %v", err)
	}
	if _, err := combData.Create(ctx, userA, notesColl+"/n1", map[string]any{"owner": uidA, "public": false}, ""); err != nil {
		t.Fatalf("create note via combined dataapi: %v", err)
	}

	// Compare realtime Allowed & AllowedInQuery decisions across callers & actions.
	docCases := []struct {
		action string
		path   string
		data   map[string]any
		coll   string
	}{
		{"get", notesColl + "/n1", map[string]any{"owner": uidA, "public": false}, notesColl},
		{"get", notesColl + "/n2", map[string]any{"owner": uidB, "public": true}, notesColl},
		{"delete", notesColl + "/n1", map[string]any{"owner": uidA, "public": false}, notesColl},
		{"get", ordersColl + "/" + orderID, map[string]any{"teams": []any{teamA}, "status": "draft"}, ordersColl},
		{"get", "uncovered/x1", map[string]any{"v": 1}, "uncovered"},
	}
	for _, dc := range docCases {
		for _, c := range callers {
			_, combOK, combErr := combData.Allowed(ctx, c.p, dc.action, dc.path, dc.data, nil)
			_, soloOK, soloErr := soloData.Allowed(ctx, c.p, dc.action, dc.path, dc.data, nil)
			if combOK != soloOK || (combErr != nil) != (soloErr != nil) {
				t.Fatalf("Allowed(%s, %s, %s): combined=(%v,%v) standalone=(%v,%v)", c.name, dc.action, dc.path, combOK, combErr, soloOK, soloErr)
			}
			if dc.action == "get" {
				q := query.Query{Collection: dc.coll}
				_, combQ, combQErr := combData.AllowedInQuery(ctx, c.p, q, dc.path, dc.data, nil, nil)
				_, soloQ, soloQErr := soloData.AllowedInQuery(ctx, c.p, q, dc.path, dc.data, nil, nil)
				if combQ != soloQ || (combQErr != nil) != (soloQErr != nil) {
					t.Fatalf("AllowedInQuery(%s, %s): combined=(%v,%v) standalone=(%v,%v)", c.name, dc.path, combQ, combQErr, soloQ, soloQErr)
				}
			}
		}
	}

	// Compare query Plans across callers.
	manifest, err := firestore.LoadManifest(docsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range callers {
		op := firestore.Op{UID: c.p.UID, Token: c.p.Token, NoToken: c.p.Delegated() || c.p.AuthType == event.AuthUnauthenticated}
		pr, err := manifest.PlanQuery(notesColl, op)
		if err != nil {
			t.Fatal(err)
		}
		p := c.p
		p.Token = manifest.ShapeToken(p.Token)
		pr.Subject = p.Ref()
		pr.Parents = []rules.Ref{{Type: "Collection", ID: notesColl}}
		pr.Manifest = combMID
		combPlan, combErr := combClient.Plan(ctx, pr)
		soloPlan, soloErr := soloDocsClient.Plan(ctx, pr)
		if (combErr != nil) != (soloErr != nil) {
			t.Fatalf("Plan(%s): combined err=%v standalone err=%v", c.name, combErr, soloErr)
		}
		if combErr == nil && (combPlan.Outcome != soloPlan.Outcome || !reflect.DeepEqual(combPlan.Permits, soloPlan.Permits) || !reflect.DeepEqual(combPlan.Forbids, soloPlan.Forbids)) {
			t.Fatalf("Plan(%s) mismatch:\ncombined:   %+v\nstandalone: %+v", c.name, combPlan, soloPlan)
		}
	}

	// Compare EvaluateAll batch requests (documents batch AND mixed doc+file batch).
	var batchReqs []rules.Request
	for _, c := range []caller.Principal{userA, userB, docsAndFilesGuest()} {
		res, fctx, err := manifest.Request(firestore.Op{Path: notesColl + "/n1", Old: map[string]any{"owner": uidA, "public": false}, UID: c.UID, Token: c.Token})
		if err != nil {
			t.Fatal(err)
		}
		batchReqs = append(batchReqs, rules.Request{Subject: c.Ref(), Action: "get", Resource: res, Context: fctx, Manifest: combMID})
	}
	combBatch, err := combClient.EvaluateAll(ctx, batchReqs)
	if err != nil {
		t.Fatalf("combined EvaluateAll: %v", err)
	}
	soloBatch, err := soloDocsClient.EvaluateAll(ctx, batchReqs)
	if err != nil {
		t.Fatalf("standalone EvaluateAll: %v", err)
	}
	for i := range batchReqs {
		if combBatch[i].Allow != soloBatch[i].Allow {
			t.Fatalf("EvaluateAll[%d]: combined=%v standalone=%v", i, combBatch[i].Allow, soloBatch[i].Allow)
		}
	}

	// Mixed EvaluateAll batch: document request alongside a storage request.
	filesMatcher, err := storagerules.Load(filesDir)
	if err != nil {
		t.Fatal(err)
	}
	pubMatches := filesMatcher.Matches(storagerules.Request{
		Bucket: bucket, Name: "public/small.txt", Method: "get",
		Auth:   map[string]any{"uid": uidA, "token": map[string]any{}},
		Time:   time.Now(),
		Stored: &storagerules.File{Name: "public/small.txt", Size: 2, ContentType: "text/plain"},
	})
	fileReq := rules.Request{
		Subject:  userA.Ref(),
		Action:   "get",
		Resource: rules.Ref{Type: "StorageObject", ID: "public/small.txt", Properties: map[string]any{"path": "public/small.txt", "size": int64(2), "contentType": "text/plain"}},
		Context:  map[string]any{"bucket": bucket, "matches": pubMatches},
	}
	mixedBatch, err := combClient.EvaluateAll(ctx, []rules.Request{batchReqs[0], fileReq, batchReqs[1]})
	if err != nil {
		t.Fatalf("mixed EvaluateAll: %v", err)
	}
	if len(mixedBatch) != 3 || !mixedBatch[0].Allow || !mixedBatch[1].Allow || mixedBatch[2].Allow {
		t.Fatalf("mixed EvaluateAll decisions: %+v", mixedBatch)
	}

	// Compare Storage operations (GET, Upload, Copy, List, Delete) including firestore.get/exists.
	combStore := docsAndFilesNewLocalStore(t)
	soloStore := docsAndFilesNewLocalStore(t)
	combStorage := docsAndFilesNewStorageAPI(t, js, combStore, combClient, filesDir, "eq", "dev")
	soloStorage := docsAndFilesNewStorageAPI(t, js, soloStore, soloFilesClient, filesDir, "eq", "dev")

	seedBoth := func(name, ctype, body string) {
		docsAndFilesSeedBlob(t, combStore, bucket, name, ctype, body)
		docsAndFilesSeedBlob(t, soloStore, bucket, name, ctype, body)
	}
	for i := range 3 {
		seedBoth(fmt.Sprintf("%s/%s/item-%d.txt", ordersColl, orderID, i), "text/plain", "hello")
	}
	seedBoth("public/small.txt", "text/plain", "ok")
	seedBoth("public/big.txt", "text/plain", strings.Repeat("x", 120))
	seedBoth("gated/on/f.txt", "text/plain", "ok")
	seedBoth("gated/off/f.txt", "text/plain", "ok")
	// Collection flagsColl is never mentioned in firestore.rules, only in storage.rules.
	docsAndFilesCommitDoc(t, log, flagsColl+"/on", map[string]any{"enabled": true})

	for _, c := range callers {
		for _, name := range []string{ordersColl + "/" + orderID + "/item-0.txt", "public/small.txt", "public/big.txt", "gated/on/f.txt", "gated/off/f.txt", "private/nope.txt"} {
			_, _, combErr := combStorage.SignedURL(ctx, c.p, bucket, name)
			_, _, soloErr := soloStorage.SignedURL(ctx, c.p, bucket, name)
			if (combErr == nil) != (soloErr == nil) {
				t.Fatalf("SignedURL(%s, %s): combined=%v standalone=%v", c.name, name, combErr, soloErr)
			}
		}
		// Upload size & type + firestore.exists check.
		for _, up := range []struct {
			name, ctype, body string
		}{
			{ordersColl + "/" + orderID + "/new-" + c.name + ".txt", "text/plain", "short"},
			{ordersColl + "/" + orderID + "/big-" + c.name + ".txt", "text/plain", strings.Repeat("a", 32)},
			{ordersColl + "/" + orderID + "/bin-" + c.name + ".bin", "application/octet-stream", "ok"},
			{ordersColl + "/missing/new-" + c.name + ".txt", "text/plain", "ok"},
		} {
			_, combErr := combStorage.Upload(ctx, c.p, bucket, up.name, strings.NewReader(up.body), int64(len(up.body)), up.ctype)
			_, soloErr := soloStorage.Upload(ctx, c.p, bucket, up.name, strings.NewReader(up.body), int64(len(up.body)), up.ctype)
			if (combErr == nil) != (soloErr == nil) {
				t.Fatalf("Upload(%s, %s): combined=%v standalone=%v", c.name, up.name, combErr, soloErr)
			}
		}
		// Listing with pagination.
		listAll := func(api *storage.API) ([]string, error) {
			var names []string
			tok := ""
			for range 10 {
				page, err := api.List(ctx, c.p, bucket, ordersColl+"/"+orderID, storage.ListOptions{PageSize: 2, PageToken: tok})
				if err != nil {
					return nil, err
				}
				for _, f := range page.Files {
					names = append(names, f.Name)
				}
				tok = page.NextPageToken
				if tok == "" {
					break
				}
			}
			return names, nil
		}
		combListed, combLErr := listAll(combStorage)
		soloListed, soloLErr := listAll(soloStorage)
		if (combLErr != nil) != (soloLErr != nil) || !slices.Equal(combListed, soloListed) {
			t.Fatalf("List(%s): combined=(%q,%v) standalone=(%q,%v)", c.name, combListed, combLErr, soloListed, soloLErr)
		}
	}

	// Copy and Delete reflect live document updates written through combined dataapi.
	if _, err := combStorage.Copy(ctx, userA, bucket, ordersColl+"/"+orderID+"/item-0.txt", ordersColl+"/"+orderID+"/copy.txt", false); err != nil {
		t.Fatalf("storage copy: %v", err)
	}
	// Transfer order to teamB and lock status via combined dataapi -> storage immediately sees it!
	if _, err := combData.Update(ctx, userA, ordersColl+"/"+orderID, map[string]any{"teams": []any{teamB}, "status": "sent"}, []string{"teams", "status"}, commitlog.Any, ""); err != nil {
		t.Fatalf("update order via combined dataapi: %v", err)
	}
	if _, _, err := combStorage.SignedURL(ctx, userA, bucket, ordersColl+"/"+orderID+"/item-0.txt"); !errors.Is(err, storage.ErrDenied) {
		t.Fatalf("former team still read file after doc update: %v", err)
	}
	if _, _, err := combStorage.SignedURL(ctx, userB, bucket, ordersColl+"/"+orderID+"/item-0.txt"); err != nil {
		t.Fatalf("new team could not read file after doc update: %v", err)
	}
	if _, err := combStorage.Delete(ctx, userB, bucket, ordersColl+"/"+orderID+"/item-0.txt"); !errors.Is(err, storage.ErrDenied) {
		t.Fatalf("delete allowed when order status is sent: %v", err)
	}
	if _, err := combData.Update(ctx, userA, ordersColl+"/"+orderID, map[string]any{"status": "draft"}, []string{"status"}, commitlog.Any, ""); err != nil {
		t.Fatalf("reopen order status: %v", err)
	}
	if _, err := combStorage.Delete(ctx, userB, bucket, ordersColl+"/"+orderID+"/item-0.txt"); err != nil {
		t.Fatalf("delete failed when order status returned to draft: %v", err)
	}
}

// TestDocsAndFilesReloadAndFailure verifies live reload on either directory
// without restart (both via polling and via SIGHUP with polling disabled), and
// that breaking either directory keeps both serving as before while logging
// which one failed.
func TestDocsAndFilesReloadAndFailure(t *testing.T) {
	ctx := t.Context()

	t.Run("poll-reload-and-failure", func(t *testing.T) {
		nc, js, log := docsAndFilesSetupLog(t, "rel", "dev")

		root := t.TempDir()
		docsBase := "records-" + docsAndFilesRand(t)
		filesBase := "blobs-" + docsAndFilesRand(t)
		docsDir := filepath.Join(root, docsBase)
		filesDir := filepath.Join(root, filesBase)

		c1, c2, c3 := "c1"+docsAndFilesRand(t), "c2"+docsAndFilesRand(t), "c3"+docsAndFilesRand(t)
		gatesColl := "gates" + docsAndFilesRand(t)
		f1, f2, f3 := "f1"+docsAndFilesRand(t), "f2"+docsAndFilesRand(t), "f3"+docsAndFilesRand(t)
		ordersColl := "ord" + docsAndFilesRand(t)
		bucket := "b" + docsAndFilesRand(t)

		userA := docsAndFilesUser("ua-"+docsAndFilesRand(t), nil)
		userB := docsAndFilesUser("ub-"+docsAndFilesRand(t), nil)
		userC := docsAndFilesUser("uc-"+docsAndFilesRand(t), nil)

		// v1 of both rulesets.
		docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`
    match /%s/{id} {
      allow read, write: if request.auth != null && request.auth.uid == '%s';
    }`, c1, userA.UID), true)
		docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`
    match /%s/{file} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }
    match /%s/{oid}/{file} {
      allow get: if firestore.get(/databases/(default)/documents/%s/$(oid)).data.tier == 'gold';
    }`, f1, userA.UID, ordersColl, ordersColl), true)

		proc := docsAndFilesStart(t,
			"-rules", docsDir, "-imported", "-storage-rules", filesDir,
			"-nats", nc.ConnectedUrl(), "-project", "rel", "-env", "dev",
			"-poll", "80ms",
		)
		client := &rules.Client{BaseURL: proc.baseURL}
		dataAPI := docsAndFilesNewDataAPI(t, log, client, docsDir)
		store := docsAndFilesNewLocalStore(t)
		stAPI := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "rel", "dev")

		docsAndFilesSeedBlob(t, store, bucket, f1+"/a.txt", "text/plain", "1")
		docsAndFilesSeedBlob(t, store, bucket, f2+"/b.txt", "text/plain", "2")
		docsAndFilesSeedBlob(t, store, bucket, f3+"/c.txt", "text/plain", "3")
		docsAndFilesSeedBlob(t, store, bucket, ordersColl+"/o1/inv.pdf", "application/pdf", "inv")
		docsAndFilesCommitDoc(t, log, ordersColl+"/o1", map[string]any{"tier": "gold"})
		docsAndFilesCommitDoc(t, log, gatesColl+"/g1", map[string]any{"open": true})

		rev0 := proc.healthzRev(t)
		if _, ok, err := dataAPI.Allowed(ctx, userA, "get", c1+"/d1", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("v1 docs userA: ok=%v err=%v", ok, err)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c1+"/d1", map[string]any{}, nil); err != nil || ok {
			t.Fatalf("v1 docs userB: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPI.SignedURL(ctx, userA, bucket, f1+"/a.txt"); err != nil {
			t.Fatalf("v1 files userA: %v", err)
		}
		if _, _, err := stAPI.SignedURL(ctx, userA, bucket, ordersColl+"/o1/inv.pdf"); err != nil {
			t.Fatalf("v1 files lookup gold: %v", err)
		}

		// Update documents directory to v2 (adds a new collection and a new get() lookup!).
		docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`
    match /%s/{id} {
      allow read, write: if request.auth != null && request.auth.uid == '%s';
    }
    match /%s/{id} {
      allow get: if request.auth != null && get(/databases/$(database)/documents/%s/$(id)).data.open == true;
    }`, c1, userB.UID, c2, gatesColl), true)
		rev1 := proc.waitRevChange(t, rev0)

		// dataAPI (not restarted!) picks up new manifest automatically and enforces v2 + new lookup.
		if _, ok, err := dataAPI.Allowed(ctx, userA, "get", c1+"/d1", map[string]any{}, nil); err != nil || ok {
			t.Fatalf("v2 docs userA should be denied: ok=%v err=%v", ok, err)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c1+"/d1", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("v2 docs userB should be allowed: ok=%v err=%v", ok, err)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c2+"/g1", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("v2 docs new lookup collection: ok=%v err=%v", ok, err)
		}
		// Files remain at v1.
		if _, _, err := stAPI.SignedURL(ctx, userA, bucket, f1+"/a.txt"); err != nil {
			t.Fatalf("files v1 broken after docs reload: %v", err)
		}

		// Update storage directory to v2 (removes f1, adds f2 for userB, changes lookup to tier=='platinum').
		docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`
    match /%s/{file} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }
    match /%s/{oid}/{file} {
      allow get: if firestore.get(/databases/(default)/documents/%s/$(oid)).data.tier == 'platinum';
    }`, f2, userB.UID, ordersColl, ordersColl), true)
		rev2 := proc.waitRevChange(t, rev1)
		if rev2 == rev0 {
			t.Fatalf("rev2 equals rev0 (%s)", rev2)
		}
		// Even old storage matcher sees f1 revoked because flyerbase-rules reloaded storage policies.
		if _, _, err := stAPI.SignedURL(ctx, userA, bucket, f1+"/a.txt"); !errors.Is(err, storage.ErrDenied) {
			t.Fatalf("v2 files old f1 rule still allowed: %v", err)
		}
		stAPIv2 := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "rel", "dev")
		if _, _, err := stAPIv2.SignedURL(ctx, userB, bucket, f2+"/b.txt"); err != nil {
			t.Fatalf("v2 files f2 userB: %v", err)
		}
		if _, _, err := stAPIv2.SignedURL(ctx, userB, bucket, ordersColl+"/o1/inv.pdf"); !errors.Is(err, storage.ErrDenied) {
			t.Fatalf("v2 files lookup still accepted gold: %v", err)
		}
		docsAndFilesCommitDoc(t, log, ordersColl+"/o1", map[string]any{"tier": "platinum"})
		if _, _, err := stAPIv2.SignedURL(ctx, userB, bucket, ordersColl+"/o1/inv.pdf"); err != nil {
			t.Fatalf("v2 files lookup platinum failed: %v", err)
		}
		// Documents remain at v2.
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c2+"/g1", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("docs v2 broken after files reload: ok=%v err=%v", ok, err)
		}

		// Break filesDir with invalid Cedar syntax: both keep serving, revision unchanged, log names storage dir.
		logPos := proc.logs.Len()
		if err := os.WriteFile(filepath.Join(filesDir, "policies.cedar"), []byte("permit (broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		proc.waitLog(t, logPos, func(s string) bool {
			low := strings.ToLower(s)
			return docsAndFilesContainsAny(low, "warn", "error") &&
				docsAndFilesContainsAny(low, strings.ToLower(filesBase), "storage", "files") &&
				!strings.Contains(low, strings.ToLower(docsBase))
		}, "storage ruleset broken cedar")
		time.Sleep(150 * time.Millisecond)
		if got := proc.healthzRev(t); got != rev2 {
			t.Fatalf("revision changed after broken storage cedar: got %s, want %s", got, rev2)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c1+"/d1", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("docs stopped serving when storage rules broke: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPIv2.SignedURL(ctx, userB, bucket, f2+"/b.txt"); err != nil {
			t.Fatalf("files stopped serving when storage rules broke: %v", err)
		}

		// Replace filesDir with a Firestore ruleset (wrong service): rejected on reload, both keep serving.
		// Remove paths.json first so filesDir is never briefly valid during the overwrite.
		_ = os.Remove(filepath.Join(filesDir, firestore.ManifestFile))
		docsAndFilesWriteFirestore(t, filesDir, fmt.Sprintf(`match /%s/{id} { allow read: if true; }`, c1), true)
		logPos = proc.logs.Len()
		proc.waitLog(t, logPos, func(s string) bool {
			low := strings.ToLower(s)
			return docsAndFilesContainsAny(low, "warn", "error") &&
				docsAndFilesContainsAny(low, strings.ToLower(filesBase), "storage", "files") &&
				!strings.Contains(low, strings.ToLower(docsBase))
		}, "storage ruleset replaced with firestore rules")
		time.Sleep(150 * time.Millisecond)
		if got := proc.healthzRev(t); got != rev2 {
			t.Fatalf("revision changed after non-storage ruleset in -storage-rules: got %s, want %s", got, rev2)
		}
		if _, _, err := stAPIv2.SignedURL(ctx, userB, bucket, f2+"/b.txt"); err != nil {
			t.Fatalf("files did not stay on v2 after non-storage reload: %v", err)
		}

		// Recover filesDir to v3.
		docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`
    match /%s/{file} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }`, f3, userC.UID), true)
		rev3 := proc.waitRevChange(t, rev2)
		stAPIv3 := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "rel", "dev")
		if _, _, err := stAPIv3.SignedURL(ctx, userC, bucket, f3+"/c.txt"); err != nil {
			t.Fatalf("files v3 after recovery: %v", err)
		}

		// Break docsDir with invalid Cedar syntax: both keep serving, revision unchanged, log names docs/-rules.
		logPos = proc.logs.Len()
		if err := os.WriteFile(filepath.Join(docsDir, "policies.cedar"), []byte("permit (broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		proc.waitLog(t, logPos, func(s string) bool {
			low := strings.ToLower(s)
			return docsAndFilesContainsAny(low, "warn", "error") &&
				docsAndFilesContainsAny(low, strings.ToLower(docsBase), "document", "firestore", `"-rules"`, " -rules") &&
				!strings.Contains(low, strings.ToLower(filesBase))
		}, "documents ruleset broken cedar")
		time.Sleep(150 * time.Millisecond)
		if got := proc.healthzRev(t); got != rev3 {
			t.Fatalf("revision changed after broken docs cedar: got %s, want %s", got, rev3)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c1+"/d1", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("docs did not keep v2 after broken cedar: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPIv3.SignedURL(ctx, userC, bucket, f3+"/c.txt"); err != nil {
			t.Fatalf("files did not keep v3 after broken docs cedar: %v", err)
		}

		// Break docsDir by removing paths.json while leaving valid Cedar files: rejected, both keep serving.
		// Remove paths.json first (while policies.cedar is still broken) so docsDir is never briefly valid.
		if err := os.Remove(filepath.Join(docsDir, firestore.ManifestFile)); err != nil {
			t.Fatal(err)
		}
		noManifestDir := filepath.Join(root, "tmp-no-manifest-"+docsAndFilesRand(t))
		docsAndFilesWriteFirestore(t, noManifestDir, fmt.Sprintf(`match /%s/{id} { allow get: if true; }`, c3), true)
		for _, name := range []string{"schema.cedarschema", "policies.cedar"} {
			b, err := os.ReadFile(filepath.Join(noManifestDir, name))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(docsDir, name), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		logPos = proc.logs.Len()
		proc.waitLog(t, logPos, func(s string) bool {
			low := strings.ToLower(s)
			return docsAndFilesContainsAny(low, "warn", "error") &&
				docsAndFilesContainsAny(low, strings.ToLower(docsBase), firestore.ManifestFile, "document", "firestore", `"-rules"`, " -rules") &&
				!strings.Contains(low, strings.ToLower(filesBase))
		}, "documents ruleset missing paths.json")
		time.Sleep(150 * time.Millisecond)
		if got := proc.healthzRev(t); got != rev3 {
			t.Fatalf("revision changed after missing docs paths.json: got %s, want %s", got, rev3)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c1+"/d1", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("docs did not keep v2 after missing paths.json: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPIv3.SignedURL(ctx, userC, bucket, f3+"/c.txt"); err != nil {
			t.Fatalf("files did not keep v3 after missing docs paths.json: %v", err)
		}

		// Recover docsDir to v3.
		docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`
    match /%s/{id} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }`, c3, userC.UID), true)
		_ = proc.waitRevChange(t, rev3)
		if _, ok, err := dataAPI.Allowed(ctx, userC, "get", c3+"/d3", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("docs v3 after recovery: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPIv3.SignedURL(ctx, userC, bucket, f3+"/c.txt"); err != nil {
			t.Fatalf("files v3 after docs recovery: %v", err)
		}
	})

	t.Run("sighup-reload-without-polling", func(t *testing.T) {
		nc, js, log := docsAndFilesSetupLog(t, "relhup", "dev")

		root := t.TempDir()
		docsBase := "ledger-" + docsAndFilesRand(t)
		filesBase := "vault-" + docsAndFilesRand(t)
		docsDir := filepath.Join(root, docsBase)
		filesDir := filepath.Join(root, filesBase)

		c1, c2, c3 := "c1"+docsAndFilesRand(t), "c2"+docsAndFilesRand(t), "c3"+docsAndFilesRand(t)
		f1, f2, f3 := "f1"+docsAndFilesRand(t), "f2"+docsAndFilesRand(t), "f3"+docsAndFilesRand(t)
		bucket := "b" + docsAndFilesRand(t)

		userA := docsAndFilesUser("ua-"+docsAndFilesRand(t), nil)
		userB := docsAndFilesUser("ub-"+docsAndFilesRand(t), nil)
		userC := docsAndFilesUser("uc-"+docsAndFilesRand(t), nil)

		docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`
    match /%s/{id} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }`, c1, userA.UID), true)
		docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`
    match /%s/{file} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }`, f1, userA.UID), true)

		// Disable polling completely (-poll 0) so reloads must be driven by SIGHUP.
		proc := docsAndFilesStart(t,
			"-rules", docsDir, "-imported", "-storage-rules", filesDir,
			"-nats", nc.ConnectedUrl(), "-project", "relhup", "-env", "dev",
			"-poll", "0",
		)
		client := &rules.Client{BaseURL: proc.baseURL}
		dataAPI := docsAndFilesNewDataAPI(t, log, client, docsDir)
		store := docsAndFilesNewLocalStore(t)
		stAPI := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "relhup", "dev")

		docsAndFilesSeedBlob(t, store, bucket, f1+"/a.txt", "text/plain", "1")
		docsAndFilesSeedBlob(t, store, bucket, f2+"/b.txt", "text/plain", "2")
		docsAndFilesSeedBlob(t, store, bucket, f3+"/c.txt", "text/plain", "3")

		rev0 := proc.healthzRev(t)
		if _, ok, err := dataAPI.Allowed(ctx, userA, "get", c1+"/d1", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("v1 docs userA: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPI.SignedURL(ctx, userA, bucket, f1+"/a.txt"); err != nil {
			t.Fatalf("v1 files userA: %v", err)
		}

		// Update documents directory and trigger reload via SIGHUP only.
		docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`
    match /%s/{id} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }
    match /%s/{id} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }`, c1, userB.UID, c2, userB.UID), true)
		proc.sighup(t)
		rev1 := proc.waitRevChange(t, rev0)
		if _, ok, err := dataAPI.Allowed(ctx, userA, "get", c1+"/d1", map[string]any{}, nil); err != nil || ok {
			t.Fatalf("after SIGHUP docs v2 userA should be denied: ok=%v err=%v", ok, err)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c2+"/d2", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("after SIGHUP docs v2 userB should be allowed: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPI.SignedURL(ctx, userA, bucket, f1+"/a.txt"); err != nil {
			t.Fatalf("files v1 broken after SIGHUP docs reload: %v", err)
		}

		// Update storage directory and trigger reload via SIGHUP only.
		docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`
    match /%s/{file} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }`, f2, userB.UID), true)
		proc.sighup(t)
		rev2 := proc.waitRevChange(t, rev1)
		if rev2 == rev0 {
			t.Fatalf("rev2 equals rev0 (%s)", rev2)
		}
		if _, _, err := stAPI.SignedURL(ctx, userA, bucket, f1+"/a.txt"); !errors.Is(err, storage.ErrDenied) {
			t.Fatalf("after SIGHUP files v2 old f1 still allowed: %v", err)
		}
		stAPIv2 := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "relhup", "dev")
		if _, _, err := stAPIv2.SignedURL(ctx, userB, bucket, f2+"/b.txt"); err != nil {
			t.Fatalf("after SIGHUP files v2 f2 userB: %v", err)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c2+"/d2", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("docs v2 broken after SIGHUP files reload: ok=%v err=%v", ok, err)
		}

		// Break storage directory under -poll 0; SIGHUP logs failure naming it and keeps both serving.
		logPos := proc.logs.Len()
		if err := os.WriteFile(filepath.Join(filesDir, "policies.cedar"), []byte("permit (broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		proc.sighup(t)
		proc.waitLog(t, logPos, func(s string) bool {
			low := strings.ToLower(s)
			return docsAndFilesContainsAny(low, "warn", "error") &&
				docsAndFilesContainsAny(low, strings.ToLower(filesBase), "storage", "files") &&
				!strings.Contains(low, strings.ToLower(docsBase))
		}, "sighup storage ruleset broken cedar")
		if got := proc.healthzRev(t); got != rev2 {
			t.Fatalf("revision changed after SIGHUP broken storage cedar: got %s, want %s", got, rev2)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c2+"/d2", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("docs stopped serving after SIGHUP broken storage: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPIv2.SignedURL(ctx, userB, bucket, f2+"/b.txt"); err != nil {
			t.Fatalf("files stopped serving after SIGHUP broken storage: %v", err)
		}

		// Recover storage directory to v3 via SIGHUP.
		docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`
    match /%s/{file} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }`, f3, userC.UID), true)
		proc.sighup(t)
		rev3 := proc.waitRevChange(t, rev2)
		stAPIv3 := docsAndFilesNewStorageAPI(t, js, store, client, filesDir, "relhup", "dev")
		if _, _, err := stAPIv3.SignedURL(ctx, userC, bucket, f3+"/c.txt"); err != nil {
			t.Fatalf("after SIGHUP files v3 recovery: %v", err)
		}

		// Break documents directory under -poll 0; SIGHUP logs failure naming it and keeps both serving.
		logPos = proc.logs.Len()
		if err := os.WriteFile(filepath.Join(docsDir, "policies.cedar"), []byte("permit (broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		proc.sighup(t)
		proc.waitLog(t, logPos, func(s string) bool {
			low := strings.ToLower(s)
			return docsAndFilesContainsAny(low, "warn", "error") &&
				docsAndFilesContainsAny(low, strings.ToLower(docsBase), "document", "firestore", `"-rules"`, " -rules") &&
				!strings.Contains(low, strings.ToLower(filesBase))
		}, "sighup documents ruleset broken cedar")
		if got := proc.healthzRev(t); got != rev3 {
			t.Fatalf("revision changed after SIGHUP broken docs cedar: got %s, want %s", got, rev3)
		}
		if _, ok, err := dataAPI.Allowed(ctx, userB, "get", c2+"/d2", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("docs stopped serving after SIGHUP broken docs: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPIv3.SignedURL(ctx, userC, bucket, f3+"/c.txt"); err != nil {
			t.Fatalf("files stopped serving after SIGHUP broken docs: %v", err)
		}

		// Recover documents directory to v3 via SIGHUP.
		docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`
    match /%s/{id} {
      allow get: if request.auth != null && request.auth.uid == '%s';
    }`, c3, userC.UID), true)
		proc.sighup(t)
		_ = proc.waitRevChange(t, rev3)
		if _, ok, err := dataAPI.Allowed(ctx, userC, "get", c3+"/d3", map[string]any{}, nil); err != nil || !ok {
			t.Fatalf("after SIGHUP docs v3 recovery: ok=%v err=%v", ok, err)
		}
		if _, _, err := stAPIv3.SignedURL(ctx, userC, bucket, f3+"/c.txt"); err != nil {
			t.Fatalf("files v3 broken after SIGHUP docs recovery: %v", err)
		}
	})
}

// TestDocsAndFilesRevisionAndDecisionLog verifies that the service revision
// changes deterministically when either ruleset changes, and that the NATS
// decision log records both document and file decisions with the deciding
// revision.
func TestDocsAndFilesRevisionAndDecisionLog(t *testing.T) {
	ctx := t.Context()
	nc, js, _ := docsAndFilesSetupLog(t, "rev", "dev")

	decSubj := "fb.rev.dev.decisions"
	decStream, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "DECISIONS", Subjects: []string{decSubj}})
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	docsDir := filepath.Join(root, "records-"+docsAndFilesRand(t))
	filesDir := filepath.Join(root, "blobs-"+docsAndFilesRand(t))
	coll := "docs" + docsAndFilesRand(t)
	folder := "files" + docsAndFilesRand(t)
	bucket := "b" + docsAndFilesRand(t)
	uidA, uidB := "u-"+docsAndFilesRand(t), "u-"+docsAndFilesRand(t)

	docsV1 := fmt.Sprintf(`match /%s/{id} { allow get: if request.auth != null && request.auth.uid == '%s'; }`, coll, uidA)
	docsV2 := fmt.Sprintf(`match /%s/{id} { allow get: if request.auth != null && request.auth.uid == '%s'; }`, coll, uidB)
	filesV1 := fmt.Sprintf(`match /%s/{file} { allow get: if request.auth != null && request.auth.uid == '%s'; }`, folder, uidA)
	filesV2 := fmt.Sprintf(`match /%s/{file} { allow get: if request.auth != null && request.auth.uid == '%s'; }`, folder, uidB)

	docsAndFilesWriteFirestore(t, docsDir, docsV1, true)
	docsAndFilesWriteStorage(t, filesDir, filesV1, true)
	docsRS1, err := rules.LoadDir(docsDir)
	if err != nil {
		t.Fatal(err)
	}
	filesRS1, err := rules.LoadDir(filesDir)
	if err != nil {
		t.Fatal(err)
	}

	proc := docsAndFilesStart(t,
		"-rules", docsDir, "-imported", "-storage-rules", filesDir,
		"-nats", nc.ConnectedUrl(), "-decision-subject", decSubj,
		"-project", "rev", "-env", "dev", "-poll", "60ms",
	)
	client := &rules.Client{BaseURL: proc.baseURL}

	askDoc := func(dir string, uid string) rules.Decision {
		t.Helper()
		m, err := firestore.LoadManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, firestore.ManifestFile))
		if err != nil {
			t.Fatal(err)
		}
		u := docsAndFilesUser(uid, nil)
		res, fctx, err := m.Request(firestore.Op{Path: coll + "/d1", Old: map[string]any{"x": 1}, UID: uid})
		if err != nil {
			t.Fatal(err)
		}
		d, err := client.Evaluate(ctx, rules.Request{Subject: u.Ref(), Action: "get", Resource: res, Context: fctx, Manifest: rules.ManifestID(raw)})
		if err != nil {
			t.Fatalf("doc Evaluate: %v", err)
		}
		return d
	}

	askFile := func(dir string, uid string) rules.Decision {
		t.Helper()
		m, err := storagerules.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		u := docsAndFilesUser(uid, nil)
		name := folder + "/a.txt"
		matches := m.Matches(storagerules.Request{Bucket: bucket, Name: name, Method: "get", Auth: map[string]any{"uid": uid, "token": map[string]any{}}, Time: time.Now()})
		d, err := client.Evaluate(ctx, rules.Request{
			Subject:  u.Ref(),
			Action:   "get",
			Resource: rules.Ref{Type: "StorageObject", ID: name, Properties: map[string]any{"path": name, "size": int64(4), "contentType": "text/plain"}},
			Context:  map[string]any{"bucket": bucket, "matches": matches},
		})
		if err != nil {
			t.Fatalf("file Evaluate: %v", err)
		}
		return d
	}

	checkLog := func(d rules.Decision, kind, svcRev, ownRev, otherRev string) string {
		t.Helper()
		ev := docsAndFilesFindDecision(t, decStream, d.ID)
		if ev.Type != rules.DecisionMade {
			t.Fatalf("%s decision event type=%s, want %s", kind, ev.Type, rules.DecisionMade)
		}
		if d.Revision == "" || ev.RulesetRevision != d.Revision {
			t.Fatalf("%s decision log revision=%q, decision revision=%q", kind, ev.RulesetRevision, d.Revision)
		}
		if ev.RulesetRevision == otherRev {
			t.Fatalf("%s decision logged the other ruleset's revision %s", kind, otherRev)
		}
		if ev.RulesetRevision != svcRev && ev.RulesetRevision != ownRev {
			t.Fatalf("%s decision revision=%q, want service rev %q or own rev %q", kind, ev.RulesetRevision, svcRev, ownRev)
		}
		return ev.RulesetRevision
	}

	// Phase 1: v1 + v1.
	svcRev1 := proc.healthzRev(t)

	// Identical ruleset files mounted at completely different paths must yield the same service revision.
	otherRoot := t.TempDir()
	altDocsDir := filepath.Join(otherRoot, "alt-a-"+docsAndFilesRand(t))
	altFilesDir := filepath.Join(otherRoot, "alt-b-"+docsAndFilesRand(t))
	docsAndFilesCopyDir(t, docsDir, altDocsDir)
	docsAndFilesCopyDir(t, filesDir, altFilesDir)
	procCopy := docsAndFilesStart(t,
		"-rules", altDocsDir, "-imported", "-storage-rules", altFilesDir,
		"-nats", nc.ConnectedUrl(), "-project", "rev", "-env", "dev", "-poll", "0",
	)
	if got := procCopy.healthzRev(t); got != svcRev1 {
		t.Fatalf("identical rulesets at different paths got revision %s, want %s", got, svcRev1)
	}
	procCopy.stop()
	dDoc1Allow := askDoc(docsDir, uidA)
	dDoc1Deny := askDoc(docsDir, uidB)
	if !dDoc1Allow.Allow || dDoc1Deny.Allow {
		t.Fatalf("phase 1 doc decisions: allow=%v deny=%v", dDoc1Allow.Allow, dDoc1Deny.Allow)
	}
	docRev1 := checkLog(dDoc1Allow, "doc-v1-allow", svcRev1, docsRS1.Revision, filesRS1.Revision)
	checkLog(dDoc1Deny, "doc-v1-deny", svcRev1, docsRS1.Revision, filesRS1.Revision)

	dFile1Allow := askFile(filesDir, uidA)
	dFile1Deny := askFile(filesDir, uidB)
	if !dFile1Allow.Allow || dFile1Deny.Allow {
		t.Fatalf("phase 1 file decisions: allow=%v deny=%v", dFile1Allow.Allow, dFile1Deny.Allow)
	}
	fileRev1 := checkLog(dFile1Allow, "file-v1-allow", svcRev1, filesRS1.Revision, docsRS1.Revision)
	checkLog(dFile1Deny, "file-v1-deny", svcRev1, filesRS1.Revision, docsRS1.Revision)

	// Phase 2: change docs only -> service revision and document decision revision must change.
	docsAndFilesWriteFirestore(t, docsDir, docsV2, true)
	docsRS2, err := rules.LoadDir(docsDir)
	if err != nil {
		t.Fatal(err)
	}
	svcRev2 := proc.waitRevChange(t, svcRev1)
	dDoc2 := askDoc(docsDir, uidB)
	if !dDoc2.Allow {
		t.Fatalf("phase 2 doc decision should allow uidB")
	}
	docRev2 := checkLog(dDoc2, "doc-v2", svcRev2, docsRS2.Revision, filesRS1.Revision)
	if docRev2 == docRev1 {
		t.Fatalf("document decision log revision stayed %s after docs changed", docRev1)
	}
	dFile2a := askFile(filesDir, uidA)
	if !dFile2a.Allow {
		t.Fatalf("phase 2 file decision should still allow uidA")
	}
	checkLog(dFile2a, "file-v1-phase2", svcRev2, filesRS1.Revision, docsRS2.Revision)

	// Phase 3: change files only -> service revision and file decision revision must change.
	docsAndFilesWriteStorage(t, filesDir, filesV2, true)
	filesRS2, err := rules.LoadDir(filesDir)
	if err != nil {
		t.Fatal(err)
	}
	svcRev3 := proc.waitRevChange(t, svcRev2)
	if svcRev3 == svcRev1 {
		t.Fatalf("svcRev3 equals svcRev1 (%s)", svcRev3)
	}
	dFile3 := askFile(filesDir, uidB)
	if !dFile3.Allow {
		t.Fatalf("phase 3 file decision should allow uidB")
	}
	fileRev3 := checkLog(dFile3, "file-v2", svcRev3, filesRS2.Revision, docsRS2.Revision)
	if fileRev3 == fileRev1 {
		t.Fatalf("file decision log revision stayed %s after files changed", fileRev1)
	}
	dDoc3 := askDoc(docsDir, uidB)
	if !dDoc3.Allow {
		t.Fatalf("phase 3 doc decision should still allow uidB")
	}
	checkLog(dDoc3, "doc-v2-phase3", svcRev3, docsRS2.Revision, filesRS2.Revision)

	// Phase 4: revert both to v1 -> deterministic revision returns to svcRev1.
	docsAndFilesWriteFirestore(t, docsDir, docsV1, true)
	docsAndFilesWriteStorage(t, filesDir, filesV1, true)
	deadline := time.Now().Add(8 * time.Second)
	for {
		got := proc.healthzRev(t)
		if got == svcRev1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after reverting both rulesets to v1: revision=%s, want original %s", got, svcRev1)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestDocsAndFilesFlagErrors verifies that invalid -storage-rules directories,
// reusing -rules, or combining -storage-rules with -candidate-rules or a
// bundle stops startup with a clear error.
func TestDocsAndFilesFlagErrors(t *testing.T) {
	nc, _, _ := docsAndFilesSetupLog(t, "err", "dev")
	root := t.TempDir()

	docsDir := filepath.Join(root, "records-"+docsAndFilesRand(t))
	otherDocsDir := filepath.Join(root, "other-records-"+docsAndFilesRand(t))
	filesDir := filepath.Join(root, "assets-"+docsAndFilesRand(t))
	nativeDir := filepath.Join(root, "native-"+docsAndFilesRand(t))
	emptyDir := filepath.Join(root, "empty-"+docsAndFilesRand(t))
	missingDir := filepath.Join(root, "missing-"+docsAndFilesRand(t))
	bundleDir := filepath.Join(root, "bundles")

	docsAndFilesWriteFirestore(t, docsDir, `match /a/{id} { allow get: if true; }`, true)
	docsAndFilesWriteFirestore(t, otherDocsDir, `match /b/{id} { allow get: if true; }`, true)
	docsAndFilesWriteStorage(t, filesDir, `match /x/{file} { allow get: if true; }`, true)
	docsAndFilesWriteNative(t, nativeDir)
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	baseArgs := []string{"-nats", nc.ConnectedUrl(), "-project", "err", "-env", "dev"}
	fakeBundle := "example.invalid/rules/app@sha256:0000000000000000000000000000000000000000000000000000000000000000"

	// First verify a valid combination starts cleanly so a stub rejecting every
	// -storage-rules invocation cannot pass this test by itself.
	validProc := docsAndFilesStart(t, append([]string{"-rules", docsDir, "-imported", "-storage-rules", filesDir}, baseArgs...)...)
	validProc.stop()

	cases := []struct {
		name      string
		args      []string
		wantAll   []string
		wantAny   []string
		forbidAny []string
	}{
		{
			name:    "firestore-ruleset-in-storage-rules",
			args:    append([]string{"-rules", docsDir, "-imported", "-storage-rules", otherDocsDir}, baseArgs...),
			wantAll: []string{filepath.Base(otherDocsDir)},
		},
		{
			name:    "native-cedar-in-storage-rules",
			args:    append([]string{"-rules", docsDir, "-imported", "-storage-rules", nativeDir}, baseArgs...),
			wantAll: []string{filepath.Base(nativeDir)},
		},
		{
			name:    "empty-dir-in-storage-rules",
			args:    append([]string{"-rules", docsDir, "-imported", "-storage-rules", emptyDir}, baseArgs...),
			wantAll: []string{filepath.Base(emptyDir)},
		},
		{
			name:    "missing-dir-in-storage-rules",
			args:    append([]string{"-rules", docsDir, "-imported", "-storage-rules", missingDir}, baseArgs...),
			wantAll: []string{filepath.Base(missingDir)},
		},
		{
			name:    "same-dir-as-rules-exact",
			args:    append([]string{"-rules", filesDir, "-imported", "-storage-rules", filesDir}, baseArgs...),
			wantAny: []string{filepath.Base(filesDir), "same", "different", "distinct", "duplicate", "equal", "identical"},
		},
		{
			name:    "same-dir-as-rules-dot",
			args:    append([]string{"-rules", filesDir, "-imported", "-storage-rules", filesDir + "/."}, baseArgs...),
			wantAny: []string{filepath.Base(filesDir), "same", "different", "distinct", "duplicate", "equal", "identical"},
		},
		{
			name:    "with-candidate-rules",
			args:    append([]string{"-rules", docsDir, "-imported", "-storage-rules", filesDir, "-candidate-rules", otherDocsDir}, baseArgs...),
			wantAny: []string{"candidate"},
		},
		{
			name:      "with-rules-bundle",
			args:      append([]string{"-rules", docsDir, "-imported", "-storage-rules", filesDir, "-rules-bundle", fakeBundle, "-bundle-identity", `^https://example\.com$`, "-bundle-dir", bundleDir}, baseArgs...),
			wantAny:   []string{"bundle"},
			forbidAny: []string{"no such host", "dial tcp", "tuf"},
		},
		{
			name:      "with-candidate-bundle",
			args:      append([]string{"-rules", docsDir, "-imported", "-storage-rules", filesDir, "-candidate-bundle", fakeBundle, "-bundle-identity", `^https://example\.com$`, "-bundle-dir", bundleDir}, baseArgs...),
			wantAny:   []string{"bundle"},
			forbidAny: []string{"no such host", "dial tcp", "tuf"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := docsAndFilesRunExpectFail(t, tc.args...)
			low := strings.ToLower(out)
			if strings.Contains(low, "flag provided but not defined") {
				t.Fatalf("flag -storage-rules is not defined:\n%s", out)
			}
			for _, w := range tc.wantAll {
				if !strings.Contains(low, strings.ToLower(w)) {
					t.Fatalf("error output did not name %q:\n%s", w, out)
				}
			}
			if len(tc.wantAny) > 0 {
				var lowerWant []string
				for _, w := range tc.wantAny {
					lowerWant = append(lowerWant, strings.ToLower(w))
				}
				if !docsAndFilesContainsAny(low, lowerWant...) {
					t.Fatalf("error output did not name any of %v:\n%s", tc.wantAny, out)
				}
			}
			for _, bad := range tc.forbidAny {
				if strings.Contains(low, strings.ToLower(bad)) {
					t.Fatalf("error output failed via %q instead of rejecting the flag combination:\n%s", bad, out)
				}
			}
		})
	}
}

// TestDocsAndFilesWithoutFlag is a regression test ensuring that without
// -storage-rules, flyerbase-rules continues serving standalone Firestore
// (including with -candidate-rules) and standalone Storage rulesets as before.
func TestDocsAndFilesWithoutFlag(t *testing.T) {
	ctx := t.Context()
	nc, js, log := docsAndFilesSetupLog(t, "solo", "dev")
	root := t.TempDir()
	docsDir := filepath.Join(root, "docs")
	candDir := filepath.Join(root, "cand")
	filesDir := filepath.Join(root, "files")
	coll := "c" + docsAndFilesRand(t)
	folder := "f" + docsAndFilesRand(t)
	bucket := "b" + docsAndFilesRand(t)
	uid := "u-" + docsAndFilesRand(t)

	docsAndFilesWriteFirestore(t, docsDir, fmt.Sprintf(`match /%s/{id} { allow get: if request.auth != null && request.auth.uid == '%s'; }`, coll, uid), true)
	docsAndFilesWriteFirestore(t, candDir, fmt.Sprintf(`match /%s/{id} { allow get: if true; }`, coll), true)
	docsAndFilesWriteStorage(t, filesDir, fmt.Sprintf(`match /%s/{file} { allow get: if request.auth != null && request.auth.uid == '%s'; }`, folder, uid), true)

	docsRS, err := rules.LoadDir(docsDir)
	if err != nil {
		t.Fatal(err)
	}
	filesRS, err := rules.LoadDir(filesDir)
	if err != nil {
		t.Fatal(err)
	}

	// Standalone Firestore with -candidate-rules.
	docsProc := docsAndFilesStart(t,
		"-rules", docsDir, "-imported", "-candidate-rules", candDir, "-candidate-weight", "0",
		"-nats", nc.ConnectedUrl(), "-project", "solo", "-env", "dev",
	)
	if got := docsProc.healthzRev(t); got != docsRS.Revision {
		t.Fatalf("standalone docs /healthz revision=%s, want %s", got, docsRS.Revision)
	}
	docsAPI := docsAndFilesNewDataAPI(t, log, &rules.Client{BaseURL: docsProc.baseURL}, docsDir)
	if _, ok, err := docsAPI.Allowed(ctx, docsAndFilesUser(uid, nil), "get", coll+"/d1", map[string]any{}, nil); err != nil || !ok {
		t.Fatalf("standalone docs allow: ok=%v err=%v", ok, err)
	}
	if _, ok, err := docsAPI.Allowed(ctx, docsAndFilesGuest(), "get", coll+"/d1", map[string]any{}, nil); err != nil || ok {
		t.Fatalf("standalone docs deny: ok=%v err=%v", ok, err)
	}

	// Standalone Storage as -rules without -storage-rules.
	filesProc := docsAndFilesStart(t,
		"-rules", filesDir, "-imported",
		"-nats", nc.ConnectedUrl(), "-project", "solo", "-env", "dev",
	)
	if got := filesProc.healthzRev(t); got != filesRS.Revision {
		t.Fatalf("standalone files /healthz revision=%s, want %s", got, filesRS.Revision)
	}
	store := docsAndFilesNewLocalStore(t)
	docsAndFilesSeedBlob(t, store, bucket, folder+"/a.txt", "text/plain", "hi")
	stAPI := docsAndFilesNewStorageAPI(t, js, store, &rules.Client{BaseURL: filesProc.baseURL}, filesDir, "solo", "dev")
	if _, _, err := stAPI.SignedURL(ctx, docsAndFilesUser(uid, nil), bucket, folder+"/a.txt"); err != nil {
		t.Fatalf("standalone files allow: %v", err)
	}
	if _, _, err := stAPI.SignedURL(ctx, docsAndFilesGuest(), bucket, folder+"/a.txt"); !errors.Is(err, storage.ErrDenied) {
		t.Fatalf("standalone files deny: got %v, want ErrDenied", err)
	}
}
