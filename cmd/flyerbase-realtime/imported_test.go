package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const asGateway = "FLYERBASE_TEST_AS_GATEWAY"

func TestMain(m *testing.M) {
	if os.Getenv(asGateway) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// The gateway on its own, started as a program with -firestore-ruleset,
// decides listeners by the imported rules: a nested path, a get() lookup,
// a query, and a path that no match covers.
func TestImportedRuleset(t *testing.T) {
	pool := testenv.Postgres(t)
	nc, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: scope}
	st := &projection.Store{Pool: pool}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })

	src, err := os.ReadFile("../../hack/imported/firestore.rules")
	if err != nil {
		t.Fatal(err)
	}
	res, err := firestore.Translate(string(src), firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Log: l, Collections: map[string]string{"Orgs": "orgs", "Orgs_Members": "orgs"}}
	engine := httptest.NewServer(rules.Handler(eng))
	t.Cleanup(engine.Close)
	data := httptest.NewServer((&dataapi.API{Log: l, Store: st, Rules: eng, Firestore: res.Manifest, Source: "//t", TrustPayloadHeader: true}).Handler())
	t.Cleanup(data.Close)

	// The test's schema is in the pool's settings, not in its URL.
	pg, err := url.Parse(os.Getenv("FLYERBASE_TEST_PG"))
	if err != nil {
		t.Fatal(err)
	}
	q := pg.Query()
	q.Set("search_path", pool.Config().ConnConfig.RuntimeParams["search_path"])
	pg.RawQuery = q.Encode()
	addr := testenv.FreeAddr(t)
	args := []string{"-addr", addr, "-nats", nc.ConnectedUrl(), "-pg", pg.String(), "-rules", engine.URL, "-trust-payload-header", "-live-roles=false"}
	start := func(ctx context.Context, ruleset string) (*exec.Cmd, *bytes.Buffer) {
		cmd := exec.CommandContext(ctx, os.Args[0], append(args, "-firestore-ruleset", ruleset)...) //nolint:gosec // this test itself
		cmd.Env = append(os.Environ(), asGateway+"=1")
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		return cmd, &out
	}

	// Without a readable paths.json it doesn't start.
	for name, content := range map[string]string{"missing": "", "cut off": `{"types": [`} {
		bad := t.TempDir()
		if content != "" {
			if err := os.WriteFile(filepath.Join(bad, firestore.ManifestFile), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		tctx, tcancel := context.WithTimeout(ctx, 20*time.Second)
		cmd, out := start(tctx, bad)
		if err := cmd.Run(); err == nil || tctx.Err() != nil || !strings.Contains(out.String(), firestore.ManifestFile) {
			t.Fatalf("%s paths.json: %v\n%s", name, err, out)
		}
		tcancel()
	}

	cmd, out := start(ctx, dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for i := 0; ; i++ {
		res, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = res.Body.Close()
			break
		}
		if i == 100 {
			t.Fatalf("the gateway does not answer: %v\n%s", err, out)
		}
		time.Sleep(100 * time.Millisecond)
	}

	as := func(req *http.Request, who string) {
		req.Header.Set(dataapi.PayloadHeader, base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"sub":%q}`, who)))
	}
	write := func(who, path string, doc map[string]any) {
		t.Helper()
		b, _ := json.Marshal(doc)
		req, _ := http.NewRequest("POST", data.URL+"/v1/documents/"+path, bytes.NewReader(b))
		as(req, who)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusCreated {
			t.Fatalf("%s writes %s: %s", who, path, res.Status)
		}
	}
	// listen returns the status, and the lines of a stream that is open.
	listen := func(who, param, value string) (int, <-chan string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/v1/listen?"+url.Values{param: {value}}.Encode(), nil)
		as(req, who)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		lines := make(chan string, 100)
		go func() {
			defer func() { _ = res.Body.Close(); close(lines) }()
			for sc := bufio.NewScanner(res.Body); sc.Scan(); {
				lines <- sc.Text()
			}
		}()
		return res.StatusCode, lines
	}
	sees := func(lines <-chan string, want string) {
		t.Helper()
		for late := time.After(15 * time.Second); ; {
			select {
			case s, ok := <-lines:
				if !ok {
					t.Fatalf("the listener ended before it had %q", want)
				}
				if strings.Contains(s, want) {
					return
				}
			case <-late:
				t.Fatalf("the listener never had %q", want)
			}
		}
	}

	write("ann", "orgs/o1", map[string]any{"owner": "ann"})
	write("ann", "orgs/o1/members/bob", map[string]any{"role": "reader"})
	write("bob", "orgs/o1/files/f1", map[string]any{"name": "plan"})
	write("bob", "users/bob/notes/n1", map[string]any{"text": "first"})

	// Only the environment itself can write where no rule is.
	ev, err := event.New(event.DocumentCreated, "documents/other/x", event.Origin{Source: "//t", AuthType: event.AuthSystem}, event.DocumentData{New: map[string]any{"a": 1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(ctx, "other/x", commitlog.Any, ev); err != nil {
		t.Fatal(err)
	}
	// Until the projection has it, a listener gets no document and no refusal.
	for late := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		req, _ := http.NewRequest("GET", data.URL+"/v1/documents/other/x", nil)
		as(req, "bob")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode == http.StatusForbidden {
			break
		}
		if res.StatusCode != http.StatusNotFound || time.Now().After(late) {
			t.Fatalf("bob reads other/x: %s, want 403", res.Status)
		}
	}

	code, file := listen("bob", "doc", "orgs/o1/files/f1")
	if code != http.StatusOK {
		t.Fatalf("a member listens to a file: %d", code)
	}
	sees(file, `"plan"`)
	const notes = `{"collection":"users/bob/notes","limit":10}`
	code, list := listen("bob", "query", notes)
	if code != http.StatusOK {
		t.Fatalf("bob listens to their notes: %d", code)
	}
	sees(list, `"first"`)
	write("bob", "users/bob/notes/n2", map[string]any{"text": "second"})
	sees(list, `"second"`)

	for _, c := range []struct{ who, param, value string }{
		{"eve", "doc", "orgs/o1/files/f1"},
		{"eve", "query", notes},
		{"bob", "doc", "other/x"},
		{"bob", "query", `{"collection":"other","limit":10}`},
	} {
		if code, _ := listen(c.who, c.param, c.value); code != http.StatusForbidden {
			t.Errorf("%s listens to %s: %d, want 403", c.who, c.value, code)
		}
	}
}
