package main

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 ETag in test store
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// pathPartsEnv has this test's own binary be flyerbase-storage, so that
// nothing has to be built.
const pathPartsEnv = "FLYERBASE_TEST_PATH_PARTS_MAIN"

func init() {
	if os.Getenv(pathPartsEnv) != "" {
		main()
		os.Exit(0)
	}
}

func pathPartsEnviron() []string {
	return append(os.Environ(), pathPartsEnv+"=1", "GORACE=atexit_sleep_ms=0", "S3_ACCESS_KEY_ID=test", "S3_SECRET_ACCESS_KEY=test")
}

func pathPartsRandHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func pathPartsFreeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

type pathPartsObj struct {
	data  []byte
	ctype string
	gen   string
	mod   time.Time
}

type pathPartsS3 struct {
	mu   sync.Mutex
	objs map[string]pathPartsObj
	// late are files that somebody else puts there right after they were
	// looked for, and unclear those that the store says nothing about.
	late, unclear map[string]bool
}

func newPathPartsS3(t *testing.T) (*pathPartsS3, *httptest.Server) {
	t.Helper()
	s := &pathPartsS3{objs: map[string]pathPartsObj{}, late: map[string]bool{}, unclear: map[string]bool{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *pathPartsS3) seed(physical, bucket, name, ctype, gen string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs["/"+physical+"/"+bucket+"/"+name] = pathPartsObj{
		data:  append([]byte(nil), data...),
		ctype: ctype,
		gen:   gen,
		mod:   time.Now().UTC(),
	}
}

func (s *pathPartsS3) has(physical, bucket, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objs["/"+physical+"/"+bucket+"/"+name]
	return ok
}

func (s *pathPartsS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
		unclear := s.unclear[k]
		if s.late[k] {
			delete(s.late, k)
			s.objs[k] = pathPartsObj{data: []byte("late"), ctype: "text/plain", gen: "gen-late", mod: time.Now().UTC()}
			ok = false
		}
		s.mu.Unlock()
		if unclear {
			w.WriteHeader(http.StatusForbidden)
			return
		}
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
		s.objs[k] = pathPartsObj{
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

func pathPartsRulesServer(t *testing.T, schema, policy string) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "01.cedar"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	srv := httptest.NewServer(rules.Handler(rules.New(rs)))
	t.Cleanup(srv.Close)
	return srv
}

type pathPartsRunning struct {
	baseURL string
	cmd     *exec.Cmd
	out     *pathPartsSafeBuf
}

type pathPartsSafeBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *pathPartsSafeBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *pathPartsSafeBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startPathPartsServer(t *testing.T, natsURL, rulesURL, s3URL, physical string, extraArgs ...string) (*pathPartsRunning, error) {
	t.Helper()
	addr := pathPartsFreeAddr(t)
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
	cmd.Env = pathPartsEnviron()
	out := &pathPartsSafeBuf{}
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
				return &pathPartsRunning{baseURL: baseURL, cmd: cmd, out: out}, nil
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	return nil, fmt.Errorf("flyerbase-storage did not become healthy:\n%s", out.String())
}

func pathPartsPayload(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func pathPartsDo(t *testing.T, method, rawURL, payload string, body []byte, headers map[string]string) (int, []byte) {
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

func pathPartsObjectURL(baseURL, bucket, name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return fmt.Sprintf("%s/v1/buckets/%s/objects/%s", baseURL, url.PathEscape(bucket), strings.Join(segs, "/"))
}

const pathPartsFullSchema = `
entity User = {
  roles: Set<String>,
  emailVerified: Bool,
  uid?: String,
  token?: {
    tenantId?: String,
    memberId?: String,
    wantBucket?: String,
  },
};
entity Agent = {
  roles: Set<String>,
  scopes: Set<String>,
  hops: Long,
  revision: String,
  onBehalfOf?: String,
};
entity Workload = {
  roles: Set<String>,
};
entity Guest;
entity Folder in [Folder];
entity StorageObject in [Folder] = {
  path: String,
  owner?: User,
  size: Long,
  contentType: String,
};
type RequestContext = {
  now: datetime,
  hops?: Long,
  onBehalfOf?: String,
  replaces?: Bool,
  listing?: Bool,
  bucket?: String,
  params?: {
    tenantId?: String,
    memberId?: String,
    file?: String,
    rest?: String,
    head?: String,
    tail?: String,
    a?: String,
    b?: String,
    c?: String,
    k1?: String,
    k2?: String,
    m1?: String,
    m2?: String,
    part_1?: String,
    part_2?: String,
  },
};
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [StorageObject],
  context: RequestContext,
};
`

func TestPathPartsDemo(t *testing.T) {
	nc, _ := testenv.NATS(t)
	s3, s3Srv := newPathPartsS3(t)
	physical := "phys-demo"
	s3.seed(physical, "uploads", "tenants/acme/members/m1/invoice.pdf", "application/pdf", "gen-1", []byte("pdf"))
	s3.seed(physical, "other-bucket", "tenants/acme/members/m1/invoice.pdf", "application/pdf", "gen-2", []byte("pdf"))

	policy := `
permit (principal is User, action == Action::"readObject", resource in Folder::"tenants")
when {
  context has bucket && context.bucket == "uploads" &&
  context has params && context.params has tenantId &&
  principal has token && principal.token has tenantId &&
  context.params.tenantId == principal.token.tenantId
};
`
	rulesSrv := pathPartsRulesServer(t, pathPartsFullSchema, policy)
	srv, err := startPathPartsServer(t, nc.ConnectedUrl(), rulesSrv.URL, s3Srv.URL, physical,
		"-paths", "/tenants/{tenantId}/members/{memberId}/{file}")
	if err != nil {
		first := strings.SplitN(strings.TrimSpace(err.Error()), "\n", 3)
		fmt.Printf("start flyerbase-storage -paths ... -> failed: %s\n", strings.Join(first, " | "))
		t.Fatal(err)
	}

	acmeUser := pathPartsPayload(t, map[string]any{"sub": "alice", "claims": map[string]any{"tenantId": "acme"}})
	otherUser := pathPartsPayload(t, map[string]any{"sub": "bob", "claims": map[string]any{"tenantId": "other"}})

	st1, _ := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, "uploads", "tenants/acme/members/m1/invoice.pdf"), acmeUser, nil, nil)
	st2, _ := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, "uploads", "tenants/acme/members/m1/invoice.pdf"), otherUser, nil, nil)
	st3, _ := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, "other-bucket", "tenants/acme/members/m1/invoice.pdf"), acmeUser, nil, nil)

	fmt.Printf("GET uploads/tenants/acme/members/m1/invoice.pdf (tenant=acme)  -> HTTP %d\n", st1)
	fmt.Printf("GET uploads/tenants/acme/members/m1/invoice.pdf (tenant=other) -> HTTP %d\n", st2)
	fmt.Printf("GET other-bucket/tenants/acme/members/m1/invoice.pdf (tenant=acme) -> HTTP %d\n", st3)

	if st1 != http.StatusTemporaryRedirect {
		t.Fatalf("same tenant in allowed bucket: got %d, want 307", st1)
	}
	if st2 != http.StatusForbidden {
		t.Fatalf("other tenant: got %d, want 403", st2)
	}
	if st3 != http.StatusForbidden {
		t.Fatalf("other bucket: got %d, want 403", st3)
	}
}

