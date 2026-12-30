package main

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 ETag in test store
	crand "crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

// fbKitEnv has this test's own binary be flyerbase-storage, so that
// nothing has to be built.
const fbKitEnv = "FLYERBASE_TEST_FIREBASE_RULES_MAIN"

func init() {
	if os.Getenv(fbKitEnv) != "" {
		main()
		os.Exit(0)
	}
}

func fbKitEnviron() []string {
	return append(os.Environ(), fbKitEnv+"=1", "GORACE=atexit_sleep_ms=0", "S3_ACCESS_KEY_ID=test", "S3_SECRET_ACCESS_KEY=test")
}

func fbKitRandHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := crand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func fbKitFreeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

type fbKitObj struct {
	data  []byte
	ctype string
	gen   string
	mod   time.Time
}

type fbKitS3 struct {
	mu   sync.Mutex
	objs map[string]fbKitObj
}

func newFbKitS3(t *testing.T) (*fbKitS3, *httptest.Server) {
	t.Helper()
	s := &fbKitS3{objs: map[string]fbKitObj{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *fbKitS3) seed(physical, bucket, name, ctype, gen string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs["/"+physical+"/"+bucket+"/"+name] = fbKitObj{
		data:  append([]byte(nil), data...),
		ctype: ctype,
		gen:   gen,
		mod:   time.Now().UTC(),
	}
}

func (s *fbKitS3) has(physical, bucket, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objs["/"+physical+"/"+bucket+"/"+name]
	return ok
}

func (s *fbKitS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		if q.Has("list-type") || q.Has("prefix") || strings.Count(strings.TrimPrefix(k, "/"), "/") == 0 {
			prefix := q.Get("prefix")
			startAfter := q.Get("start-after")
			base := strings.TrimSuffix(k, "/") + "/"
			s.mu.Lock()
			var keys []string
			for full := range s.objs {
				if !strings.HasPrefix(full, base) {
					continue
				}
				rel := strings.TrimPrefix(full, base)
				if !strings.HasPrefix(rel, prefix) || (startAfter != "" && rel <= startAfter) {
					continue
				}
				keys = append(keys, rel)
			}
			slices.Sort(keys)
			type item struct {
				Key          string `xml:"Key"`
				Size         int    `xml:"Size"`
				ETag         string `xml:"ETag"`
				LastModified string `xml:"LastModified"`
			}
			var out []item
			for _, rel := range keys {
				o := s.objs[base+rel]
				out = append(out, item{
					Key:          rel,
					Size:         len(o.data),
					ETag:         fmt.Sprintf(`"%x"`, md5.Sum(o.data)), //nolint:gosec // S3 ETag
					LastModified: o.mod.UTC().Format(time.RFC3339),
				})
			}
			s.mu.Unlock()
			type resp struct {
				XMLName  xml.Name `xml:"ListBucketResult"`
				Contents []item   `xml:"Contents"`
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_ = xml.NewEncoder(w).Encode(resp{Contents: out})
			return
		}
		s.mu.Lock()
		o, ok := s.objs[k]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", o.ctype)
		w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(o.data)

	case http.MethodHead:
		s.mu.Lock()
		o, ok := s.objs[k]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
		w.Header().Set("Content-Type", o.ctype)
		if o.gen != "" {
			w.Header().Set("X-Amz-Meta-Fb-Generation", o.gen)
		}
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(o.data))) //nolint:gosec // S3 ETag
		w.Header().Set("Last-Modified", o.mod.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)

	case http.MethodPut:
		if r.Header.Get("If-None-Match") == "*" {
			s.mu.Lock()
			_, exists := s.objs[k]
			s.mu.Unlock()
			if exists {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
			unesc, _ := url.PathUnescape(src)
			srcKey := "/" + strings.TrimPrefix(unesc, "/")
			s.mu.Lock()
			o, ok := s.objs[srcKey]
			if !ok {
				s.mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Header.Get("X-Amz-Metadata-Directive") == "REPLACE" {
				if ct := r.Header.Get("Content-Type"); ct != "" {
					o.ctype = ct
				}
				o.gen = r.Header.Get("X-Amz-Meta-Fb-Generation")
			}
			s.objs[k] = o
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<CopyObjectResult><ETag>"%x"</ETag></CopyObjectResult>`, md5.Sum(o.data)) //nolint:gosec // S3 ETag
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.objs[k] = fbKitObj{
			data:  body,
			ctype: r.Header.Get("Content-Type"),
			gen:   r.Header.Get("X-Amz-Meta-Fb-Generation"),
			mod:   time.Now().UTC(),
		}
		s.mu.Unlock()
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(body))) //nolint:gosec // S3 ETag
		w.WriteHeader(http.StatusOK)

	case http.MethodDelete:
		s.mu.Lock()
		delete(s.objs, k)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type fbKitRunning struct {
	baseURL string
	cmd     *exec.Cmd
	out     *fbKitSafeBuf
}

type fbKitSafeBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *fbKitSafeBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *fbKitSafeBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startFbKitServer(t *testing.T, natsURL, rulesURL, s3URL, physical string, extraArgs ...string) (*fbKitRunning, error) {
	t.Helper()
	addr := fbKitFreeAddr(t)
	args := []string{
		"-addr", addr,
		"-nats", natsURL,
		"-rules", rulesURL,
		"-s3-endpoint", s3URL,
		"-s3-bucket", physical,
		"-trust-payload-header",
		"-live-roles=false",
	}
	args = append(args, extraArgs...)
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = fbKitEnviron()
	out := &fbKitSafeBuf{}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	baseURL := "http://" + addr
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			return nil, fmt.Errorf("flyerbase-storage exited early (%w):\n%s", err, out.String())
		default:
		}
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/healthz", nil)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				t.Cleanup(func() {
					_ = cmd.Process.Kill()
					select {
					case err := <-exited:
						_ = err
					case <-time.After(3 * time.Second):
					}
				})
				return &fbKitRunning{baseURL: baseURL, cmd: cmd, out: out}, nil
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	return nil, fmt.Errorf("flyerbase-storage did not become healthy:\n%s", out.String())
}

func fbKitPayload(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func fbKitDo(t *testing.T, method, rawURL, payload string, body []byte, headers map[string]string) (int, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, r)
	if err != nil {
		t.Fatal(err)
	}
	if payload != "" {
		req.Header.Set("X-Jwt-Payload", payload)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b
}

func fbKitObjectURL(baseURL, bucket, name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return fmt.Sprintf("%s/v1/buckets/%s/objects/%s", baseURL, url.PathEscape(bucket), strings.Join(segs, "/"))
}

var (
	fbKitCLIBinOnce sync.Once
	fbKitCLIBinPath string
	fbKitCLIBinErr  error
)

func fbKitCLIBinary(t *testing.T) string {
	t.Helper()
	fbKitCLIBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fb-cli-firebase-rules-bin-*")
		if err != nil {
			fbKitCLIBinErr = err
			return
		}
		bin := filepath.Join(dir, "flyerbase")
		cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", bin, "../flyerbase")
		out, err := cmd.CombinedOutput()
		if err != nil {
			fbKitCLIBinErr = fmt.Errorf("build flyerbase: %w\n%s", err, out)
			return
		}
		fbKitCLIBinPath = bin
	})
	if fbKitCLIBinErr != nil {
		t.Fatal(fbKitCLIBinErr)
	}
	return fbKitCLIBinPath
}

var fbRulesBin struct {
	once sync.Once
	path string
	err  error
}

// fbRulesService builds flyerbase-rules once.
func fbRulesService(t *testing.T) string {
	t.Helper()
	fbRulesBin.once.Do(func() {
		dir, err := os.MkdirTemp("", "fb-rules-bin-*")
		if err != nil {
			fbRulesBin.err = err
			return
		}
		fbRulesBin.path = filepath.Join(dir, "flyerbase-rules")
		if out, err := exec.Command("go", "build", "-ldflags=-s -w", "-o", fbRulesBin.path, "../flyerbase-rules").CombinedOutput(); err != nil {
			fbRulesBin.err = fmt.Errorf("build flyerbase-rules: %w\n%s", err, out)
		}
	})
	if fbRulesBin.err != nil {
		t.Fatal(fbRulesBin.err)
	}
	return fbRulesBin.path
}

// fbRulesImport runs `flyerbase rules import` on a file with this text, and
// gives back the ruleset's directory, what was printed and the exit code.
func fbRulesImport(t *testing.T, text string, flags ...string) (dir, printed string, code int) {
	t.Helper()
	at := t.TempDir()
	file, dir := filepath.Join(at, "storage.rules"), filepath.Join(at, "files")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, fbKitCLIBinary(t), append(append([]string{"rules", "import", "-out", dir}, flags...), file)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	t.Logf("flyerbase rules import %s: exit %d\n%s%s", strings.Join(flags, " "), cmd.ProcessState.ExitCode(), stdout.String(), stderr.String())
	return dir, stdout.String(), cmd.ProcessState.ExitCode()
}

// fbFiles is a Storage API that asks an imported ruleset.
type fbFiles struct {
	t        *testing.T
	s3       *fbKitS3
	physical string
	base     string
}

func fbRulesServe(t *testing.T, text string, flags ...string) *fbFiles {
	t.Helper()
	dir, _, code := fbRulesImport(t, text, flags...)
	if code != 0 {
		t.Fatalf("the import ended with %d", code)
	}
	nc, _ := testenv.NATS(t)
	addr := fbKitFreeAddr(t)
	out := &fbKitSafeBuf{}
	cmd := exec.Command(fbRulesService(t), "-addr", addr, "-rules", dir, "-imported", "-nats", nc.ConnectedUrl(), "-project", "demo", "-env", "dev")
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	for late := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if res, err := http.Get("http://" + addr + "/healthz"); err == nil {
			_ = res.Body.Close()
			break
		}
		select {
		case <-exited:
			t.Fatalf("flyerbase-rules -imported ended:\n%s", out)
		default:
		}
		if time.Now().After(late) {
			t.Fatalf("flyerbase-rules -imported doesn't answer:\n%s", out)
		}
	}
	s3, s3Srv := newFbKitS3(t)
	f := &fbFiles{t: t, s3: s3, physical: "phys-" + fbKitRandHex(t, 4)}
	srv, err := startFbKitServer(t, nc.ConnectedUrl(), "http://"+addr, s3Srv.URL, f.physical, "-firebase-ruleset", dir)
	if err != nil {
		t.Fatal(err)
	}
	f.base = srv.baseURL
	return f
}

func (f *fbFiles) seed(bucket string, names ...string) {
	for _, n := range names {
		f.s3.seed(f.physical, bucket, n, "text/plain", "gen-1", []byte("old"))
	}
}

func fbUser(t *testing.T) string { return fbKitPayload(t, map[string]any{"sub": "ann"}) }

func (f *fbFiles) do(who, method, bucket, name, query string) int {
	f.t.Helper()
	var body []byte
	if method == http.MethodPut {
		body = []byte("new")
	}
	st, said := fbKitDo(f.t, method, fbKitObjectURL(f.base, bucket, name)+query, who, body, map[string]string{"Content-Type": "text/plain"})
	if st >= 500 {
		f.t.Errorf("%s %s/%s%s: %d %s", method, bucket, name, query, st, said)
	}
	return st
}

func (f *fbFiles) want(who, method, bucket, name, query string, want int) {
	f.t.Helper()
	if got := f.do(who, method, bucket, name, query); got != want {
		f.t.Errorf("%s %s/%s%s: got %d, want %d", method, bucket, name, query, got, want)
	}
}

// list is what a listing of the folder shows, folders with a slash at the end.
func (f *fbFiles) list(who, bucket, folder string) []string {
	f.t.Helper()
	st, said := fbKitDo(f.t, http.MethodGet, f.base+"/v1/buckets/"+url.PathEscape(bucket)+"/objects?pageSize=1000&folder="+url.QueryEscape(folder), who, nil, nil)
	if st != http.StatusOK {
		f.t.Fatalf("listing %s/%s: %d %s", bucket, folder, st, said)
	}
	var l struct {
		Files   []struct{ Name string } `json:"files"`
		Folders []string                `json:"folders"`
	}
	if err := json.Unmarshal(said, &l); err != nil {
		f.t.Fatal(err)
	}
	out := []string{}
	for _, x := range l.Files {
		out = append(out, x.Name)
	}
	for _, x := range l.Folders {
		out = append(out, x+"/")
	}
	slices.Sort(out)
	return out
}

func (f *fbFiles) wantList(who, bucket, folder string, want ...string) {
	f.t.Helper()
	slices.Sort(want)
	if got := f.list(who, bucket, folder); !slices.Equal(got, want) {
		f.t.Errorf("listing %s/%s shows %q, want %q", bucket, folder, got, want)
	}
}

func fbStorage(matches string) string {
	return "rules_version = '2';\nservice firebase.storage {\n  match /b/{bucket}/o {\n" + matches + "\n  }\n}\n"
}

const (
	fbRead = http.StatusTemporaryRedirect
	fbMade = http.StatusCreated
	fbNo   = http.StatusForbidden
	fbOK   = http.StatusOK
	fbNone = http.StatusNotFound
)

func TestStorageRulesDemo(t *testing.T) {
	f := fbRulesServe(t, fbStorage(`    match /public/{rest=**} { allow read; }
    match /inbox/{file} { allow create: if true; }`))
	f.seed("uploads", "public/2026/menu.pdf", "inbox/old.txt")
	ann := fbUser(t)
	for _, c := range []struct {
		method, name string
		want         int
	}{
		{http.MethodGet, "public/2026/menu.pdf", fbRead},
		{http.MethodPut, "public/2026/menu.pdf", fbNo},
		{http.MethodPut, "inbox/new.txt", fbMade},
		{http.MethodGet, "inbox/new.txt", fbNo},
		{http.MethodGet, "elsewhere/x", fbNo},
	} {
		got := f.do(ann, c.method, "uploads", c.name, "")
		fmt.Printf("%-4s uploads/%s -> HTTP %d\n", c.method, c.name, got)
		if got != c.want {
			t.Errorf("%s %s: got %d, want %d", c.method, c.name, got, c.want)
		}
	}
}

// Each method alone, and read and write, against everything that the API does with a file.
func TestStorageRulesOperations(t *testing.T) {
	id := fbKitRandHex(t, 3)
	means := map[string][]string{
		"get": {"get"}, "list": {"list"}, "create": {"create"}, "update": {"update"}, "delete": {"delete"},
		"read": {"get", "list"}, "write": {"create", "update", "delete"},
		"get, delete": {"get", "delete"}, "list, create": {"list", "create"}, "update, delete": {"update", "delete"},
		"get, list, delete": {"get", "list", "delete"}, "update, list, create": {"update", "list", "create"}, "read, delete": {"get", "list", "delete"},
	}
	var src strings.Builder
	folder := map[string]string{}
	for m := range means {
		folder[m] = strings.ReplaceAll(m, ", ", "-") + "-" + id
		cond := []string{";", ": if true;"}[rand.IntN(2)]
		fmt.Fprintf(&src, "    match /%s/{file} { allow %s%s }\n", folder[m], m, cond)
	}
	open := "open-" + id
	fmt.Fprintf(&src, "    match /%s/{file} { allow read, write; }\n", open)
	f := fbRulesServe(t, fbStorage(src.String()))
	bucket, ann := "b-"+id, fbUser(t)
	f.seed(bucket, open+"/src")
	either := func(ok bool, yes int) int {
		if ok {
			return yes
		}
		return fbNo
	}
	for m, dir := range folder {
		may := func(op string) bool { return slices.Contains(means[m], op) }
		t.Run(m, func(t *testing.T) {
			f.t = t
			f.seed(bucket, dir+"/a", dir+"/b", dir+"/c", dir+"/d", dir+"/e")
			f.s3.seed(f.physical, bucket, dir+"/raw", "text/plain", "", []byte("raw"))
			if may("list") {
				f.wantList(ann, bucket, dir, dir+"/a", dir+"/b", dir+"/c", dir+"/d", dir+"/e", dir+"/raw")
			} else {
				f.wantList(ann, bucket, dir)
			}
			f.want(ann, http.MethodGet, bucket, dir+"/a", "", either(may("get"), fbRead))
			f.want(ann, http.MethodHead, bucket, dir+"/a", "", either(may("get"), fbRead))
			f.want(ann, http.MethodGet, bucket, dir+"/a", "?alt=url", either(may("get"), fbOK))
			f.want(ann, http.MethodGet, bucket, dir+"/gone", "", either(may("get"), fbNone))
			f.want(ann, http.MethodDelete, bucket, dir+"/gone", "", either(may("delete"), fbNone))

			// An upload is a create, also in place of a file, and update never lets one through.
			f.want(ann, http.MethodPut, bucket, dir+"/new", "", either(may("create"), fbMade))
			f.want(ann, http.MethodPut, bucket, dir+"/a", "", either(may("create"), fbMade))
			f.want(ann, http.MethodPost, bucket, dir+"/raw", "", either(may("create"), fbMade))
			if there := f.s3.has(f.physical, bucket, dir+"/new"); there != may("create") {
				t.Errorf("a new file is there: %v", there)
			}

			// A copy reads one file and makes the other. A move deletes the first as well.
			f.want(ann, http.MethodPost, bucket, dir+"/b", "?copyFrom="+open+"/src", either(may("create"), fbMade))
			f.want(ann, http.MethodPost, bucket, dir+"/copy", "?copyFrom="+open+"/src", either(may("create"), fbMade))
			f.want(ann, http.MethodPost, bucket, open+"/of-"+dir, "?copyFrom="+dir+"/c", either(may("get"), fbMade))
			f.want(ann, http.MethodPost, bucket, open+"/was-"+dir, "?move=true&copyFrom="+dir+"/d", either(may("get") && may("delete"), fbMade))
			if there := f.s3.has(f.physical, bucket, dir+"/d"); there == (may("get") && may("delete")) {
				t.Errorf("after the move the old file is there: %v", there)
			}

			f.want(ann, http.MethodDelete, bucket, dir+"/e", "", either(may("delete"), fbOK))
			if there := f.s3.has(f.physical, bucket, dir+"/e"); there == may("delete") {
				t.Errorf("after the delete the file is there: %v", there)
			}
		})
	}
}

// fbFits says whether a match path covers a file: * is {name} and ** is {name=**}.
func fbFits(path, file []string) bool {
	switch {
	case len(path) == 0:
		return len(file) == 0
	case path[0] == "**":
		return fbFits(path[1:], file) || len(file) > 0 && fbFits(path, file[1:])
	case len(file) == 0:
		return false
	}
	return (path[0] == "*" || path[0] == file[0]) && fbFits(path[1:], file[1:])
}

type fbAllow struct {
	path []string
	ops  []string
	yes  bool
}

// fbRandomRules writes nested match statements at random, and what they say.
func fbRandomRules(r *rand.Rand, words []string) (string, []fbAllow) {
	var src strings.Builder
	var all []fbAllow
	names := 0
	var block func(prefix []string, depth int)
	block = func(prefix []string, depth int) {
		for range 1 + r.IntN(3) {
			path := slices.Clone(prefix)
			text := ""
			for range 1 + r.IntN(2) {
				names++
				switch k := r.IntN(10); {
				case k < 6:
					w := words[r.IntN(len(words))]
					path, text = append(path, w), text+"/"+w
				case k < 8 || slices.Contains(path, "**"):
					path, text = append(path, "*"), text+fmt.Sprintf("/{v%d}", names)
				default:
					path, text = append(path, "**"), text+fmt.Sprintf("/{v%d=**}", names)
				}
			}
			in := strings.Repeat("  ", depth+2)
			fmt.Fprintf(&src, "%smatch %s {\n", in, text)
			for range r.IntN(3) {
				ops := []string{"get", "list", "create", "update", "delete", "read", "write"}
				r.Shuffle(len(ops), func(i, j int) { ops[i], ops[j] = ops[j], ops[i] })
				a := fbAllow{path: path, ops: ops[:1+r.IntN(4)], yes: r.IntN(4) > 0}
				cond := ": if false"
				if a.yes {
					cond = []string{"", ": if true"}[r.IntN(2)]
				}
				fmt.Fprintf(&src, "%s  allow %s%s;\n", in, strings.Join(a.ops, ", "), cond)
				all = append(all, a)
			}
			if depth < 2 && r.IntN(2) == 0 {
				block(path, depth+1)
			}
			fmt.Fprintf(&src, "%s}\n", in)
		}
	}
	block(nil, 0)
	return src.String(), all
}

// Rules made up at random, compared with a matcher of ten lines.
func TestStorageRulesPaths(t *testing.T) {
	for round := range 4 {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			seed := rand.Uint64()
			r := rand.New(rand.NewPCG(seed, 1))
			id := fbKitRandHex(t, 2)
			words := []string{"a" + id, "A" + id, "b-" + id + ".x", "b"} // b begins a bucket's path too, and below a near miss of the dot
			var src string
			var all []fbAllow
			for {
				if src, all = fbRandomRules(r, words); len(all) >= 8 {
					break
				}
			}
			t.Logf("seed %d", seed)
			f := fbRulesServe(t, fbStorage(src))
			may := func(op, name string) bool {
				group := "write"
				if op == "get" || op == "list" {
					group = "read"
				}
				return slices.ContainsFunc(all, func(a fbAllow) bool {
					return a.yes && (slices.Contains(a.ops, op) || slices.Contains(a.ops, group)) && fbFits(a.path, strings.Split(name, "/"))
				})
			}
			// All names of up to three parts.
			var names []string
			level := []string{""}
			for range 3 {
				var next []string
				for _, p := range level {
					for _, w := range words {
						next = append(next, strings.TrimPrefix(p+"/"+w, "/"))
					}
				}
				names, level = append(names, next...), next
			}
			near := "b-" + id + "yx"
			names = append(names, near, near+"/"+near, words[0]+"/"+near, near+"/"+words[1], words[0]+"/"+words[0]+"/"+words[1]+"/"+words[0], words[1]+"/"+words[1]+"/"+words[1]+"/"+words[1]+"/"+words[2], "other"+id)
			bucket, ann := "b-"+id, fbUser(t)
			f.seed(bucket, names...)

			folders := map[string]map[string]bool{"": {}}
			for _, n := range names {
				segs := strings.Split(n, "/")
				for i := range segs {
					in := strings.Join(segs[:i], "/")
					if folders[in] == nil {
						folders[in] = map[string]bool{}
					}
					if may("list", n) {
						entry := strings.Join(segs[:i+1], "/")
						if i < len(segs)-1 {
							entry += "/"
						}
						folders[in][entry] = true
					}
				}
			}
			for in, shown := range folders {
				var want []string
				for e := range shown {
					want = append(want, e)
				}
				f.wantList(ann, bucket, in, want...)
			}
			for _, n := range names {
				want := map[bool][3]int{true: {fbRead, fbMade, fbOK}, false: {fbNo, fbNo, fbNo}}
				f.want(ann, http.MethodGet, bucket, n, "", want[may("get", n)][0])
				f.want(ann, http.MethodPut, bucket, n, "", want[may("create", n)][1])
				f.want(ann, http.MethodDelete, bucket, n, "", want[may("delete", n)][2])
			}
			if t.Failed() {
				t.Log(src)
			}
		})
	}
}

// The edges of paths, one by one.
func TestStorageRulesPathEdges(t *testing.T) {
	id := fbKitRandHex(t, 3)
	photos, other, bin := "photos-"+id, "other-"+id, "v"+id
	f := fbRulesServe(t, `rules_version = '2';
service firebase.storage {
  match /b/`+photos+`/o {
    match /mine/{f} { allow read, write; }
    match /{any}/both { allow get; }
  }
  match /b/{bucket}/o/in-one/{f} { allow read; }
  match /b/{`+bin+`}/o/named/{f} { allow get; }
  match /b/`+strings.ToUpper(photos)+`/o/caps/{f} { allow read; }
  match /b/{bucket}/files/{f} { allow read, write; }
  match /b/{bucket}/files/nearly/{f} { allow read, write; }
  match /b/{bucket}/o {
    allow read, write; // no file is called nothing
    match /b/`+other+`/o/secret/{f} { allow read, write; } // a folder called b, in any bucket
    match /b/{any}/o/{x}/{f} { allow delete; }
    match /zero/{rest=**} { allow read; }
    match /zero/{rest=**}/end { allow delete; }
    match /v1.0/{f} { allow get; }
    match /many/{rest=**} { allow get; }
    match /mid/{path=**}/thumbs/{f} { allow get; }
    match /deep/{path=**} {
      match /leaf { allow get; }
    }
    match /twice/{f} { allow get: if false; }
    match /twice/{f} { allow get: if true; }
    match /twice/{f=**} { allow get: if false; }
    match /outer/{x} {
      allow get;
      match /inner { allow delete; }
    }
  }
  match /stray/{f} { allow read, write; }
}
`)
	ann := fbUser(t)
	odd := []string{"with space", "ümlaut 100%", `quo"te`, `back\slash`, "*", "{f}", "**", "{rest=**}", "a+b&c?d#e", "'"}
	for _, o := range odd {
		f.seed(photos, "mine/"+o, "zero/"+o+"/"+o, "closed/"+o)
	}
	f.seed(photos, "zero", "mid/thumbs/a", "mid/x/y/thumbs/a", "deep/leaf", "deep/x/y/leaf")
	f.seed(other, "mine/a")
	for _, o := range odd {
		f.want(ann, http.MethodGet, photos, "mine/"+o, "", fbRead)
		f.want(ann, http.MethodGet, photos, "zero/"+o+"/"+o, "", fbRead)
		f.want(ann, http.MethodGet, photos, "closed/"+o, "", fbNo)
	}
	for _, c := range []struct {
		bucket, name string
		want         int
	}{
		{photos, "mine/new", fbNone}, // allowed, and not there
		{photos, "mine/x/y", fbNo},   // {f} is one part
		{photos, "mine", fbNo},       // and never none
		{photos, "MINE/new", fbNo},   // letters count
		{photos, "mine2/new", fbNo},  // as a whole
		{photos, "x/mine/new", fbNo}, // from the start
		{other, "mine/a", fbNo},      // another bucket
		{other, "x/both", fbNo},      //
		{photos, "x/both", fbNone},   //
		{photos, "in-one/a", fbNone}, // the whole path in one match
		{other, "in-one/a", fbNone},  //
		{other, "in-one/a/b", fbNo},  //
		{photos, "caps/a", fbNo},     // letters count in the bucket too
		{strings.Replace(photos, "-", "x", 1), "mine/new", fbNo},
		{photos, "named/a", fbNone}, // whatever the bucket's wildcard is called
		{other, "named/a", fbNone},
		{photos, "nearly/a", fbNo}, // files are under o
		{photos, "files/nearly/a", fbNo},
		{photos, "files/a", fbNo},
		{photos, "v1.0/a", fbNone},
		{photos, "v1x0/a", fbNo},
		{photos, "many/1/2/3/4/5/6/7/8/9/10/11/12", fbNone},
		{photos, "manyx/1/2/3/4/5/6/7", fbNo},
		{photos, "zero", fbRead},         // {rest=**} may be none
		{photos, "zero/end", fbNone},     //
		{photos, "zerox", fbNo},          //
		{photos, "mid/thumbs/a", fbRead}, // also in the middle
		{photos, "mid/x/y/thumbs/a", fbRead},
		{photos, "mid/x/y/a", fbNo},
		{photos, "mid/x/thumbs/a/b", fbNo},
		{photos, "mid/thumbs", fbNo},
		{photos, "deep/leaf", fbRead},
		{photos, "deep/x/y/leaf", fbRead},
		{photos, "deep/x/y", fbNo},
		{photos, "twice/a", fbNone}, // one that allows is enough
		{photos, "twice/a/b", fbNo},
		{photos, "outer/a", fbNone},
		{photos, "outer/a/inner", fbNo}, // the outer rule is for its own path
		{photos, "outer/a/other", fbNo},
		{other, "secret/a", fbNo}, // a path in a statement goes on from the one around it
		{photos, "secret/a", fbNo},
		{other, "b/" + other + "/o/secret/a", fbNone},
		{photos, "b/" + other + "/o/secret/a", fbNone},
		{photos, "b/" + photos + "/o/secret/a", fbNo},
		{photos, "stray/a", fbNo}, // not under /b/{bucket}/o
		{photos, "o/stray/a", fbNo},
		{photos, "anything", fbNo},
		{"stray", "a", fbNo},
	} {
		f.want(ann, http.MethodGet, c.bucket, c.name, "", c.want)
	}
	f.want(ann, http.MethodDelete, photos, "zero/end", "", fbNone)
	f.want(ann, http.MethodDelete, photos, "zero/a/b/end", "", fbNone)
	f.want(ann, http.MethodDelete, photos, "zero/a/b/end/c", "", fbNo)
	f.want(ann, http.MethodDelete, photos, "outer/a/inner", "", fbNone)
	f.want(ann, http.MethodDelete, photos, "b/x/o/y/z", "", fbNone)
	f.want(ann, http.MethodDelete, photos, "y/z", "", fbNo)
	f.want(ann, http.MethodPut, other, "secret/a", "", fbNo)
	f.want(ann, http.MethodDelete, photos, "outer/a", "", fbNo)
	f.want(ann, http.MethodPut, photos, "stray/a", "", fbNo)
	f.wantList(ann, other, "")
}

func TestStorageRulesWorkloads(t *testing.T) {
	id := fbKitRandHex(t, 3)
	src := fbStorage(`    match /shut/{f} { allow read, write: if false; }
    match /look/{f} { allow get; }`)
	job, ann := fbKitPayload(t, map[string]any{"sub": "job-" + id, "kind": "workload"}), fbUser(t)
	for _, flags := range [][]string{nil, {"-no-workloads"}} {
		f := fbRulesServe(t, src, flags...)
		f.seed(id, "shut/a", "shut/b", "none/a", "none/b", "look/a")
		want, shown := [4]int{fbRead, fbMade, fbOK, fbMade}, []string{"shut/a", "shut/b"}
		if flags != nil {
			want, shown = [4]int{fbNo, fbNo, fbNo, fbNo}, nil
		}
		// What the rules let everybody do, a workload may do with -no-workloads too.
		for _, who := range []string{ann, job, ""} {
			f.want(who, http.MethodGet, id, "look/a", "", fbRead)
		}
		f.want(ann, http.MethodPut, id, "look/a", "", fbNo)
		f.want("", http.MethodPut, id, "look/a", "", fbNo)
		f.want(job, http.MethodPut, id, "look/a", "", want[1])
		f.wantList(ann, id, "shut")
		f.wantList(job, id, "shut", shown...)
		for _, dir := range []string{"shut/", "none/"} {
			for who, want := range map[string][4]int{ann: {fbNo, fbNo, fbNo, fbNo}, job: want} {
				f.want(who, http.MethodGet, id, dir+"a", "", want[0])
				f.want(who, http.MethodPut, id, dir+"new", "", want[1])
				f.want(who, http.MethodPost, id, dir+"copy", "?copyFrom="+dir+"a", want[3])
				f.want(who, http.MethodDelete, id, dir+"b", "", want[2])
			}
		}
	}
}

type fbReport struct {
	Allows     int `json:"allows"`
	Translated int `json:"translated"`
	Partial    int `json:"partial"`
	Dropped    int `json:"dropped"`
	Issues     []struct {
		Line     int    `json:"line"`
		Severity string `json:"severity"`
		Message  string `json:"message"`
	} `json:"issues"`
}

func fbReportOf(t *testing.T, src string) fbReport {
	t.Helper()
	_, out, code := fbRulesImport(t, src, "-json")
	var r fbReport
	if err := json.Unmarshal([]byte(out), &r); err != nil || code != 0 {
		t.Fatalf("exit %d, %v", code, err)
	}
	return r
}

// What the import can't translate is a no, whatever stands around it, and the report says where it is.
func TestStorageRulesUnsupported(t *testing.T) {
	id := fbKitRandHex(t, 3)
	unknown := []string{
		"hashing.md5('" + id + "').toHexString() == 'x'",
		"hashing.md5('" + id + "').toHexString() != 'x'",
		"!(hashing.md5('" + id + "').toHexString() == 'x')",
		"!(math.abs(1.5) == 7.5)",
		"math.abs(1.5) != 7.5",
		"false || !(math.abs(1.5) == 7.5)",
		"true && math.abs(1.5) != 7.5",
		"true && math.abs(1.5) != 7.5", // once more, on another line
	}
	var src strings.Builder
	src.WriteString("rules_version = '2';\nservice firebase.storage {\n  match /b/{bucket}/o {\n")
	line := 3
	var lines []int
	add := func(s string) { src.WriteString(s + "\n"); line++ }
	for i, c := range unknown {
		add("")
		add(fmt.Sprintf("    match /u%d/{f} {", i))
		add("      allow read, write: if " + c + ";")
		lines = append(lines, line)
		add("    }")
	}
	add("    match /u0/{f} { allow get: if true; }")
	add("    match /ok/{f} { allow read; }")
	add("    match /no/{f} { allow read: if false; }")
	src.WriteString("  }\n}\n")
	all := len(unknown) + 3

	r := fbReportOf(t, src.String())
	if r.Allows != all || r.Translated != 3 || r.Partial+r.Dropped != len(unknown) {
		t.Errorf("the report counts %d allow statements, %d translated, %d partial, %d dropped; want %d and 3", r.Allows, r.Translated, r.Partial, r.Dropped, all)
	}
	var said []int
	for _, is := range r.Issues {
		if is.Message == "" {
			t.Errorf("line %d has no message", is.Line)
		}
		said = append(said, is.Line)
	}
	slices.Sort(said)
	if said = slices.Compact(said); !slices.Equal(said, lines) {
		t.Errorf("the report names the lines %v, want %v", said, lines)
	}

	_, printed, code := fbRulesImport(t, src.String(), "-min-coverage", "27")
	if want := fmt.Sprintf("%d allow statements: 3 translated,", all); code != 0 || !strings.Contains(printed, want) || !strings.Contains(printed, "(coverage 27%)") {
		t.Errorf("with -min-coverage 27: exit %d, want 0, %q and (coverage 27%%)", code, want)
	}
	for _, l := range lines {
		if !strings.Contains(printed, fmt.Sprintf("| %d |", l)) {
			t.Errorf("the printed report doesn't name line %d", l)
		}
	}
	if _, _, code := fbRulesImport(t, src.String(), "-min-coverage", "28"); code == 0 {
		t.Error("with -min-coverage 28 the import succeeds")
	}
	if _, _, code := fbRulesImport(t, fbStorage("    match /a/{f} { allow read; allow write: if false; }"), "-min-coverage", "100"); code != 0 {
		t.Errorf("rules that translate fully with -min-coverage 100: exit %d", code)
	}

	f, ann := fbRulesServe(t, src.String()), fbUser(t)
	for i := range unknown {
		dir := fmt.Sprintf("u%d", i)
		f.seed(id, dir+"/a")
		get := fbNo
		if i == 0 { // another match allows it
			get = fbRead
		}
		f.want(ann, http.MethodGet, id, dir+"/a", "", get)
		f.want(ann, http.MethodPut, id, dir+"/a", "", fbNo)
		f.want(ann, http.MethodPut, id, dir+"/new", "", fbNo)
		f.want(ann, http.MethodDelete, id, dir+"/a", "", fbNo)
		f.wantList(ann, id, dir)
	}
	f.want(ann, http.MethodGet, id, "ok/a", "", fbNone)
	f.want(ann, http.MethodGet, id, "no/a", "", fbNo)
}

// Conditions of the parts that follow are a no here, whether they are translated already or not.
func TestStorageRulesNeverWider(t *testing.T) {
	id := fbKitRandHex(t, 3)
	// All of these are a no for ann and a file of three bytes on Firebase too.
	never := []string{
		"request.auth == null", "request.auth.uid == 'bob" + id + "'", "request.auth.token.admin == true", "request.auth.token.nope != 'x'",
		"request.resource.size > 1000", "resource.size > 1000", "request.resource.contentType == 'image/png'",
		"request.time < timestamp.date(2020, 1, 1)", "f == 'x'", "f != f", "bucket == 'x'",
		"firestore.exists(/databases/(default)/documents/a/b)", "firestore.get(/databases/(default)/documents/a/b).data.x == 1",
		// Nearly a yes.
		"request.auth.uid == 'ANN'", "'Ann' == request.auth.uid", "request.auth.uid == 'an'", "request.auth.uid != 'ann'", "!(request.auth.uid == 'ann')",
		"request.auth.uid in ['ANN', 'bob']", "request.auth.uid.matches('an')", "request.auth.uid.size() < 3",
		"request.auth != null && request.auth.uid == 'ANN'", "request.auth != null && false", "!(request.auth != null)",
		"request.auth.token.role == 'admin'", "'admin' == request.auth.token.role", "request.auth.token.role != 'admin'", "request.auth.token.role in ['admin']",
		"request.resource.size < 3", "3 > request.resource.size", "request.resource.size <= 2", "request.resource.size != 3", "resource.size < 3", "resource.size > 3",
		"request.resource.contentType == 'TEXT/plain'", "request.resource.contentType.matches('text')", "f == 'A' || f == 'NEW'", "bucket == '" + strings.ToUpper(id) + "X'",
	}
	var src strings.Builder
	for i, c := range never {
		fmt.Fprintf(&src, "    match /n%d/{f} { allow read, write: if %s; }\n", i, c)
	}
	f, ann := fbRulesServe(t, fbStorage(src.String())), fbUser(t)
	for i, c := range never {
		dir := fmt.Sprintf("n%d", i)
		f.seed(id, dir+"/a")
		for method, name := range map[string]string{http.MethodGet: "/a", http.MethodPut: "/new", http.MethodDelete: "/a"} {
			if got := f.do(ann, method, id, dir+name, ""); got != fbNo {
				t.Errorf("%s with `if %s`: got %d, want %d", method, c, got, fbNo)
			}
		}
		f.wantList(ann, id, dir)
	}
}

// A file with both services is imported for Firestore, as before. The one with only files is for files.
func TestStorageRulesBothServices(t *testing.T) {
	storage := "service firebase.storage {\n  match /b/{bucket}/o {\n    match /{all=**} { allow read, write; }\n  }\n}\n"
	docs := "service cloud.firestore {\n  match /databases/{database}/documents {\n    match /notes/{id} { allow get; allow list: if false; }\n  }\n}\n"
	head := "rules_version = '2';\n"

	if r := fbReportOf(t, head+storage); r.Allows != 1 || r.Translated != 1 || len(r.Issues) != 0 {
		t.Errorf("only files: %+v", r)
	}
	alone, _, _ := fbRulesImport(t, head+docs)
	type paths struct {
		Types []struct {
			Name     string `json:"name"`
			Template string `json:"template"`
		} `json:"types"`
		Matches []string `json:"matches"`
	}
	read := func(dir string) string {
		raw, err := os.ReadFile(filepath.Join(dir, "paths.json"))
		if err != nil {
			t.Fatal(err)
		}
		var p paths
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(p)
	}
	for src, line := range map[string]int{head + storage + docs: 2, head + docs + storage: 7} {
		r := fbReportOf(t, src)
		if r.Allows != 2 || r.Translated != 2 || len(r.Issues) != 1 {
			t.Errorf("both services: %+v", r)
		} else if is := r.Issues[0]; is.Line != line || is.Severity != "skipped" || !strings.Contains(is.Message, "firebase.storage") {
			t.Errorf("both services: the report says %+v, want firebase.storage as skipped at line %d", is, line)
		}
		both, _, _ := fbRulesImport(t, src)
		if a, b := read(alone), read(both); a != b {
			t.Errorf("both services: paths.json has %s, want %s", b, a)
		}
		// Whatever is made of it, the rules for files aren't in it.
		policies, err := os.ReadFile(filepath.Join(both, "policies.cedar"))
		if err != nil {
			t.Fatal(err)
		}
		if n, m := strings.Count(string(policies), "permit"), func() int {
			raw, _ := os.ReadFile(filepath.Join(alone, "policies.cedar"))
			return strings.Count(string(raw), "permit")
		}(); n != m {
			t.Errorf("both services: %d policies, want the %d of Firestore's rules", n, m)
		}
	}
}

// Rules that let everybody in go for somebody who isn't signed in too, and a
// storage service whose ruleset isn't one for files doesn't start.
func TestStorageRulesGuestsAndFlag(t *testing.T) {
	id := fbKitRandHex(t, 3)
	// All of these are a no for a visitor on Firebase, translated or not.
	signedIn := []string{"request.auth != null", "null != request.auth", "!(request.auth == null)", "request.auth.uid != 'bob'", "request.auth.token.role != 'admin'", "request.auth.uid != null"}
	var in strings.Builder
	for i, c := range signedIn {
		fmt.Fprintf(&in, "    match /in%d/{f} { allow read, write: if %s; }\n", i, c)
	}
	f := fbRulesServe(t, fbStorage("    match /open/{f} { allow read, create; }\n    match /bin/{f} { allow write; }\n"+in.String()))
	f.seed(id, "open/a", "shut/a", "bin/a")
	f.want("", http.MethodGet, id, "open/a", "", fbRead)
	f.want("", http.MethodPut, id, "open/b", "", fbMade)
	f.wantList("", id, "open", "open/a", "open/b")
	f.want("", http.MethodDelete, id, "open/a", "", fbNo)
	f.want("", http.MethodGet, id, "shut/a", "", fbNo)
	f.want("", http.MethodDelete, id, "bin/a", "", fbOK)
	if f.s3.has(f.physical, id, "bin/a") {
		t.Error("the visitor's delete leaves the file there")
	}
	for i := range signedIn {
		dir := fmt.Sprintf("in%d", i)
		f.seed(id, dir+"/a")
		f.want("", http.MethodGet, id, dir+"/a", "", fbNo)
		f.want("", http.MethodPut, id, dir+"/a", "", fbNo)
		f.want("", http.MethodPut, id, dir+"/new", "", fbNo)
		f.want("", http.MethodDelete, id, dir+"/a", "", fbNo)
		f.wantList("", id, dir)
	}

	docs, _, _ := fbRulesImport(t, "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n    match /notes/{id} { allow get; }\n  }\n}\n")
	nc, _ := testenv.NATS(t)
	for what, dir := range map[string]string{"nothing": filepath.Join(t.TempDir(), "gone"), "Firestore's rules": docs} {
		if _, err := startFbKitServer(t, nc.ConnectedUrl(), "http://127.0.0.1:1", "http://127.0.0.1:1", "phys", "-firebase-ruleset", dir); err == nil {
			t.Errorf("flyerbase-storage starts with a -firebase-ruleset that has %s", what)
		}
	}
}

func TestStorageRulesGuide(t *testing.T) {
	files, err := filepath.Glob("../../docs/*.md")
	if err != nil || len(files) == 0 {
		t.Fatal("no guides", err)
	}
	command := regexp.MustCompile(`(?m)flyerbase rules import\b.*\bstorage\.rules\b`)
	found := false
	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if command.Match(raw) && bytes.Contains(raw, []byte("-firebase-ruleset")) && bytes.Contains(raw, []byte("-imported")) && bytes.Contains(raw, []byte("/b/{bucket}/o")) {
			found = true
		}
		if bytes.Contains(raw, []byte("Storage rules are a separate ruleset")) {
			t.Errorf("%s still says that the import leaves out Storage rules", name)
		}
	}
	if !found {
		t.Error("no guide in docs/ shows `flyerbase rules import … storage.rules`, flyerbase-rules -imported and flyerbase-storage -firebase-ruleset, and says that files are under /b/{bucket}/o")
	}
}