func TestPathPartsMatchingAndWildcards(t *testing.T) {
	nc, _ := testenv.NATS(t)
	s3, s3Srv := newPathPartsS3(t)
	physical := "phys-" + pathPartsRandHex(t, 4)
	bkt := "bkt-" + pathPartsRandHex(t, 4)
	tID := "ten-" + pathPartsRandHex(t, 3)
	mID := "mem-" + pathPartsRandHex(t, 3)
	fName := "doc-" + pathPartsRandHex(t, 3) + ".pdf"

	// Seed files for every matching case.
	exactPath := fmt.Sprintf("tenants/%s/members/%s/%s", tID, mID, fName)
	tooLongPath := fmt.Sprintf("tenants/%s/members/%s/extra/%s", tID, mID, fName)
	tooShortPath := fmt.Sprintf("tenants/%s/members/%s", tID, mID)
	restMultiPath := "public/dir/sub/file.txt"
	restEmptyPath := "prefix/solo"
	overlapPath := "overlap/val1/val2"
	conflictPath := "pair/one/two"
	agreePath := "pair/same/same"
	nonLetterSeg1 := "t-42_" + pathPartsRandHex(t, 2)
	nonLetterSeg2 := "müller 100% file.pdf"
	nonLetterPath := fmt.Sprintf("nonletter/%s/%s", nonLetterSeg1, nonLetterSeg2)

	for _, p := range []string{
		exactPath, tooLongPath, tooShortPath, restMultiPath, restEmptyPath,
		overlapPath, conflictPath, agreePath, nonLetterPath,
	} {
		s3.seed(physical, bkt, p, "application/octet-stream", "gen-1", []byte("ok"))
	}

	policy := fmt.Sprintf(`
// 1. Exact fit: requires tenantId, memberId, file and bucket.
permit (principal is User, action == Action::"readObject", resource in Folder::"tenants")
when {
  context has bucket && context.bucket == %q &&
  context has params &&
  context.params has tenantId && context.params.tenantId == %q &&
  context.params has memberId && context.params.memberId == %q &&
  context.params has file && context.params.file == %q
};

// 2. {rest=**} captures slashes.
permit (principal is User, action == Action::"readObject", resource in Folder::"public")
when {
  context has params && context.params has rest && context.params.rest == "dir/sub/file.txt"
};

// 3. {tail=**} with nothing left -> empty string and key present.
permit (principal is User, action == Action::"readObject", resource in Folder::"prefix")
when {
  context has params &&
  context.params has head && context.params.head == "solo" &&
  context.params has tail && context.params.tail == ""
};

// 4. Two paths that both fit: all distinct names present.
permit (principal is User, action == Action::"readObject", resource in Folder::"overlap")
when {
  context has params &&
  context.params has k1 && context.params.k1 == "val1" &&
  context.params has k2 && context.params.k2 == "val2" &&
  context.params has m1 && context.params.m1 == "val1" &&
  context.params has m2 && context.params.m2 == "val2"
};

// 5. Conflicting name 'a' left out, while non-conflicting 'b' and 'c' stay.
permit (principal is User, action == Action::"readObject", resource == StorageObject::"pair/one/two")
when {
  context has params &&
  !(context.params has a) &&
  context.params has b && context.params.b == "two" &&
  context.params has c && context.params.c == "one"
};

// 6. Same name with identical value in both matching paths stays present.
permit (principal is User, action == Action::"readObject", resource == StorageObject::"pair/same/same")
when {
  context has params &&
  context.params has a && context.params.a == "same" &&
  context.params has b && context.params.b == "same" &&
  context.params has c && context.params.c == "same"
};

// 7. Non-letter characters in values and underscore/digit parameter names.
permit (principal is User, action == Action::"readObject", resource in Folder::"nonletter")
when {
  context has params &&
  context.params has part_1 && context.params.part_1 == %q &&
  context.params has part_2 && context.params.part_2 == %q
};
`, bkt, tID, mID, fName, nonLetterSeg1, nonLetterSeg2)

	rulesSrv := pathPartsRulesServer(t, pathPartsFullSchema, policy)
	pathsFlag := strings.Join([]string{
		"/tenants/{tenantId}/members/{memberId}/{file}",
		"/public/{rest=**}",
		"/prefix/{head}/{tail=**}",
		"/overlap/{k1}/{k2}",
		"/overlap/{m1}/{m2}",
		"/pair/{a}/{b}",
		"/pair/{c}/{a}",
		"/nonletter/{part_1}/{part_2}",
	}, ",")
	srv, err := startPathPartsServer(t, nc.ConnectedUrl(), rulesSrv.URL, s3Srv.URL, physical, "-paths", pathsFlag)
	if err != nil {
		t.Fatal(err)
	}
	user := pathPartsPayload(t, map[string]any{"sub": "u1"})

	cases := []struct {
		label string
		path  string
		want  int
	}{
		{"exact fit", exactPath, http.StatusTemporaryRedirect},
		{"too long", tooLongPath, http.StatusForbidden},
		{"too short", tooShortPath, http.StatusForbidden},
		{"wildcard with slashes", restMultiPath, http.StatusTemporaryRedirect},
		{"wildcard with nothing left", restEmptyPath, http.StatusTemporaryRedirect},
		{"two fitting paths all names", overlapPath, http.StatusTemporaryRedirect},
		{"conflicting name omitted", conflictPath, http.StatusTemporaryRedirect},
		{"agreeing name preserved", agreePath, http.StatusTemporaryRedirect},
		{"non-letter values and param names", nonLetterPath, http.StatusTemporaryRedirect},
	}
	for _, tc := range cases {
		st, body := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, bkt, tc.path), user, nil, nil)
		if st != tc.want {
			t.Errorf("%s (%s): got HTTP %d, want %d (body=%s)", tc.label, tc.path, st, tc.want, body)
		}
	}
}

func TestPathPartsAllOperations(t *testing.T) {
	nc, _ := testenv.NATS(t)
	s3, s3Srv := newPathPartsS3(t)
	physical := "phys-" + pathPartsRandHex(t, 4)
	goodBkt := "good-" + pathPartsRandHex(t, 4)
	badBkt := "bad-" + pathPartsRandHex(t, 4)
	tenantA := "t-" + pathPartsRandHex(t, 3)
	tenantB := "t-" + pathPartsRandHex(t, 3)

	policy := fmt.Sprintf(`
permit (principal is User, action in [Action::"readObject", Action::"writeObject", Action::"deleteObject"], resource in Folder::"tenants")
when {
  context has bucket && context.bucket == %q &&
  context has params && context.params has tenantId &&
  principal has token && principal.token has tenantId &&
  context.params.tenantId == principal.token.tenantId
};

// Agent acting on behalf of a user: agent half checks onBehalfOf, bucket, and params.tenantId.
permit (principal is Agent, action == Action::"readObject", resource in Folder::"tenants")
when {
  context has bucket && context.bucket == %q &&
  context has params && context.params has tenantId && context.params.tenantId == %q &&
  context has onBehalfOf && context.onBehalfOf == "alice"
};

// Also allow user "alice" (without token, as caller.Decide's user half for an agent) on tenantA.
permit (principal == User::"alice", action == Action::"readObject", resource in Folder::"tenants")
when {
  context has bucket && context.bucket == %q &&
  context has params && context.params has tenantId && context.params.tenantId == %q
};
`, goodBkt, goodBkt, tenantA, goodBkt, tenantA)

	rulesSrv := pathPartsRulesServer(t, pathPartsFullSchema, policy)
	srv, err := startPathPartsServer(t, nc.ConnectedUrl(), rulesSrv.URL, s3Srv.URL, physical,
		"-paths", "/tenants/{tenantId}/{rest=**}")
	if err != nil {
		t.Fatal(err)
	}

	userA := pathPartsPayload(t, map[string]any{"sub": "u-a", "claims": map[string]any{"tenantId": tenantA}})
	userB := pathPartsPayload(t, map[string]any{"sub": "u-b", "claims": map[string]any{"tenantId": tenantB}})

	// 1. Upload (PUT): allowed for matching tenant & bucket, denied for wrong tenant and wrong bucket.
	fileA := fmt.Sprintf("tenants/%s/a.txt", tenantA)
	fileB := fmt.Sprintf("tenants/%s/b.txt", tenantB)
	st, body := pathPartsDo(t, http.MethodPut, pathPartsObjectURL(srv.baseURL, goodBkt, fileA), userA, []byte("hello"), map[string]string{
		"Content-Type":  "text/plain",
		"If-None-Match": "*",
	})
	if st != http.StatusCreated {
		t.Fatalf("upload own tenant: got %d (%s)", st, body)
	}
	if st, _ := pathPartsDo(t, http.MethodPut, pathPartsObjectURL(srv.baseURL, goodBkt, fileB), userA, []byte("no"), map[string]string{"Content-Type": "text/plain"}); st != http.StatusForbidden {
		t.Fatalf("upload other tenant: got %d, want 403", st)
	}
	if st, _ := pathPartsDo(t, http.MethodPut, pathPartsObjectURL(srv.baseURL, badBkt, fileA), userA, []byte("no"), map[string]string{"Content-Type": "text/plain"}); st != http.StatusForbidden {
		t.Fatalf("upload wrong bucket: got %d, want 403", st)
	}
	// Upload fileB as userB so both tenants have files.
	if st, body := pathPartsDo(t, http.MethodPut, pathPartsObjectURL(srv.baseURL, goodBkt, fileB), userB, []byte("world"), map[string]string{"Content-Type": "text/plain"}); st != http.StatusCreated {
		t.Fatalf("upload tenantB: got %d (%s)", st, body)
	}

	// 2. Download (GET 307, ?alt=url, ?download=) and HEAD.
	if st, _ := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, goodBkt, fileA), userA, nil, nil); st != http.StatusTemporaryRedirect {
		t.Fatalf("GET redirect own: got %d, want 307", st)
	}
	if st, _ := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, goodBkt, fileA)+"?alt=url", userA, nil, nil); st != http.StatusOK {
		t.Fatalf("GET alt=url own: got %d, want 200", st)
	}
	if st, _ := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, goodBkt, fileA)+"?download=out.txt", userA, nil, nil); st != http.StatusTemporaryRedirect {
		t.Fatalf("GET download own: got %d, want 307", st)
	}
	if st, _ := pathPartsDo(t, http.MethodHead, pathPartsObjectURL(srv.baseURL, goodBkt, fileA), userA, nil, nil); st != http.StatusTemporaryRedirect {
		t.Fatalf("HEAD own: got %d, want 307", st)
	}
	if st, _ := pathPartsDo(t, http.MethodHead, pathPartsObjectURL(srv.baseURL, goodBkt, fileB), userA, nil, nil); st != http.StatusForbidden {
		t.Fatalf("HEAD other tenant: got %d, want 403", st)
	}

	// 3. Listing: gets params per file; userA sees only tenantA folder, not tenantB; badBkt sees nothing.
	st, listBody := pathPartsDo(t, http.MethodGet, fmt.Sprintf("%s/v1/buckets/%s/objects?folder=tenants", srv.baseURL, goodBkt), userA, nil, nil)
	if st != http.StatusOK {
		t.Fatalf("list tenants: got %d (%s)", st, listBody)
	}
	var listing struct {
		Files   []struct{ Name string } `json:"files"`
		Folders []string                `json:"folders"`
	}
	if err := json.Unmarshal(listBody, &listing); err != nil {
		t.Fatal(err)
	}
	wantFolder := "tenants/" + tenantA
	if !slices.Equal(listing.Folders, []string{wantFolder}) {
		t.Fatalf("list folders for userA: got %v, want [%s]", listing.Folders, wantFolder)
	}
	// Listing in badBkt (seed a file there) must return empty.
	s3.seed(physical, badBkt, fileA, "text/plain", "gen-bad", []byte("x"))
	st, badListBody := pathPartsDo(t, http.MethodGet, fmt.Sprintf("%s/v1/buckets/%s/objects?folder=%s", srv.baseURL, badBkt, url.QueryEscape(wantFolder)), userA, nil, nil)
	if st != http.StatusOK {
		t.Fatalf("list badBkt: got %d (%s)", st, badListBody)
	}
	var badListing struct {
		Files   []struct{ Name string } `json:"files"`
		Folders []string                `json:"folders"`
	}
	if err := json.Unmarshal(badListBody, &badListing); err != nil {
		t.Fatal(err)
	}
	if len(badListing.Files) != 0 || len(badListing.Folders) != 0 {
		t.Fatalf("list badBkt should be empty, got %+v", badListing)
	}

	// 4. Copy: allowed within tenantA; denied across tenants (bad dst or bad src).
	copyA := fmt.Sprintf("tenants/%s/copy.txt", tenantA)
	st, body = pathPartsDo(t, http.MethodPost, pathPartsObjectURL(srv.baseURL, goodBkt, copyA)+"?copyFrom="+url.QueryEscape(fileA), userA, nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("copy within tenantA: got %d (%s)", st, body)
	}
	crossDst := fmt.Sprintf("tenants/%s/stolen.txt", tenantB)
	if st, _ := pathPartsDo(t, http.MethodPost, pathPartsObjectURL(srv.baseURL, goodBkt, crossDst)+"?copyFrom="+url.QueryEscape(fileA), userA, nil, nil); st != http.StatusForbidden {
		t.Fatalf("copy to other tenant: got %d, want 403", st)
	}
	if st, _ := pathPartsDo(t, http.MethodPost, pathPartsObjectURL(srv.baseURL, goodBkt, copyA+"2")+"?copyFrom="+url.QueryEscape(fileB), userA, nil, nil); st != http.StatusForbidden {
		t.Fatalf("copy from other tenant: got %d, want 403", st)
	}

	// 5. Move (rename): allowed within tenantA; denied across tenants.
	movedA := fmt.Sprintf("tenants/%s/moved.txt", tenantA)
	st, body = pathPartsDo(t, http.MethodPost, pathPartsObjectURL(srv.baseURL, goodBkt, movedA)+"?copyFrom="+url.QueryEscape(copyA)+"&move=true", userA, nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("move within tenantA: got %d (%s)", st, body)
	}
	if s3.has(physical, goodBkt, copyA) {
		t.Fatalf("move left source %s behind", copyA)
	}
	if st, _ := pathPartsDo(t, http.MethodPost, pathPartsObjectURL(srv.baseURL, goodBkt, crossDst)+"?copyFrom="+url.QueryEscape(movedA)+"&move=true", userA, nil, nil); st != http.StatusForbidden {
		t.Fatalf("move to other tenant: got %d, want 403", st)
	}

	// 6. Register: allowed for matching tenant & bucket, denied for wrong tenant.
	regA := fmt.Sprintf("tenants/%s/copied-in.txt", tenantA)
	regB := fmt.Sprintf("tenants/%s/copied-in.txt", tenantB)
	s3.seed(physical, goodBkt, regA, "text/plain", "", []byte("raw"))
	s3.seed(physical, goodBkt, regB, "text/plain", "", []byte("raw"))
	if st, body := pathPartsDo(t, http.MethodPost, pathPartsObjectURL(srv.baseURL, goodBkt, regA), userA, nil, nil); st != http.StatusCreated {
		t.Fatalf("register own tenant: got %d (%s)", st, body)
	}
	if st, _ := pathPartsDo(t, http.MethodPost, pathPartsObjectURL(srv.baseURL, goodBkt, regB), userA, nil, nil); st != http.StatusForbidden {
		t.Fatalf("register other tenant: got %d, want 403", st)
	}

	// 7. Delete: allowed for own tenant, denied for other tenant.
	if st, body := pathPartsDo(t, http.MethodDelete, pathPartsObjectURL(srv.baseURL, goodBkt, movedA), userA, nil, nil); st != http.StatusOK {
		t.Fatalf("delete own tenant: got %d (%s)", st, body)
	}
	if st, _ := pathPartsDo(t, http.MethodDelete, pathPartsObjectURL(srv.baseURL, goodBkt, fileB), userA, nil, nil); st != http.StatusForbidden {
		t.Fatalf("delete other tenant: got %d, want 403", st)
	}

	// 8. Somebody acting for another: Agent acting OnBehalfOf "alice".
	agentForAlice := pathPartsPayload(t, map[string]any{"sub": "bot-1", "kind": "agent", "obo": "alice", "hops": 1})
	agentForBob := pathPartsPayload(t, map[string]any{"sub": "bot-1", "kind": "agent", "obo": "bob", "hops": 1})
	if st, body := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, goodBkt, fileA), agentForAlice, nil, nil); st != http.StatusTemporaryRedirect {
		t.Fatalf("agent on behalf of alice (allowed): got %d (%s)", st, body)
	}
	if st, _ := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, goodBkt, fileB), agentForAlice, nil, nil); st != http.StatusForbidden {
		t.Fatalf("agent on behalf of alice on tenantB: got %d, want 403", st)
	}
	if st, _ := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv.baseURL, goodBkt, fileA), agentForBob, nil, nil); st != http.StatusForbidden {
		t.Fatalf("agent on behalf of bob (denied): got %d, want 403", st)
	}
}

func TestPathPartsDefaultsAndBackwardsCompat(t *testing.T) {
	nc, _ := testenv.NATS(t)
	s3, s3Srv := newPathPartsS3(t)
	physical := "phys-" + pathPartsRandHex(t, 4)
	bkt := "bkt-" + pathPartsRandHex(t, 4)
	s3.seed(physical, bkt, "tenants/acme/a.txt", "text/plain", "gen-1", []byte("hi"))
	s3.seed(physical, bkt, "profiles/alice/avatar.png", "image/png", "gen-2", []byte("png"))
	s3.seed(physical, bkt, "profiles/bob/avatar.png", "image/png", "gen-3", []byte("png"))

	// 1. Without -paths: context.params is empty and context.bucket is still passed.
	noPathsPolicy := fmt.Sprintf(`
permit (principal is User, action == Action::"readObject", resource in Folder::"tenants")
when {
  context has bucket && context.bucket == %q &&
  context has params && !(context.params has tenantId)
};
`, bkt)
	rules1 := pathPartsRulesServer(t, pathPartsFullSchema, noPathsPolicy)
	srv1, err := startPathPartsServer(t, nc.ConnectedUrl(), rules1.URL, s3Srv.URL, physical)
	if err != nil {
		t.Fatal(err)
	}
	alice := pathPartsPayload(t, map[string]any{"sub": "alice"})
	if st, body := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv1.baseURL, bkt, "tenants/acme/a.txt"), alice, nil, nil); st != http.StatusTemporaryRedirect {
		t.Fatalf("without -paths: got %d (%s), want 307", st, body)
	}

	// 2. Old ruleset schema without params or bucket + owner & -owner-folders still work with -paths set.
	legacySchema := `
entity User = {
  roles: Set<String>,
  emailVerified: Bool,
};
entity Guest;
entity Folder in [Folder];
entity StorageObject in [Folder] = {
  path: String,
  owner?: User,
  size: Long,
  contentType: String,
};
type RequestContext = {
  now: datetime,
  replaces?: Bool,
  listing?: Bool,
};
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Guest],
  resource: [StorageObject],
  context: RequestContext,
};
`
	legacyPolicy := `
permit (principal is User, action == Action::"readObject", resource in Folder::"profiles")
when { resource has owner && resource.owner == principal };
`
	rules2 := pathPartsRulesServer(t, legacySchema, legacyPolicy)
	srv2, err := startPathPartsServer(t, nc.ConnectedUrl(), rules2.URL, s3Srv.URL, physical,
		"-paths", "/tenants/{tenantId}/{file}",
		"-owner-folders", "users,profiles")
	if err != nil {
		t.Fatal(err)
	}
	if st, body := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv2.baseURL, bkt, "profiles/alice/avatar.png"), alice, nil, nil); st != http.StatusTemporaryRedirect {
		t.Fatalf("legacy schema own profile: got %d (%s), want 307", st, body)
	}
	if st, _ := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(srv2.baseURL, bkt, "profiles/bob/avatar.png"), alice, nil, nil); st != http.StatusForbidden {
		t.Fatalf("legacy schema other profile: got %d, want 403", st)
	}
}

// pathPartsBadPaths are values of -paths that stop a program, each with what
// the message has to name.
func pathPartsBadPaths(t *testing.T) [][2]string {
	t.Helper()
	x := "n" + pathPartsRandHex(t, 3)
	bad := [][2]string{
		{"/tenants/{" + x + "}/members/{" + x + "}", x},
		{"/tenants/{" + x + "}/{" + x + "=**}", x},
		{"/tenants/{" + x + "=**}/file", x},
		{"/{" + x + "=**}/{file}", x},
		{"/" + x + "/**/file", "**"},
		{"/tenants/{" + x + "/file", x},
		{"/tenants/" + x + "}/file", x},
		{"/tenants/a{" + x + "}/file", x},
		{"/tenants/{" + x + "}.pdf", x},
		{"/tenants/{}/" + x, "{}"},
		{"/tenants/{=**}", "{=**}"},
		{"/tenants/{" + x + "=*}", x},
		{"/" + x + "//members/{id}", x},
		{"/" + x + "/{id}/", x},
		{x + "/{id}", x},
		{"/tenants/{bad " + x + "}/file", x},
	}
	// The others of the flag are read as well.
	for i, b := range bad {
		switch i % 3 {
		case 1:
			bad[i][0] = "/good/{id}," + b[0]
		case 2:
			bad[i][0] = "/good/{id}," + b[0] + ",/fine/{rest=**}"
		}
	}
	return append(bad, [2]string{"/good/{id},,/fine/{rest=**}", "path"}, [2]string{"/good/{id},/tenants/{" + x + "}/{" + x + "}", x})
}

func TestPathPartsBadFlags(t *testing.T) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for _, bad := range pathPartsBadPaths(t) {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-trust-payload-header", "-live-roles=false",
				"-nats", "nats://127.0.0.1:1", "-paths", bad[0])
			cmd.Env = pathPartsEnviron()
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() <= 0 {
				t.Errorf("-paths %q: got %v, want the program to stop by itself:\n%s", bad[0], err, out)
			}
			if !strings.Contains(string(out), bad[1]) || strings.Contains(string(out), "not defined: -paths") {
				t.Errorf("-paths %q: the message has to name %q:\n%s", bad[0], bad[1], out)
			}
		})
	}
	wg.Wait()
}

var (
	pathPartsCLIBinOnce sync.Once
	pathPartsCLIBinPath string
	pathPartsCLIBinErr  error
)

func pathPartsCLIBinary(t *testing.T) string {
	t.Helper()
	pathPartsCLIBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fb-cli-pathparts-bin-*")
		if err != nil {
			pathPartsCLIBinErr = err
			return
		}
		bin := filepath.Join(dir, "flyerbase")
		cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", bin, "../flyerbase")
		out, err := cmd.CombinedOutput()
		if err != nil {
			pathPartsCLIBinErr = fmt.Errorf("build flyerbase: %w\n%s", err, out)
			return
		}
		pathPartsCLIBinPath = bin
	})
	if pathPartsCLIBinErr != nil {
		t.Fatal(pathPartsCLIBinErr)
	}
	return pathPartsCLIBinPath
}

func TestPathPartsImportWithRules(t *testing.T) {
	cli := pathPartsCLIBinary(t)
	nc, _ := testenv.NATS(t)
	s3, s3Srv := newPathPartsS3(t)

	physical := "phys-" + pathPartsRandHex(t, 3)
	goodBkt := "bkt-" + pathPartsRandHex(t, 3)
	badBkt := "bad-" + pathPartsRandHex(t, 3)
	goodTenant := "acme-" + pathPartsRandHex(t, 2)
	otherTenant := "other-" + pathPartsRandHex(t, 2)

	s3.seed(physical, goodBkt, fmt.Sprintf("tenants/%s/ok.txt", goodTenant), "text/plain", "", []byte("hello"))
	s3.seed(physical, goodBkt, fmt.Sprintf("tenants/%s/no.txt", otherTenant), "text/plain", "", []byte("hello"))
	s3.seed(physical, badBkt, fmt.Sprintf("tenants/%s/wrongbkt.txt", goodTenant), "text/plain", "", []byte("hello"))

	policy := fmt.Sprintf(`
permit (principal, action == Action::"writeObject", resource in Folder::"tenants")
when {
  context has bucket && context.bucket == %q &&
  context has params && context.params has tenantId &&
  context.params.tenantId == %q
};
`, goodBkt, goodTenant)
	rulesSrv := pathPartsRulesServer(t, pathPartsFullSchema, policy)

	runImport := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		fullArgs := append([]string{
			"storage", "import",
			"-nats", nc.ConnectedUrl(),
			"-s3-endpoint", s3Srv.URL,
			"-s3-bucket", physical,
			"-rules", rulesSrv.URL,
		}, args...)
		cmd := exec.CommandContext(ctx, cli, fullArgs...)
		cmd.Env = append(os.Environ(), "S3_ACCESS_KEY_ID=test", "S3_SECRET_ACCESS_KEY=test")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Matching tenant is registered; other tenant is denied.
	out, err := runImport("-paths", "/tenants/{tenantId}/{rest=**}", goodBkt, "tenants/")
	if err == nil {
		t.Fatalf("expected error because one object was denied, got nil:\n%s", out)
	}
	if !strings.Contains(out, "registered 1, known 0, failed 1") {
		t.Fatalf("import -rules -paths output:\n%s", out)
	}

	// 2. Wrong bucket is denied by context.bucket.
	out, err = runImport("-paths", "/tenants/{tenantId}/{rest=**}", badBkt, "tenants/")
	if err == nil {
		t.Fatalf("expected error for wrong bucket, got nil:\n%s", out)
	}
	if !strings.Contains(out, "registered 0, known 0, failed 1") {
		t.Fatalf("wrong bucket output:\n%s", out)
	}

	// 3. Invalid -paths stops import immediately with a message naming the bad part.
	for _, bad := range pathPartsBadPaths(t) {
		out, err = runImport("-paths", bad[0], goodBkt)
		if err == nil || strings.Contains(out, "registered ") {
			t.Errorf("import with -paths %q: got %v, want it to stop:\n%s", bad[0], err, out)
		} else if !strings.Contains(out, bad[1]) {
			t.Errorf("import with -paths %q: the message has to name %q:\n%s", bad[0], bad[1], out)
		}
	}

	// 4. The rules are asked about each file with the names that it has, and
	// with none where nothing fits or the flag isn't there.
	asked := pathPartsRecorder(t)
	rulesSrv.Config.Handler = asked
	for _, args := range [][]string{{"-paths", "/nothing/{here},/tenants/{tenantId}/{rest=**}"}, nil} {
		bkt := "bkt-" + pathPartsRandHex(t, 3)
		want := map[string]map[string]any{}
		for i := range 5 {
			name, word := fmt.Sprintf("tenants/t%d/%d/a.txt", i, i), fmt.Sprintf("open/w%d", i)
			want[name], want[word] = map[string]any{}, map[string]any{}
			if args != nil {
				want[name] = map[string]any{"tenantId": fmt.Sprintf("t%d", i), "rest": fmt.Sprintf("%d/a.txt", i)}
			}
			s3.seed(physical, bkt, name, "text/plain", "", []byte("hello"))
			s3.seed(physical, bkt, word, "text/plain", "", []byte("hello"))
		}
		asked.take()
		if out, err := runImport(append(args, bkt)...); err != nil {
			t.Fatalf("import %q: %v\n%s", args, err, out)
		}
		for _, q := range asked.take() {
			q.check(t, fmt.Sprintf("import %q", args), bkt, want[q.name], map[string]any{"replaces": false})
			delete(want, q.name)
		}
		if len(want) != 0 {
			t.Errorf("import %q didn't ask about %d of the files", args, len(want))
		}
	}
}

// pathPartsQuestion is what the rules were asked.
type pathPartsQuestion struct {
	action, name, who string
	context           map[string]any
}

// check compares all that the rules get to know beside the file: the bucket,
// the names, and with.
func (q pathPartsQuestion) check(t *testing.T, about, bucket string, params, with map[string]any) {
	t.Helper()
	want := map[string]any{"bucket": bucket, "params": params}
	for k, v := range with {
		want[k] = v
	}
	w, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(q.context)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, w) {
		t.Errorf("%s: the rules were asked by %s about %s of %q with\n%s, want\n%s", about, q.who, q.action, q.name, got, w)
	}
}

// pathPartsAsked is a rules engine that writes down what it is asked, and says
// no to whatever deny names.
type pathPartsAsked struct {
	mu        sync.Mutex
	questions []pathPartsQuestion
	deny      map[string]bool // by the action and the file's name
}

func pathPartsRecorder(t *testing.T) *pathPartsAsked {
	t.Helper()
	return &pathPartsAsked{deny: map[string]bool{}}
}

func (a *pathPartsAsked) take() []pathPartsQuestion {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.questions
	a.questions = nil
	return out
}

func (a *pathPartsAsked) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	type wire struct {
		Subject  rules.Ref
		Action   struct{ Name string }
		Resource rules.Ref
		Context  map[string]any
	}
	var body struct {
		wire
		Evaluations []wire
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	answer := func(q wire) map[string]any {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.questions = append(a.questions, pathPartsQuestion{action: q.Action.Name, name: q.Resource.ID, who: q.Subject.Type, context: q.Context})
		return map[string]any{"decision": !a.deny[q.Action.Name+" "+q.Resource.ID], "context": map[string]any{"id": "d1", "revision": "r1"}}
	}
	var out any
	if strings.HasSuffix(r.URL.Path, "/evaluations") {
		all := []any{}
		for _, q := range body.Evaluations {
			all = append(all, answer(q))
		}
		out = map[string]any{"evaluations": all}
	} else {
		out = answer(body.wire)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func pathPartsAskedServer(t *testing.T, natsURL, s3URL, physical string, extraArgs ...string) (*pathPartsAsked, string) {
	t.Helper()
	asked := pathPartsRecorder(t)
	rulesSrv := httptest.NewServer(asked)
	t.Cleanup(rulesSrv.Close)
	srv, err := startPathPartsServer(t, natsURL, rulesSrv.URL, s3URL, physical, extraArgs...)
	if err != nil {
		t.Fatal(err)
	}
	return asked, srv.baseURL
}

// TestPathPartsNames asks about files under several paths, and wants exactly
// the names that they give.
func TestPathPartsNames(t *testing.T) {
	nc, _ := testenv.NATS(t)
	_, s3Srv := newPathPartsS3(t)
	user := pathPartsPayload(t, map[string]any{"sub": "u1"})
	a, b, c := "a"+pathPartsRandHex(t, 3), "b"+pathPartsRandHex(t, 3), "c"+pathPartsRandHex(t, 3)
	type named struct {
		file string
		want map[string]any
	}
	none := map[string]any{}
	for _, tc := range []struct {
		about string
		args  []string
		files []named
	}{
		{"three paths that fit", []string{"-paths", "/v/{x}/{y}/{z},/v/{y}/{x}/{z},/v/{z}/{y}/{x}"}, []named{
			{"v/" + a + "/" + b + "/" + a, map[string]any{"z": a}},
			{"v/" + a + "/" + b + "/" + c, none},
			{"v/" + a + "/" + a + "/" + b, map[string]any{"y": a}},
			{"v/" + b + "/" + a + "/" + a, none},
			{"v/" + a + "/" + a + "/" + a, map[string]any{"x": a, "y": a, "z": a}},
			{"v/" + a + "/" + b, none},
		}},
		{"a name with a value that comes back", []string{"-paths", "/w/{x}/{o}/{p}/{q},/w/{l}/{x}/{p}/{q},/w/{l}/{o}/{x}/{q},/w/{l}/{o}/{p}/{x}"}, []named{
			{"w/" + a + "/" + b + "/" + a + "/" + b, map[string]any{"l": a, "o": b, "p": a, "q": b}},
			{"w/" + a + "/" + a + "/" + a + "/" + b, map[string]any{"l": a, "o": a, "p": a, "q": b}},
			{"w/" + a + "/" + b + "/" + b + "/" + b, map[string]any{"l": a, "o": b, "p": b, "q": b}},
			{"w/" + a + "/" + b + "/" + c + "/" + a, map[string]any{"l": a, "o": b, "p": c, "q": a}},
			{"w/" + a + "/" + a + "/" + a + "/" + a, map[string]any{"x": a, "l": a, "o": a, "p": a, "q": a}},
		}},
		{"fixed words", []string{"-paths", "/Tenants/{id},/x.y/{dot},/x+y/{plus},/per%20cent/{per},/just/words.txt,/ä ö/{uml},/a/{one}/b/{two},/[ab]*/{glob}"}, []named{
			{"Tenants/" + a, map[string]any{"id": a}},
			{"Tenants/MiXeD" + a, map[string]any{"id": "MiXeD" + a}},
			{"tenants/" + a, none},
			{"TENANTS/" + a, none},
			{"x.y/" + a, map[string]any{"dot": a}},
			{"xzy/" + a, none},
			{"x+y/" + a, map[string]any{"plus": a}},
			{"xxy/" + a, none},
			{"per%20cent/" + a, map[string]any{"per": a}},
			{"per cent/" + a, none},
			{"just/words.txt", none},
			{"ä ö/" + a, map[string]any{"uml": a}},
			{"a/" + a + "/b/" + b, map[string]any{"one": a, "two": b}},
			{"a/" + a + "/c/" + b, none},
			{"a/" + a + "/b", none},
			{"a/b/b/b", map[string]any{"one": "b", "two": "b"}},
			{"abb/" + a, none},
			{"[ab]*/" + a, map[string]any{"glob": a}},
			{"q/a/" + a + "/b/" + b, none},
			{"a/" + a + "/b/" + b + "/x", none},
		}},
		{"all that is left", []string{"-paths", "/public/{rest=**},/r/{who}/{more=**},/r/{more=**}"}, []named{
			{"public", map[string]any{"rest": ""}},
			{"public/" + a, map[string]any{"rest": a}},
			{"public/" + a + "/" + b + "/" + c + ".txt", map[string]any{"rest": a + "/" + b + "/" + c + ".txt"}},
			{"publicx/" + a, none},
			{"x/public/" + a, none},
			{"r", map[string]any{"more": ""}},
			{"r/" + a, map[string]any{"who": a}},
			{"r/" + a + "/" + b, map[string]any{"who": a}},
		}},
		{"a path for every file", []string{"-paths", "/{all=**},/{first}/{second}"}, []named{
			{a, map[string]any{"all": a}},
			{a + "/" + b, map[string]any{"all": a + "/" + b, "first": a, "second": b}},
			{a + "/" + b + "/" + c, map[string]any{"all": a + "/" + b + "/" + c}},
		}},
		{"values that look like something else", []string{"-paths", "/k/{_v1}/{bucket}/{listing}/{Now}"}, []named{
			{"k/{rest}/true/false/null", map[string]any{"_v1": "{rest}", "bucket": "true", "listing": "false", "Now": "null"}},
			{"k/{_v1=**}/**/-1/ x ", map[string]any{"_v1": "{_v1=**}", "bucket": "**", "listing": "-1", "Now": " x "}},
			{`k/"quoted"/ü漢😀/a,b/100%25`, map[string]any{"_v1": `"quoted"`, "bucket": "ü漢😀", "listing": "a,b", "Now": "100%25"}},
			{"k/" + strings.Repeat(a, 20) + "/B/b/" + c, map[string]any{"_v1": strings.Repeat(a, 20), "bucket": "B", "listing": "b", "Now": c}},
		}},
		{"no flag", nil, []named{{"tenants/" + a + "/x", none}, {a, none}}},
		{"an empty flag", []string{"-paths", ""}, []named{{"tenants/" + a + "/x", none}}},
	} {
		asked, base := pathPartsAskedServer(t, nc.ConnectedUrl(), s3Srv.URL, "phys", tc.args...)
		for _, f := range tc.files {
			bkt := "bkt-" + pathPartsRandHex(t, 3)
			st, body := pathPartsDo(t, http.MethodGet, pathPartsObjectURL(base, bkt, f.file), user, nil, nil)
			questions := asked.take()
			if st != http.StatusNotFound || len(questions) == 0 {
				t.Fatalf("%s: get %q, which isn't there: got %d %s and %d questions, want a 404", tc.about, f.file, st, body, len(questions))
			}
			for _, q := range questions {
				if q.name != f.file {
					t.Fatalf("%s: asked about %q instead of %q", tc.about, q.name, f.file)
				}
				q.check(t, tc.about, bkt, f.want, map[string]any{"listing": false})
			}
		}
	}
}

// TestPathPartsInThisProcess runs the program once inside the test, from its
// flags to a signal, so that what it does shows in the tests' coverage.
func TestPathPartsInThisProcess(t *testing.T) {
	nc, _ := testenv.NATS(t)
	_, s3Srv := newPathPartsS3(t)
	asked := pathPartsRecorder(t)
	rulesSrv := httptest.NewServer(asked)
	t.Cleanup(rulesSrv.Close)
	addr, bkt, x, y := pathPartsFreeAddr(t), "bkt-"+pathPartsRandHex(t, 3), "x"+pathPartsRandHex(t, 3), "y"+pathPartsRandHex(t, 3)
	for k, v := range map[string]string{"S3_ACCESS_KEY_ID": "test", "S3_SECRET_ACCESS_KEY": "test", "KUBERNETES_SERVICE_HOST": ""} {
		t.Setenv(k, v)
	}
	args, flags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = args, flags })
	flag.CommandLine = flag.NewFlagSet("flyerbase-storage", flag.ContinueOnError)
	os.Args = []string{"flyerbase-storage", "-addr", addr, "-nats", nc.ConnectedUrl(), "-rules", rulesSrv.URL, "-s3-endpoint", s3Srv.URL,
		"-s3-bucket", "phys", "-trust-payload-header", "-live-roles=false", "-paths", "/p/{a}/{b},/p/{b}/{c},/q/{rest=**}"}
	ended := make(chan error, 1)
	go func() { ended <- run() }()
	for up := false; !up; {
		select {
		case err := <-ended:
			t.Fatalf("the program ended at its start: %v", err)
		case <-t.Context().Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
		if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			_ = conn.Close()
			up = true
		}
	}
	for file, want := range map[string]map[string]any{
		"p/" + x + "/" + y: {"a": x, "c": y},
		"p/" + x + "/" + x: {"a": x, "b": x, "c": x},
		"q/" + x + "/" + y: {"rest": x + "/" + y},
		"o/" + x + "/" + y: {},
	} {
		if st, body := pathPartsDo(t, http.MethodGet, pathPartsObjectURL("http://"+addr, bkt, file), pathPartsPayload(t, map[string]any{"sub": "u1"}), nil, nil); st != http.StatusNotFound {
			t.Errorf("get %q, which isn't there: got %d %s, want 404", file, st, body)
		}
		questions := asked.take()
		if len(questions) == 0 {
			t.Errorf("the rules weren't asked about %q", file)
		}
		for _, q := range questions {
			q.check(t, "in this process", bkt, want, map[string]any{"listing": false})
		}
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the program ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Error("the program doesn't end")
	}
}

// TestPathPartsEveryQuestion does everything that can be done with a file, and
// wants each question to the rules to have its names, its bucket, and what
// the rules got to know before.
func TestPathPartsEveryQuestion(t *testing.T) {
	nc, _ := testenv.NATS(t)
	s3, s3Srv := newPathPartsS3(t)
	physical, bkt := "phys-"+pathPartsRandHex(t, 3), "bkt-"+pathPartsRandHex(t, 3)
	asked, base := pathPartsAskedServer(t, nc.ConnectedUrl(), s3Srv.URL, physical,
		"-paths", "/tenants/{tenantId}/members/{memberId}/{file},/tenants/{tenantId}/{rest=**},/{top}/{one}")
	names := func(file string) map[string]any {
		out, segs := map[string]any{}, strings.Split(file, "/")
		if segs[0] == "tenants" && len(segs) > 1 {
			out["tenantId"], out["rest"] = segs[1], strings.Join(segs[2:], "/")
			if len(segs) == 5 && segs[2] == "members" {
				out["memberId"], out["file"] = segs[3], segs[4]
			}
		}
		if len(segs) == 2 {
			out["top"], out["one"] = segs[0], segs[1]
		}
		return out
	}
	full := func(name string) string { return "/" + physical + "/" + bkt + "/" + name }
	const read, write, remove = "readObject", "writeObject", "deleteObject"

	for _, who := range []string{"User", "Agent"} {
		x := strings.ToLower(who) + pathPartsRandHex(t, 3)
		mine, other, gone := "tenants/"+x+"/members/m1/a.txt", "tenants/"+x+"b/b/c/d/e.txt", "tenants/"+x+"c/members/m2/gone.txt"
		loose, late, unclear, raw := "open/"+x, "tenants/"+x+"d/late.txt", "tenants/"+x+"e/unclear.txt", "tenants/"+x+"f/raw.txt"
		payload := pathPartsPayload(t, map[string]any{"sub": "ann"})
		if who == "Agent" {
			payload = pathPartsPayload(t, map[string]any{"sub": "bot", "kind": "agent", "obo": "ann", "hops": 2, "agent_revision": "bot@1"})
		}
		// step is one request, and which files the rules are asked about for
		// what, with replaces or listing.
		type step struct {
			about, method, file, query string
			body                       string
			headers                    map[string]string
			status                     int
			want                       []string
		}
		object := func(s step) {
			t.Helper()
			u := pathPartsObjectURL(base, bkt, s.file)
			if s.query != "" {
				u += "?" + s.query
			}
			var body []byte
			if s.body != "" {
				body = []byte(s.body)
			}
			asked.take()
			st, out := pathPartsDo(t, s.method, u, payload, body, s.headers)
			if ok := st == s.status || s.status == http.StatusCreated && st == http.StatusOK; !ok {
				t.Fatalf("%s as %s: got %d %s, want %d", s.about, who, st, out, s.status)
			}
			var got []string
			for _, q := range asked.take() {
				with := map[string]any{}
				note := q.action + " " + q.name
				key := map[string]string{read: "listing", write: "replaces"}[q.action]
				if key != "" {
					is, ok := q.context[key].(bool)
					if !ok {
						t.Errorf("%s as %s: %s has no %s: %v", s.about, who, note, key, q.context)
					}
					with[key] = is
					note += fmt.Sprintf(" %s=%v", key, is)
				}
				if q.who == "Agent" {
					with["hops"], with["onBehalfOf"] = 2, "ann"
				}
				q.check(t, s.about, bkt, names(q.name), with)
				got = append(got, q.who+" "+note)
			}
			for _, w := range s.want {
				if !slices.Contains(got, who+" "+w) {
					t.Errorf("%s as %s: the rules were asked\n%q, and not about %q", s.about, who, got, w)
				}
				// An agent that may not do it needs no question about its user.
				if who == "Agent" && st != http.StatusForbidden && !slices.Contains(got, "User "+w) {
					t.Errorf("%s: the rules were asked\n%q, and not about %q for the agent's user", s.about, got, w)
				}
			}
		}
		from := func(name, more string) string { return "copyFrom=" + url.QueryEscape(name) + more }
		text, onlyNew := map[string]string{"Content-Type": "text/plain"}, map[string]string{"If-None-Match": "*"}
		s3.seed(physical, bkt, raw, "text/plain", "", []byte("raw"))
		for _, name := range []string{late, late + "2"} {
			s3.mu.Lock()
			s3.late[full(name)] = true
			s3.mu.Unlock()
		}
		s3.mu.Lock()
		s3.unclear[full(unclear)] = true
		s3.mu.Unlock()
		asked.mu.Lock()
		asked.deny[write+" "+unclear] = true
		asked.mu.Unlock()
		no, yes, one := " replaces=false", " replaces=true", " listing=false"
		for _, s := range []step{
			{"upload", http.MethodPut, mine, "", "hello", text, 201, []string{write + " " + mine + no}},
			{"upload once more", http.MethodPut, mine, "", "hello", text, 201, []string{write + " " + mine + yes}},
			{"upload a new one only", http.MethodPut, mine, "", "hello", onlyNew, 412, []string{write + " " + mine + yes}},
			{"upload where nothing fits but the last", http.MethodPut, loose, "", "hello", text, 201, []string{write + " " + loose + no}},
			{"upload while somebody else does", http.MethodPut, late, "", "hello", text, 201, []string{write + " " + late + no, write + " " + late + yes}},
			{"upload while the store is unclear", http.MethodPut, unclear, "", "hello", onlyNew, 403, []string{write + " " + unclear + no}},
			{"get", http.MethodGet, mine, "", "", nil, 307, []string{read + " " + mine + one}},
			{"get a link", http.MethodGet, mine, "alt=url", "", nil, 200, []string{read + " " + mine + one}},
			{"get with a name", http.MethodGet, mine, "download=x.txt", "", nil, 307, []string{read + " " + mine + one}},
			{"head", http.MethodHead, mine, "", "", nil, 307, []string{read + " " + mine + one}},
			{"get what isn't there", http.MethodGet, gone, "", "", nil, 404, []string{read + " " + gone + one}},
			{"copy", http.MethodPost, other, from(mine, ""), "", nil, 201, []string{read + " " + mine + one, write + " " + other + no}},
			{"copy once more", http.MethodPost, other, from(mine, ""), "", nil, 201, []string{read + " " + mine + one, write + " " + other + yes}},
			{"copy while somebody else uploads", http.MethodPost, late + "2", from(mine, ""), "", nil, 201, []string{read + " " + mine + one, write + " " + late + "2" + no, write + " " + late + "2" + yes}},
			{"copy what isn't there", http.MethodPost, other, from(gone, ""), "", nil, 404, []string{read + " " + gone + one, write + " " + other + yes}},
			{"move what isn't there", http.MethodPost, other, from(gone, "&move=true"), "", nil, 404, []string{read + " " + gone + one, write + " " + other + yes, remove + " " + gone}},
			{"move", http.MethodPost, gone, from(other, "&move=true"), "", nil, 201, []string{read + " " + other + one, write + " " + gone + no, remove + " " + other}},
			{"register", http.MethodPost, raw, "", "", nil, 201, []string{write + " " + raw + no}},
			{"register once more", http.MethodPost, raw, "", "", nil, 201, []string{write + " " + raw + yes}},
			{"register what isn't there", http.MethodPost, other, "", "", nil, 404, []string{write + " " + other + no}},
			{"delete", http.MethodDelete, gone, "", "", nil, 200, []string{remove + " " + gone}},
			{"delete what isn't there", http.MethodDelete, gone, "", "", nil, 404, []string{remove + " " + gone}},
		} {
			object(s)
		}

		// A listing asks about each file by itself, many at a time.
		folder := "tenants/list" + x
		var files []string
		for i := range 40 {
			name := fmt.Sprintf("%s/members/m%d/f%d.txt", folder, i, i)
			if i%2 == 1 {
				name = fmt.Sprintf("%s/f%d.txt", folder, i)
			}
			files = append(files, name)
			s3.seed(physical, bkt, name, "text/plain", "gen-1", []byte("x"))
		}
		asked.take()
		st, out := pathPartsDo(t, http.MethodGet, base+"/v1/buckets/"+bkt+"/objects?folder="+url.QueryEscape(folder), payload, nil, nil)
		if st != http.StatusOK {
			t.Fatalf("list as %s: got %d %s", who, st, out)
		}
		seen := map[string]bool{}
		for _, q := range asked.take() {
			with := map[string]any{"listing": true}
			if q.who == "Agent" {
				with["hops"], with["onBehalfOf"] = 2, "ann"
			}
			q.check(t, "list", bkt, names(q.name), with)
			seen[q.name] = true
		}
		for i, name := range files {
			if i%2 == 1 && !seen[name] {
				t.Errorf("list as %s: %s wasn't asked about", who, name)
			}
		}
	}
}

// TestPathPartsGuide has the guide name the flag and what the rules get.
func TestPathPartsGuide(t *testing.T) {
	guide, err := os.ReadFile("../../docs/storage.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"-paths", "context.params", "context.bucket"} {
		if !strings.Contains(string(guide), word) {
			t.Errorf("docs/storage.md doesn't say what %s is", word)
		}
	}
}
