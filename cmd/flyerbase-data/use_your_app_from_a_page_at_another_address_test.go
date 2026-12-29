package main_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type useYourAppFromAPageAtAnotherAddressBins struct {
	data     string
	realtime string
	storage  string
}

var (
	useYourAppFromAPageAtAnotherAddressBuildOnce sync.Once
	useYourAppFromAPageAtAnotherAddressBuilt     useYourAppFromAPageAtAnotherAddressBins
	useYourAppFromAPageAtAnotherAddressBuildErr  error
	useYourAppFromAPageAtAnotherAddressSweep     io.WriteCloser
)

func useYourAppFromAPageAtAnotherAddressBuildBins(t *testing.T) useYourAppFromAPageAtAnotherAddressBins {
	t.Helper()
	useYourAppFromAPageAtAnotherAddressBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fb-cors-bins-*")
		if err != nil {
			useYourAppFromAPageAtAnotherAddressBuildErr = err
			return
		}
		// The programs are for all tests and take 200 MB. A shell takes them
		// away once this process, which holds its input open, has ended.
		sweep := exec.CommandContext(context.Background(), "sh", "-c", `cat; rm -rf "$0"`, dir)
		if useYourAppFromAPageAtAnotherAddressSweep, err = sweep.StdinPipe(); err == nil {
			err = sweep.Start()
		}
		if err != nil {
			useYourAppFromAPageAtAnotherAddressBuildErr = err
			return
		}
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			useYourAppFromAPageAtAnotherAddressBuildErr = err
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "go", "build", "-ldflags=-s -w", "-o", dir+string(os.PathSeparator),
			"./cmd/flyerbase-data", "./cmd/flyerbase-realtime", "./cmd/flyerbase-storage")
		cmd.Dir = repoRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			useYourAppFromAPageAtAnotherAddressBuildErr = fmt.Errorf("go build services: %w\n%s", err, out)
			return
		}
		useYourAppFromAPageAtAnotherAddressBuilt = useYourAppFromAPageAtAnotherAddressBins{
			data:     filepath.Join(dir, "flyerbase-data"),
			realtime: filepath.Join(dir, "flyerbase-realtime"),
			storage:  filepath.Join(dir, "flyerbase-storage"),
		}
	})
	if useYourAppFromAPageAtAnotherAddressBuildErr != nil {
		t.Fatal(useYourAppFromAPageAtAnotherAddressBuildErr)
	}
	return useYourAppFromAPageAtAnotherAddressBuilt
}

func useYourAppFromAPageAtAnotherAddressWord() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)
	for i := range b {
		b[i] = chars[rand.IntN(len(chars))]
	}
	return string(b)
}

func useYourAppFromAPageAtAnotherAddressFreeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

type useYourAppFromAPageAtAnotherAddressJWKS struct {
	srv    *httptest.Server
	issuer *auth.Issuer
	calls  atomic.Int64
}

func useYourAppFromAPageAtAnotherAddressNewJWKS(t *testing.T) *useYourAppFromAPageAtAnotherAddressJWKS {
	t.Helper()
	keys, err := auth.EphemeralKeys("cors-k1")
	if err != nil {
		t.Fatal(err)
	}
	j := &useYourAppFromAPageAtAnotherAddressJWKS{}
	j.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		j.calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(keys.Public())
	}))
	t.Cleanup(j.srv.Close)
	j.issuer = &auth.Issuer{
		URL:      j.srv.URL,
		Audience: "fb-demo-dev",
		Keys:     keys,
		TTL:      15 * time.Minute,
	}
	return j
}

func (j *useYourAppFromAPageAtAnotherAddressJWKS) token(t *testing.T, sub string) string {
	t.Helper()
	var c auth.Claims
	c.Subject = sub
	c.Kind = "user"
	tok, _, err := j.issuer.Mint(c)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

type useYourAppFromAPageAtAnotherAddressRules struct {
	srv   *httptest.Server
	calls atomic.Int64
}

func useYourAppFromAPageAtAnotherAddressNewRules(t *testing.T) *useYourAppFromAPageAtAnotherAddressRules {
	t.Helper()
	rs, err := rules.LoadDir("../../internal/rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	inner := rules.Handler(rules.New(rs))
	rc := &useYourAppFromAPageAtAnotherAddressRules{}
	rc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc.calls.Add(1)
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(rc.srv.Close)
	return rc
}

type useYourAppFromAPageAtAnotherAddressS3Obj struct {
	body        []byte
	contentType string
}

type useYourAppFromAPageAtAnotherAddressS3 struct {
	srv      *httptest.Server
	calls    atomic.Int64
	mu       sync.Mutex
	objs     map[string]useYourAppFromAPageAtAnotherAddressS3Obj
	failHead bool
}

func useYourAppFromAPageAtAnotherAddressNewS3(t *testing.T, bucket string) *useYourAppFromAPageAtAnotherAddressS3 {
	t.Helper()
	s := &useYourAppFromAPageAtAnotherAddressS3{objs: map[string]useYourAppFromAPageAtAnotherAddressS3Obj{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls.Add(1)
		prefix := "/" + bucket + "/"
		if r.Method == http.MethodGet && (r.URL.Path == "/"+bucket || r.URL.Path == prefix) && r.URL.Query().Get("list-type") == "2" {
			pref := r.URL.Query().Get("prefix")
			after := r.URL.Query().Get("start-after")
			s.mu.Lock()
			var keys []string
			for k := range s.objs {
				if strings.HasPrefix(k, pref) && (after == "" || k > after) {
					keys = append(keys, k)
				}
			}
			s.mu.Unlock()
			slices.Sort(keys)
			type entry struct {
				Key string `xml:"Key"`
			}
			type listResult struct {
				XMLName     xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
				Name        string   `xml:"Name"`
				IsTruncated bool     `xml:"IsTruncated"`
				Contents    []entry  `xml:"Contents"`
			}
			out := listResult{Name: bucket}
			for _, k := range keys {
				out.Contents = append(out.Contents, entry{Key: k})
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_ = xml.NewEncoder(w).Encode(out)
			return
		}
		key, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			s.mu.Lock()
			s.objs[key] = useYourAppFromAPageAtAnotherAddressS3Obj{
				body:        body,
				contentType: r.Header.Get("Content-Type"),
			}
			s.mu.Unlock()
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			s.mu.Lock()
			fh := s.failHead
			obj, exists := s.objs[key]
			s.mu.Unlock()
			if fh {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", obj.contentType)
			w.Header().Set("Content-Length", strconv.Itoa(len(obj.body)))
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			s.mu.Lock()
			obj, exists := s.objs[key]
			s.mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", obj.contentType)
			w.Header().Set("Content-Length", strconv.Itoa(len(obj.body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(obj.body)
		case http.MethodDelete:
			s.mu.Lock()
			delete(s.objs, key)
			s.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *useYourAppFromAPageAtAnotherAddressS3) setFailHead(v bool) {
	s.mu.Lock()
	s.failHead = v
	s.mu.Unlock()
}

type useYourAppFromAPageAtAnotherAddressProc struct {
	name    string
	url     string
	cmd     *exec.Cmd
	out     *bytes.Buffer
	done    chan struct{}
	exitErr error
}

func useYourAppFromAPageAtAnotherAddressStart(t *testing.T, name, bin string, args, extraEnv []string) (*useYourAppFromAPageAtAnotherAddressProc, error) {
	t.Helper()
	addr := useYourAppFromAPageAtAnotherAddressFreeAddr(t)
	fullArgs := append([]string{"-addr", addr}, args...)
	cmd := exec.Command(bin, fullArgs...)
	cmd.Env = append(os.Environ(), extraEnv...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	p := &useYourAppFromAPageAtAnotherAddressProc{
		name: name,
		url:  "http://" + addr,
		cmd:  cmd,
		out:  &out,
		done: make(chan struct{}),
	}
	go func() {
		p.exitErr = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
			return
		default:
		}
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-p.done
		}
	})
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-p.done:
			return p, fmt.Errorf("%s exited early (%w): %s", name, p.exitErr, strings.TrimSpace(out.String()))
		default:
		}
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, p.url+"/healthz", nil)
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return p, nil
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	return p, fmt.Errorf("%s not ready within 15s: %s", name, strings.TrimSpace(out.String()))
}

type useYourAppFromAPageAtAnotherAddressStack struct {
	data     *useYourAppFromAPageAtAnotherAddressProc
	realtime *useYourAppFromAPageAtAnotherAddressProc
	storage  *useYourAppFromAPageAtAnotherAddressProc
	jwks     *useYourAppFromAPageAtAnotherAddressJWKS
	rules    *useYourAppFromAPageAtAnotherAddressRules
	s3       *useYourAppFromAPageAtAnotherAddressS3
	client   *http.Client
}

func useYourAppFromAPageAtAnotherAddressStartStack(t *testing.T, corsOrigins string, wsOrigins string) (*useYourAppFromAPageAtAnotherAddressStack, error) {
	t.Helper()
	return useYourAppFromAPageAtAnotherAddressStartStackOn(t, corsOrigins, wsOrigins, "")
}

// useYourAppFromAPageAtAnotherAddressStartStackOn starts the three services, the realtime one on the given
// Postgres, or on none that answers if that is empty.
func useYourAppFromAPageAtAnotherAddressStartStackOn(t *testing.T, corsOrigins, wsOrigins, pg string) (*useYourAppFromAPageAtAnotherAddressStack, error) {
	t.Helper()
	bins := useYourAppFromAPageAtAnotherAddressBuildBins(t)
	nc, _ := testenv.NATS(t)
	if pg == "" {
		pg = "postgres://nobody@127.0.0.1:1/none?connect_timeout=1"
	}
	natsURL := nc.ConnectedUrl()
	jwks := useYourAppFromAPageAtAnotherAddressNewJWKS(t)
	rulesSrv := useYourAppFromAPageAtAnotherAddressNewRules(t)
	s3Srv := useYourAppFromAPageAtAnotherAddressNewS3(t, "fb-demo-dev")

	common := []string{
		"-nats", natsURL,
		"-rules", rulesSrv.srv.URL,
		"-issuer", jwks.srv.URL,
		"-live-roles=false",
	}
	if corsOrigins != "" {
		common = append(common, "-cors-origins", corsOrigins)
	}

	dataArgs := append(slices.Clone(common),
		"-pg", "postgres://nobody@127.0.0.1:1/none?connect_timeout=1",
		"-hibernate",
		"-types", "posts=Post",
		"-realtime",
	)
	if wsOrigins != "" {
		dataArgs = append(dataArgs, "-ws-origins", wsOrigins)
	}
	dataProc, err := useYourAppFromAPageAtAnotherAddressStart(t, "flyerbase-data", bins.data, dataArgs, nil)
	if err != nil {
		return nil, err
	}

	rtArgs := append(slices.Clone(common),
		"-pg", pg,
		"-types", "posts=Post",
	)
	if wsOrigins != "" {
		rtArgs = append(rtArgs, "-ws-origins", wsOrigins)
	}
	rtProc, err := useYourAppFromAPageAtAnotherAddressStart(t, "flyerbase-realtime", bins.realtime, rtArgs, nil)
	if err != nil {
		return nil, err
	}

	stArgs := append(slices.Clone(common),
		"-s3-endpoint", s3Srv.srv.URL,
	)
	stProc, err := useYourAppFromAPageAtAnotherAddressStart(t, "flyerbase-storage", bins.storage, stArgs, []string{
		"S3_ACCESS_KEY_ID=test-ak",
		"S3_SECRET_ACCESS_KEY=test-sk",
	})
	if err != nil {
		return nil, err
	}

	return &useYourAppFromAPageAtAnotherAddressStack{
		data:     dataProc,
		realtime: rtProc,
		storage:  stProc,
		jwks:     jwks,
		rules:    rulesSrv,
		s3:       s3Srv,
		client: &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func useYourAppFromAPageAtAnotherAddressDo(t *testing.T, client *http.Client, method, rawURL string, headers map[string]string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, got
}

func useYourAppFromAPageAtAnotherAddressHeaderTokens(h http.Header, key string) []string {
	var out []string
	for _, v := range h.Values(key) {
		for part := range strings.SplitSeq(v, ",") {
			if tok := strings.ToLower(strings.TrimSpace(part)); tok != "" {
				out = append(out, tok)
			}
		}
	}
	return out
}

func useYourAppFromAPageAtAnotherAddressHasToken(h http.Header, key, want string) bool {
	return slices.Contains(useYourAppFromAPageAtAnotherAddressHeaderTokens(h, key), strings.ToLower(want))
}

func useYourAppFromAPageAtAnotherAddressCheckAllowed(t *testing.T, label string, h http.Header, wantOrigin string, wantExposed []string) {
	t.Helper()
	if got := h.Get("Access-Control-Allow-Origin"); got != wantOrigin {
		t.Errorf("%s: Access-Control-Allow-Origin = %q, want %q", label, got, wantOrigin)
	}
	if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Vary", "Origin") {
		t.Errorf("%s: Vary = %q, want token Origin", label, h.Values("Vary"))
	}
	if got := h.Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("%s: unexpected Access-Control-Allow-Credentials = %q", label, got)
	}
	for _, exp := range wantExposed {
		if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Access-Control-Expose-Headers", exp) {
			t.Errorf("%s: Access-Control-Expose-Headers = %q, missing %q", label, h.Values("Access-Control-Expose-Headers"), exp)
		}
	}
}

func useYourAppFromAPageAtAnotherAddressCheckBlocked(t *testing.T, label string, h http.Header, requireVary bool) {
	t.Helper()
	for _, forbidden := range []string{
		"Access-Control-Allow-Origin",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers",
		"Access-Control-Expose-Headers",
		"Access-Control-Allow-Credentials",
	} {
		if got := h.Get(forbidden); got != "" {
			t.Errorf("%s: unexpected %s = %q", label, forbidden, got)
		}
	}
	if requireVary && !useYourAppFromAPageAtAnotherAddressHasToken(h, "Vary", "Origin") {
		t.Errorf("%s: Vary = %q, want token Origin on every answer", label, h.Values("Vary"))
	}
	if !requireVary && useYourAppFromAPageAtAnotherAddressHasToken(h, "Vary", "Origin") {
		t.Errorf("%s: unexpected Vary: Origin without -cors-origins (%q)", label, h.Values("Vary"))
	}
}

// TestUseYourAppFromAPageAtAnotherAddressDemo prints what a browser sees across
// flyerbase-data, flyerbase-realtime, and flyerbase-storage when -cors-origins
// is configured.
func TestUseYourAppFromAPageAtAnotherAddressDemo(t *testing.T) {
	const allowed = "https://app.example.com"
	const evil = "https://app.example.com.evil.example"

	stack, err := useYourAppFromAPageAtAnotherAddressStartStack(t, allowed+",http://localhost:5173", "")
	if err != nil {
		firstLine, _, _ := strings.Cut(err.Error(), "\n")
		fmt.Printf("start with -cors-origins failed: %s\n", firstLine)
		t.Fatalf("services failed to start with -cors-origins: %v", err)
	}
	alice := stack.jwks.token(t, "alice")

	stDataOpt, hDataOpt, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions,
		stack.data.url+"/v1/documents/posts/demo1", map[string]string{
			"Origin":                         allowed,
			"Access-Control-Request-Method":  "PUT",
			"Access-Control-Request-Headers": "Authorization, Content-Type, If-Match, Idempotency-Key",
		}, nil)
	fmt.Printf("data OPTIONS (no token): status=%d allow-origin=%q methods=%q vary=%q\n",
		stDataOpt, hDataOpt.Get("Access-Control-Allow-Origin"), hDataOpt.Get("Access-Control-Allow-Methods"), strings.Join(hDataOpt.Values("Vary"), ", "))

	stDataPost, hDataPost, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPost,
		stack.data.url+"/v1/documents/posts/demo1", map[string]string{
			"Origin":        allowed,
			"Authorization": "Bearer " + alice,
			"Content-Type":  "application/json",
		}, []byte(`{"owner":"alice","visibility":"private","published":false,"readers":[],"title":"hello"}`))
	fmt.Printf("data POST (allowed): status=%d allow-origin=%q expose=%q etag=%q vary=%q\n",
		stDataPost, hDataPost.Get("Access-Control-Allow-Origin"), hDataPost.Get("Access-Control-Expose-Headers"), hDataPost.Get("ETag"), strings.Join(hDataPost.Values("Vary"), ", "))

	stDataEvil, hDataEvil, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet,
		stack.data.url+"/healthz", map[string]string{"Origin": evil}, nil)
	fmt.Printf("data GET (look-alike): status=%d allow-origin=%q vary=%q\n",
		stDataEvil, hDataEvil.Get("Access-Control-Allow-Origin"), strings.Join(hDataEvil.Values("Vary"), ", "))

	stRtOpt, hRtOpt, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions,
		stack.realtime.url+"/v1/listen?doc=posts/demo1", map[string]string{
			"Origin":                         allowed,
			"Access-Control-Request-Method":  "GET",
			"Access-Control-Request-Headers": "Authorization, Last-Event-ID",
		}, nil)
	fmt.Printf("realtime OPTIONS (no token): status=%d allow-origin=%q methods=%q vary=%q\n",
		stRtOpt, hRtOpt.Get("Access-Control-Allow-Origin"), hRtOpt.Get("Access-Control-Allow-Methods"), strings.Join(hRtOpt.Values("Vary"), ", "))

	stStOpt, hStOpt, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions,
		stack.storage.url+"/v1/buckets/uploads/objects/users/alice/demo.png", map[string]string{
			"Origin":                         allowed,
			"Access-Control-Request-Method":  "PUT",
			"Access-Control-Request-Headers": "Authorization, Content-Type",
		}, nil)
	fmt.Printf("storage OPTIONS (no token): status=%d allow-origin=%q methods=%q vary=%q\n",
		stStOpt, hStOpt.Get("Access-Control-Allow-Origin"), hStOpt.Get("Access-Control-Allow-Methods"), strings.Join(hStOpt.Values("Vary"), ", "))

	stStPut, hStPut, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPut,
		stack.storage.url+"/v1/buckets/uploads/objects/users/alice/demo.png", map[string]string{
			"Origin":        allowed,
			"Authorization": "Bearer " + alice,
			"Content-Type":  "image/png",
		}, []byte("png-bytes"))
	fmt.Printf("storage PUT (allowed): status=%d allow-origin=%q vary=%q\n",
		stStPut, hStPut.Get("Access-Control-Allow-Origin"), strings.Join(hStPut.Values("Vary"), ", "))

	if stDataOpt != http.StatusNoContent && stDataOpt != http.StatusOK {
		t.Fatalf("data OPTIONS status = %d, want 204 or 200", stDataOpt)
	}
	if stDataPost != http.StatusCreated {
		t.Fatalf("data POST status = %d, want 201", stDataPost)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "demo data POST", hDataPost, allowed, []string{"ETag", "Retry-After"})
	useYourAppFromAPageAtAnotherAddressCheckBlocked(t, "demo data evil", hDataEvil, true)
	if stRtOpt != http.StatusNoContent && stRtOpt != http.StatusOK {
		t.Fatalf("realtime OPTIONS status = %d, want 204 or 200", stRtOpt)
	}
	if stStOpt != http.StatusNoContent && stStOpt != http.StatusOK {
		t.Fatalf("storage OPTIONS status = %d, want 204 or 200", stStOpt)
	}
	if stStPut != http.StatusCreated {
		t.Fatalf("storage PUT status = %d, want 201", stStPut)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "demo storage PUT", hStPut, allowed, []string{"ETag", "Retry-After"})
}

// TestUseYourAppFromAPageAtAnotherAddressAllServicesSDKFlows verifies that all
// three services answer real web-SDK operations from every configured origin
// with exact Access-Control-Allow-Origin, exposed ETag and Retry-After headers,
// Vary: Origin, and no credentials header.
func TestUseYourAppFromAPageAtAnotherAddressAllServicesSDKFlows(t *testing.T) {
	w := useYourAppFromAPageAtAnotherAddressWord()
	origin1 := "https://app-" + w + ".example"
	origin2 := fmt.Sprintf("http://localhost:%d", 5100+rand.IntN(400))
	origin3 := "https://portal-" + w + ".example:8443"
	// Include spaces around commas to check trimming.
	flagVal := origin1 + " , " + origin2 + ", " + origin3

	stack, err := useYourAppFromAPageAtAnotherAddressStartStack(t, flagVal, "")
	if err != nil {
		t.Fatal(err)
	}
	alice := stack.jwks.token(t, "alice")
	expose := []string{"ETag", "Retry-After"}

	// Data API: create, set (with If-Match), update, batch, delete, hibernated GET (503 + Retry-After), and embedded realtime.
	docPath := "/v1/documents/posts/p-" + w
	st, h, raw := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPost, stack.data.url+docPath, map[string]string{
		"Origin":          origin1,
		"Authorization":   "Bearer " + alice,
		"Content-Type":    "application/json",
		"Idempotency-Key": "k1-" + w,
	}, []byte(`{"owner":"alice","visibility":"private","published":false,"readers":[],"title":"first"}`))
	if st != http.StatusCreated {
		t.Fatalf("data POST: %d %s", st, raw)
	}
	etag1 := h.Get("ETag")
	if etag1 == "" {
		t.Fatalf("data POST missing ETag header")
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data POST", h, origin1, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPut, stack.data.url+docPath, map[string]string{
		"Origin":        origin2,
		"Authorization": "Bearer " + alice,
		"Content-Type":  "application/json",
		"If-Match":      etag1,
	}, []byte(`{"owner":"alice","visibility":"private","published":false,"readers":[],"title":"second"}`))
	if st != http.StatusOK || h.Get("ETag") == "" {
		t.Fatalf("data PUT: %d etag=%q %s", st, h.Get("ETag"), raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data PUT", h, origin2, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPatch, stack.data.url+docPath+"?updateMask=title", map[string]string{
		"Origin":        origin3,
		"Authorization": "Bearer " + alice,
		"Content-Type":  "application/json",
	}, []byte(`{"title":"third"}`))
	if st != http.StatusOK {
		t.Fatalf("data PATCH: %d %s", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data PATCH", h, origin3, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPost, stack.data.url+"/v1/batch", map[string]string{
		"Origin":        origin1,
		"Authorization": "Bearer " + alice,
		"Content-Type":  "application/json",
	}, []byte(`{"writes":[{"op":"set","path":"posts/b-`+w+`","data":{"owner":"alice","visibility":"private","published":false,"readers":[],"title":"batch"}}]}`))
	if st != http.StatusOK {
		t.Fatalf("data batch: %d %s", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data batch", h, origin1, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodDelete, stack.data.url+docPath, map[string]string{
		"Origin":        origin2,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusOK {
		t.Fatalf("data DELETE: %d %s", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data DELETE", h, origin2, expose)

	// Embedded realtime preflight on flyerbase-data -realtime.
	st, h, _ = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions, stack.data.url+"/v1/listen?doc=posts/p-"+w, map[string]string{
		"Origin":                         origin2,
		"Access-Control-Request-Method":  "GET",
		"Access-Control-Request-Headers": "Authorization, Last-Event-ID",
	}, nil)
	if st != http.StatusNoContent && st != http.StatusOK {
		t.Fatalf("data embedded realtime OPTIONS: %d", st)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data embedded realtime OPTIONS", h, origin2, nil)

	// Standalone realtime service: GET /v1/listen (returns 503 with Retry-After when projection is down) and /healthz.
	for _, orig := range []string{origin1, origin2, origin3} {
		st, h, _ = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.realtime.url+"/v1/listen?doc=posts/p-"+w, map[string]string{
			"Origin":        orig,
			"Authorization": "Bearer " + alice,
			"Last-Event-ID": "1",
		}, nil)
		if st != http.StatusServiceUnavailable || h.Get("Retry-After") == "" {
			t.Fatalf("realtime GET /v1/listen (%s): status=%d Retry-After=%q, want 503 with Retry-After", orig, st, h.Get("Retry-After"))
		}
		useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "realtime listen "+orig, h, orig, expose)
	}

	// Storage API: upload (PUT), list (GET ?folder=), link JSON (GET ?alt=url), redirect (GET), delete (DELETE).
	objPath := "/v1/buckets/uploads/objects/users/alice/img-" + w + ".png"
	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPut, stack.storage.url+objPath, map[string]string{
		"Origin":        origin1,
		"Authorization": "Bearer " + alice,
		"Content-Type":  "image/png",
	}, []byte("png-data-"+w))
	if st != http.StatusCreated {
		t.Fatalf("storage PUT: %d %s", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage PUT", h, origin1, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.storage.url+"/v1/buckets/uploads/objects?folder=users/alice", map[string]string{
		"Origin":        origin2,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusOK || !strings.Contains(string(raw), "img-"+w+".png") {
		t.Fatalf("storage list: %d %s", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage list", h, origin2, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.storage.url+objPath+"?alt=url", map[string]string{
		"Origin":        origin3,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusOK || !strings.Contains(string(raw), `"url"`) {
		t.Fatalf("storage alt=url: %d %s", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage alt=url", h, origin3, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.storage.url+objPath, map[string]string{
		"Origin":        origin1,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusTemporaryRedirect || h.Get("Location") == "" {
		t.Fatalf("storage redirect: %d loc=%q %s", st, h.Get("Location"), raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage redirect", h, origin1, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodDelete, stack.storage.url+objPath, map[string]string{
		"Origin":        origin2,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusOK {
		t.Fatalf("storage DELETE: %d %s", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage DELETE", h, origin2, expose)
}

// TestUseYourAppFromAPageAtAnotherAddressPreflightNoTokenOrBackend verifies
// that browser OPTIONS preflights succeed without a token on all three
// services, advertise the service's methods and headers, never call the rules
// engine or object store, and leave real requests enforcing auth and rules.
func TestUseYourAppFromAPageAtAnotherAddressPreflightNoTokenOrBackend(t *testing.T) {
	w := useYourAppFromAPageAtAnotherAddressWord()
	allowed := "https://spa-" + w + ".example"
	stack, err := useYourAppFromAPageAtAnotherAddressStartStack(t, allowed, "")
	if err != nil {
		t.Fatal(err)
	}

	// Reset counters before preflights.
	rulesBefore := stack.rules.calls.Load()
	s3Before := stack.s3.calls.Load()
	jwksBefore := stack.jwks.calls.Load()

	// Data API preflight (no Authorization header).
	for _, reqMethod := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		st, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions, stack.data.url+"/v1/documents/posts/p-"+w, map[string]string{
			"Origin":                         allowed,
			"Access-Control-Request-Method":  reqMethod,
			"Access-Control-Request-Headers": "Authorization, Content-Type, If-Match, Idempotency-Key",
		}, nil)
		if st != http.StatusNoContent && st != http.StatusOK {
			t.Fatalf("data OPTIONS (%s): status = %d, want 204 or 200", reqMethod, st)
		}
		useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data OPTIONS "+reqMethod, h, allowed, nil)
		for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
			if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Access-Control-Allow-Methods", m) {
				t.Errorf("data OPTIONS (%s): Access-Control-Allow-Methods = %q, missing %s", reqMethod, h.Values("Access-Control-Allow-Methods"), m)
			}
		}
		for _, hdr := range []string{"Authorization", "Content-Type", "If-Match", "Idempotency-Key"} {
			if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Access-Control-Allow-Headers", hdr) {
				t.Errorf("data OPTIONS (%s): Access-Control-Allow-Headers = %q, missing %s", reqMethod, h.Values("Access-Control-Allow-Headers"), hdr)
			}
		}
	}

	// Realtime preflight (no Authorization header).
	st, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions, stack.realtime.url+"/v1/listen?doc=posts/p-"+w, map[string]string{
		"Origin":                         allowed,
		"Access-Control-Request-Method":  "GET",
		"Access-Control-Request-Headers": "Authorization, Last-Event-ID",
	}, nil)
	if st != http.StatusNoContent && st != http.StatusOK {
		t.Fatalf("realtime OPTIONS: status = %d, want 204 or 200", st)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "realtime OPTIONS", h, allowed, nil)
	if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Access-Control-Allow-Methods", "GET") {
		t.Errorf("realtime OPTIONS: Access-Control-Allow-Methods = %q, missing GET", h.Values("Access-Control-Allow-Methods"))
	}
	for _, hdr := range []string{"Authorization", "Last-Event-ID"} {
		if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Access-Control-Allow-Headers", hdr) {
			t.Errorf("realtime OPTIONS: Access-Control-Allow-Headers = %q, missing %s", h.Values("Access-Control-Allow-Headers"), hdr)
		}
	}

	// Storage API preflight (no Authorization header).
	for _, reqMethod := range []string{"GET", "PUT", "POST", "DELETE"} {
		st, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions, stack.storage.url+"/v1/buckets/uploads/objects/users/alice/f.png", map[string]string{
			"Origin":                         allowed,
			"Access-Control-Request-Method":  reqMethod,
			"Access-Control-Request-Headers": "Authorization, Content-Type",
		}, nil)
		if st != http.StatusNoContent && st != http.StatusOK {
			t.Fatalf("storage OPTIONS (%s): status = %d, want 204 or 200", reqMethod, st)
		}
		useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage OPTIONS "+reqMethod, h, allowed, nil)
		for _, m := range []string{"GET", "PUT", "POST", "DELETE"} {
			if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Access-Control-Allow-Methods", m) {
				t.Errorf("storage OPTIONS (%s): Access-Control-Allow-Methods = %q, missing %s", reqMethod, h.Values("Access-Control-Allow-Methods"), m)
			}
		}
		for _, hdr := range []string{"Authorization", "Content-Type"} {
			if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Access-Control-Allow-Headers", hdr) {
				t.Errorf("storage OPTIONS (%s): Access-Control-Allow-Headers = %q, missing %s", reqMethod, h.Values("Access-Control-Allow-Headers"), hdr)
			}
		}
	}

	// Additional endpoints (query, batch, storage list) must also answer preflight without a token.
	for _, ep := range []struct {
		label, url, method string
	}{
		{"data query", stack.data.url + "/v1/query", "POST"},
		{"data batch", stack.data.url + "/v1/batch", "POST"},
		{"storage list", stack.storage.url + "/v1/buckets/uploads/objects?folder=users/alice", "GET"},
	} {
		st, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions, ep.url, map[string]string{
			"Origin":                         allowed,
			"Access-Control-Request-Method":  ep.method,
			"Access-Control-Request-Headers": "Authorization, Content-Type",
		}, nil)
		if st != http.StatusNoContent && st != http.StatusOK {
			t.Fatalf("%s OPTIONS: status = %d, want 204 or 200", ep.label, st)
		}
		useYourAppFromAPageAtAnotherAddressCheckAllowed(t, ep.label+" OPTIONS", h, allowed, nil)
	}

	// Preflights must never touch rules, S3 store, or JWKS.
	if got := stack.rules.calls.Load() - rulesBefore; got != 0 {
		t.Errorf("OPTIONS preflights reached rules engine %d times, want 0", got)
	}
	if got := stack.s3.calls.Load() - s3Before; got != 0 {
		t.Errorf("OPTIONS preflights reached object store %d times, want 0", got)
	}
	if got := stack.jwks.calls.Load() - jwksBefore; got != 0 {
		t.Errorf("OPTIONS preflights triggered JWKS fetch %d times, want 0", got)
	}

	// Real non-OPTIONS requests still enforce auth and rules (unlike OPTIONS preflight).
	bob := stack.jwks.token(t, "bob")
	st, h, _ = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPost, stack.data.url+"/v1/documents/posts/no-tok-"+w, map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + bob,
		"Content-Type":  "application/json",
	}, []byte(`{"owner":"alice","visibility":"private","published":false,"readers":[],"title":"nope"}`))
	if st != http.StatusForbidden {
		t.Errorf("unauthorized data POST status = %d, want 403", st)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "unauth data POST 403", h, allowed, []string{"ETag", "Retry-After"})

	st, h, _ = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPost, stack.data.url+"/v1/documents/posts/bad-tok-"+w, map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer invalid-token",
		"Content-Type":  "application/json",
	}, []byte(`{"owner":"alice","visibility":"private","published":false,"readers":[],"title":"nope"}`))
	if st != http.StatusUnauthorized {
		t.Errorf("invalid-token data POST status = %d, want 401", st)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "invalid-token data POST 401", h, allowed, []string{"ETag", "Retry-After"})

	st, h, _ = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPut, stack.storage.url+"/v1/buckets/uploads/objects/users/alice/no-tok.png", map[string]string{
		"Origin":       allowed,
		"Content-Type": "image/png",
	}, []byte("x"))
	if st != http.StatusForbidden {
		t.Errorf("unauthenticated storage PUT status = %d, want 403", st)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "unauth storage PUT 403", h, allowed, []string{"ETag", "Retry-After"})
}

// TestUseYourAppFromAPageAtAnotherAddressErrorsAndRefusalsReadable verifies
// that 400, 401, 403, 404, 500, and 503 answers on all three services carry
// CORS headers and expose ETag and Retry-After so browser code can read them.
func TestUseYourAppFromAPageAtAnotherAddressErrorsAndRefusalsReadable(t *testing.T) {
	w := useYourAppFromAPageAtAnotherAddressWord()
	allowed := "https://err-" + w + ".example"
	stack, err := useYourAppFromAPageAtAnotherAddressStartStack(t, allowed, "")
	if err != nil {
		t.Fatal(err)
	}
	alice := stack.jwks.token(t, "alice")
	bob := stack.jwks.token(t, "bob")
	expose := []string{"ETag", "Retry-After"}

	// Data API: 401 invalid token, 403 rules denial, 400 bad JSON, 503 Retry-After.
	st, h, raw := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPost, stack.data.url+"/v1/documents/posts/e1-"+w, map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer not-a-valid-jwt",
		"Content-Type":  "application/json",
	}, []byte(`{"owner":"alice","visibility":"private","published":false,"readers":[]}`))
	if st != http.StatusUnauthorized || len(raw) == 0 {
		t.Errorf("data 401: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data 401", h, allowed, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPost, stack.data.url+"/v1/documents/posts/e2-"+w, map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + bob,
		"Content-Type":  "application/json",
	}, []byte(`{"owner":"alice","visibility":"private","published":false,"readers":[]}`))
	if st != http.StatusForbidden || len(raw) == 0 {
		t.Errorf("data 403: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data 403", h, allowed, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodPost, stack.data.url+"/v1/documents/posts/e3-"+w, map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + alice,
		"Content-Type":  "application/json",
	}, []byte(`{not-json`))
	if st != http.StatusBadRequest || len(raw) == 0 {
		t.Errorf("data 400: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data 400", h, allowed, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.data.url+"/v1/documents/posts/e1-"+w, map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusServiceUnavailable || h.Get("Retry-After") == "" {
		t.Errorf("data 503: status=%d Retry-After=%q body=%q", st, h.Get("Retry-After"), raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "data 503", h, allowed, expose)

	// Realtime: 401 invalid token, 400 bad query, 503 Retry-After.
	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.realtime.url+"/v1/listen?doc=posts/p1", map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer not-a-valid-jwt",
	}, nil)
	if st != http.StatusUnauthorized || len(raw) == 0 {
		t.Errorf("realtime 401: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "realtime 401", h, allowed, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.realtime.url+"/v1/listen", map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusBadRequest || len(raw) == 0 {
		t.Errorf("realtime 400: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "realtime 400", h, allowed, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.realtime.url+"/v1/listen?doc=posts/p1", map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusServiceUnavailable || h.Get("Retry-After") == "" {
		t.Errorf("realtime 503: status=%d Retry-After=%q body=%q", st, h.Get("Retry-After"), raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "realtime 503", h, allowed, expose)

	// Storage API: 401 invalid token, 403 refusal, 404 missing, 400 bad object name, 500 store failure.
	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.storage.url+"/v1/buckets/uploads/objects/users/alice/a.png?alt=url", map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer not-a-valid-jwt",
	}, nil)
	if st != http.StatusUnauthorized || len(raw) == 0 {
		t.Errorf("storage 401: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage 401", h, allowed, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.storage.url+"/v1/buckets/uploads/objects/users/alice/a.png?alt=url", map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + bob,
	}, nil)
	if st != http.StatusForbidden || len(raw) == 0 {
		t.Errorf("storage 403: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage 403", h, allowed, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.storage.url+"/v1/buckets/uploads/objects/users/alice/missing-"+w+".png?alt=url", map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusNotFound || len(raw) == 0 {
		t.Errorf("storage 404: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage 404", h, allowed, expose)

	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.storage.url+"/v1/buckets/uploads/objects?folder=users/alice&pageSize=abc", map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusBadRequest || len(raw) == 0 {
		t.Errorf("storage 400: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage 400", h, allowed, expose)

	stack.s3.setFailHead(true)
	defer stack.s3.setFailHead(false)
	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, stack.storage.url+"/v1/buckets/uploads/objects/users/alice/a.png?alt=url", map[string]string{
		"Origin":        allowed,
		"Authorization": "Bearer " + alice,
	}, nil)
	if st != http.StatusInternalServerError || len(raw) == 0 {
		t.Errorf("storage 500: status=%d body=%q", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckAllowed(t, "storage 500", h, allowed, expose)
}

// TestUseYourAppFromAPageAtAnotherAddressOriginMatchingAndVary verifies exact
// origin matching (scheme, host, port), rejection of look-alike origins and
// null, and Vary: Origin on every response (allowed, disallowed, no Origin, and
// preflight) across all three services.
func TestUseYourAppFromAPageAtAnotherAddressOriginMatchingAndVary(t *testing.T) {
	w := useYourAppFromAPageAtAnotherAddressWord()
	port := 5200 + rand.IntN(400)
	allowedHTTPS := "https://app-" + w + ".example"
	allowedLocal := fmt.Sprintf("http://localhost:%d", port)
	stack, err := useYourAppFromAPageAtAnotherAddressStartStack(t, allowedHTTPS+","+allowedLocal, "")
	if err != nil {
		t.Fatal(err)
	}

	disallowed := []string{
		allowedHTTPS + ".evil.example",
		"https://evil-app-" + w + ".example",
		"https://sub.app-" + w + ".example",
		"https://app-" + w + ".exampl",
		"http://app-" + w + ".example",
		allowedHTTPS + ":8443",
		allowedHTTPS + ":443",
		fmt.Sprintf("https://localhost:%d", port),
		fmt.Sprintf("http://localhost:%d", port+1),
		"http://localhost",
		"null",
		"https://other-" + w + ".example",
	}

	services := []struct {
		name      string
		url       string
		preflight string
		reqMethod string
	}{
		{"data", stack.data.url + "/healthz", stack.data.url + "/v1/documents/posts/p1", "POST"},
		{"realtime", stack.realtime.url + "/healthz", stack.realtime.url + "/v1/listen?doc=posts/p1", "GET"},
		{"storage", stack.storage.url + "/healthz", stack.storage.url + "/v1/buckets/uploads/objects/users/alice/a.png", "PUT"},
	}

	for _, svc := range services {
		// Allowed origins get Access-Control-Allow-Origin and Vary: Origin.
		for _, orig := range []string{allowedHTTPS, allowedLocal} {
			st, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, svc.url, map[string]string{"Origin": orig}, nil)
			if st != http.StatusOK {
				t.Fatalf("%s GET (%s): status = %d", svc.name, orig, st)
			}
			useYourAppFromAPageAtAnotherAddressCheckAllowed(t, svc.name+" allowed "+orig, h, orig, []string{"ETag", "Retry-After"})
		}

		// No Origin header: no CORS headers, but still Vary: Origin.
		st, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, svc.url, nil, nil)
		if st != http.StatusOK {
			t.Fatalf("%s GET (no Origin): status = %d", svc.name, st)
		}
		useYourAppFromAPageAtAnotherAddressCheckBlocked(t, svc.name+" no Origin", h, true)

		// Every disallowed / look-alike / null origin: no CORS headers, still Vary: Origin.
		for _, bad := range disallowed {
			_, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, svc.url, map[string]string{"Origin": bad}, nil)
			useYourAppFromAPageAtAnotherAddressCheckBlocked(t, svc.name+" GET bad "+bad, h, true)
		}

		// Disallowed preflight OPTIONS must not grant CORS and must not reach rules or store.
		rulesBefore := stack.rules.calls.Load()
		s3Before := stack.s3.calls.Load()
		for _, bad := range []string{"null", allowedHTTPS + ".evil.example", "http://app-" + w + ".example"} {
			_, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions, svc.preflight, map[string]string{
				"Origin":                         bad,
				"Access-Control-Request-Method":  svc.reqMethod,
				"Access-Control-Request-Headers": "Authorization, Content-Type",
			}, nil)
			useYourAppFromAPageAtAnotherAddressCheckBlocked(t, svc.name+" OPTIONS bad "+bad, h, true)
		}
		if got := stack.rules.calls.Load() - rulesBefore; got != 0 {
			t.Errorf("%s disallowed OPTIONS reached rules %d times, want 0", svc.name, got)
		}
		if got := stack.s3.calls.Load() - s3Before; got != 0 {
			t.Errorf("%s disallowed OPTIONS reached store %d times, want 0", svc.name, got)
		}
	}
}

// TestUseYourAppFromAPageAtAnotherAddressRejectsInvalidOriginsAtStart verifies
// that all three services refuse to start when -cors-origins contains *, a
// wildcard host, null, a non-HTTP scheme, a path/query/fragment/userinfo, or
// malformed text, with an error naming the bad entry.
func TestUseYourAppFromAPageAtAnotherAddressRejectsInvalidOriginsAtStart(t *testing.T) {
	bins := useYourAppFromAPageAtAnotherAddressBuildBins(t)
	w := useYourAppFromAPageAtAnotherAddressWord()

	badCases := []struct {
		flagVal string
		badPart string
	}{
		{"*", "*"},
		{"https://app-" + w + ".example,*", "*"},
		{"https://app-" + w + ".example,null", "null"},
		{"https://app-" + w + ".example,https://bad-" + w + ".example/path", "https://bad-" + w + ".example/path"},
		{"https://*." + w + ".example", "https://*." + w + ".example"},
		{"null", "null"},
		{"app-" + w + ".example", "app-" + w + ".example"},
		{"ftp://app-" + w + ".example", "ftp://app-" + w + ".example"},
		{"https://app-" + w + ".example/sub", "https://app-" + w + ".example/sub"},
		{"https://app-" + w + ".example/", "https://app-" + w + ".example/"},
		{"https://app-" + w + ".example?a=1", "https://app-" + w + ".example?a=1"},
		{"https://app-" + w + ".example#frag", "https://app-" + w + ".example#frag"},
		{"https://user@app-" + w + ".example", "https://user@app-" + w + ".example"},
		{"https://", "https://"},
		{"not-an-origin-" + w, "not-an-origin-" + w},
		// A space where a comma belongs, ports that are none, and half an address.
		{"https://app-" + w + ".example https://two-" + w + ".example", "two-" + w + ".example"},
		{"https://app-" + w + ".example, https://port-" + w + ".example:99999", "https://port-" + w + ".example:99999"},
		{"https://port-" + w + ".example:", "https://port-" + w + ".example:"},
		{"https://port-" + w + ".example:web", "https://port-" + w + ".example:web"},
		{"https:/slash-" + w + ".example", "https:/slash-" + w + ".example"},
		{"https://:8443", "https://:8443"},
	}

	services := []struct {
		name string
		bin  string
		args []string
		env  []string
	}{
		{
			name: "flyerbase-data",
			bin:  bins.data,
			args: []string{"-trust-payload-header", "-live-roles=false", "-nats", "nats://127.0.0.1:1", "-pg", "postgres://nobody@127.0.0.1:1/none?connect_timeout=1"},
		},
		{
			name: "flyerbase-realtime",
			bin:  bins.realtime,
			args: []string{"-trust-payload-header", "-live-roles=false", "-nats", "nats://127.0.0.1:1", "-pg", "postgres://nobody@127.0.0.1:1/none?connect_timeout=1"},
		},
		{
			name: "flyerbase-storage",
			bin:  bins.storage,
			args: []string{"-trust-payload-header", "-live-roles=false", "-nats", "nats://127.0.0.1:1", "-s3-endpoint", "http://127.0.0.1:1"},
			env:  []string{"S3_ACCESS_KEY_ID=test-ak", "S3_SECRET_ACCESS_KEY=test-sk"},
		},
	}

	// Several at a time, since each is a program of its own.
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, svc := range services {
		for _, tc := range badCases {
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				args := append(slices.Clone(svc.args), "-cors-origins", tc.flagVal)
				cmd := exec.CommandContext(ctx, svc.bin, args...)
				cmd.Env = append(os.Environ(), svc.env...)
				out, err := cmd.CombinedOutput()
				msg := string(out)
				switch {
				case err == nil:
					t.Errorf("%s with -cors-origins=%q exited 0, want startup error", svc.name, tc.flagVal)
				case strings.Contains(msg, "flag provided but not defined"):
					t.Errorf("%s does not define -cors-origins flag:\n%s", svc.name, msg)
				case !strings.Contains(msg, tc.badPart):
					t.Errorf("%s with -cors-origins=%q failed without naming %q in output:\n%s", svc.name, tc.flagVal, tc.badPart, msg)
				}
			})
		}
	}
	wg.Wait()
}

// TestUseYourAppFromAPageAtAnotherAddressUnchangedWithoutFlagAndWSOrigins
// checks that without -cors-origins all three services behave exactly as before
// (no CORS headers, no Vary: Origin, OPTIONS not answered as preflight) and
// that WebSocket /v1/connect keeps using -ws-origins independently.
func TestUseYourAppFromAPageAtAnotherAddressUnchangedWithoutFlagAndWSOrigins(t *testing.T) {
	w := useYourAppFromAPageAtAnotherAddressWord()
	someOrigin := "https://app-" + w + ".example"

	// Part A: Without -cors-origins, nothing changes.
	plain, err := useYourAppFromAPageAtAnotherAddressStartStack(t, "", "")
	if err != nil {
		t.Fatal(err)
	}
	alicePlain := plain.jwks.token(t, "alice")

	// Data API without -cors-origins.
	st, h, raw := useYourAppFromAPageAtAnotherAddressDo(t, plain.client, http.MethodPost, plain.data.url+"/v1/documents/posts/plain-"+w, map[string]string{
		"Origin":        someOrigin,
		"Authorization": "Bearer " + alicePlain,
		"Content-Type":  "application/json",
	}, []byte(`{"owner":"alice","visibility":"private","published":false,"readers":[],"title":"plain"}`))
	if st != http.StatusCreated {
		t.Fatalf("plain data POST: %d %s", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckBlocked(t, "plain data POST", h, false)

	st, h, _ = useYourAppFromAPageAtAnotherAddressDo(t, plain.client, http.MethodOptions, plain.data.url+"/v1/documents/posts/plain-"+w, map[string]string{
		"Origin":                         someOrigin,
		"Access-Control-Request-Method":  "PUT",
		"Access-Control-Request-Headers": "Authorization, Content-Type",
	}, nil)
	if st == http.StatusNoContent || st == http.StatusOK {
		t.Errorf("plain data OPTIONS without -cors-origins returned %d, want refusal (405)", st)
	}
	useYourAppFromAPageAtAnotherAddressCheckBlocked(t, "plain data OPTIONS", h, false)

	// Realtime without -cors-origins.
	st, h, _ = useYourAppFromAPageAtAnotherAddressDo(t, plain.client, http.MethodGet, plain.realtime.url+"/healthz", map[string]string{"Origin": someOrigin}, nil)
	if st != http.StatusOK {
		t.Fatalf("plain realtime /healthz: %d", st)
	}
	useYourAppFromAPageAtAnotherAddressCheckBlocked(t, "plain realtime /healthz", h, false)

	st, h, _ = useYourAppFromAPageAtAnotherAddressDo(t, plain.client, http.MethodOptions, plain.realtime.url+"/v1/listen?doc=posts/p1", map[string]string{
		"Origin":                         someOrigin,
		"Access-Control-Request-Method":  "GET",
		"Access-Control-Request-Headers": "Authorization",
	}, nil)
	if st == http.StatusNoContent || st == http.StatusOK {
		t.Errorf("plain realtime OPTIONS without -cors-origins returned %d, want refusal (405)", st)
	}
	useYourAppFromAPageAtAnotherAddressCheckBlocked(t, "plain realtime OPTIONS", h, false)

	// Storage without -cors-origins.
	st, h, raw = useYourAppFromAPageAtAnotherAddressDo(t, plain.client, http.MethodPut, plain.storage.url+"/v1/buckets/uploads/objects/users/alice/plain-"+w+".png", map[string]string{
		"Origin":        someOrigin,
		"Authorization": "Bearer " + alicePlain,
		"Content-Type":  "image/png",
	}, []byte("png"))
	if st != http.StatusCreated {
		t.Fatalf("plain storage PUT: %d %s", st, raw)
	}
	useYourAppFromAPageAtAnotherAddressCheckBlocked(t, "plain storage PUT", h, false)

	st, h, _ = useYourAppFromAPageAtAnotherAddressDo(t, plain.client, http.MethodOptions, plain.storage.url+"/v1/buckets/uploads/objects/users/alice/plain-"+w+".png", map[string]string{
		"Origin":                         someOrigin,
		"Access-Control-Request-Method":  "PUT",
		"Access-Control-Request-Headers": "Authorization, Content-Type",
	}, nil)
	if st == http.StatusNoContent || st == http.StatusOK {
		t.Errorf("plain storage OPTIONS without -cors-origins returned %d, want refusal (405)", st)
	}
	useYourAppFromAPageAtAnotherAddressCheckBlocked(t, "plain storage OPTIONS", h, false)

	// Part B: WebSockets keep their own -ws-origins independently of -cors-origins.
	corsOrig := "https://cors-" + w + ".example"
	wsHost := "ws-" + w + ".example"
	wsOrig := "https://" + wsHost
	otherOrig := "https://other-" + w + ".example"

	withBoth, err := useYourAppFromAPageAtAnotherAddressStartStack(t, corsOrig, wsHost)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct {
		name string
		url  string
	}{
		{"realtime", withBoth.realtime.url},
		{"data-embedded-realtime", withBoth.data.url},
	} {
		// HTTP CORS follows -cors-origins, not -ws-origins.
		_, h1, _ := useYourAppFromAPageAtAnotherAddressDo(t, withBoth.client, http.MethodGet, target.url+"/healthz", map[string]string{"Origin": corsOrig}, nil)
		useYourAppFromAPageAtAnotherAddressCheckAllowed(t, target.name+" HTTP corsOrig", h1, corsOrig, []string{"ETag", "Retry-After"})
		_, h2, _ := useYourAppFromAPageAtAnotherAddressDo(t, withBoth.client, http.MethodGet, target.url+"/healthz", map[string]string{"Origin": wsOrig}, nil)
		useYourAppFromAPageAtAnotherAddressCheckBlocked(t, target.name+" HTTP wsOrig", h2, true)

		// WebSocket follows -ws-origins, not -cors-origins.
		wsURL := "ws" + strings.TrimPrefix(target.url, "http") + "/v1/connect"
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": {corsOrig}},
		})
		cancel()
		if err == nil {
			_ = conn.CloseNow()
			t.Errorf("%s WS from cors-only origin %q succeeded, want 403 because -ws-origins is %q", target.name, corsOrig, wsHost)
		} else if resp != nil && resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s WS from cors-only origin %q status = %d, want 403", target.name, corsOrig, resp.StatusCode)
		}

		ctx2, cancel2 := context.WithTimeout(t.Context(), 10*time.Second)
		conn2, _, err := websocket.Dial(ctx2, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": {wsOrig}},
		})
		cancel2()
		if err != nil {
			t.Errorf("%s WS from -ws-origins %q failed: %v", target.name, wsOrig, err)
		} else {
			_ = conn2.Close(websocket.StatusNormalClosure, "done")
		}
	}

	// With -cors-origins set and -ws-origins empty, WebSocket still allows any origin as before.
	corsOnly, err := useYourAppFromAPageAtAnotherAddressStartStack(t, corsOrig, "")
	if err != nil {
		t.Fatal(err)
	}
	wsURL := "ws" + strings.TrimPrefix(corsOnly.realtime.url, "http") + "/v1/connect"
	ctx3, cancel3 := context.WithTimeout(t.Context(), 10*time.Second)
	conn3, _, err := websocket.Dial(ctx3, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {otherOrig}},
	})
	cancel3()
	if err != nil {
		t.Errorf("WS with -cors-origins set and empty -ws-origins from %q failed: %v", otherOrig, err)
	} else {
		_ = conn3.Close(websocket.StatusNormalClosure, "done")
	}
}

// useYourAppFromAPageAtAnotherAddressEmptyPostgres is a Postgres with no document in it, as far
// as a listener to one document asks, so that the listener gets its stream. It
// returns its address.
func useYourAppFromAPageAtAnotherAddressEmptyPostgres(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go useYourAppFromAPageAtAnotherAddressServeEmptyPostgres(conn)
		}
	}()
	return "postgres://nobody@" + ln.Addr().String() + "/none?sslmode=disable&default_query_exec_mode=simple_protocol"
}

func useYourAppFromAPageAtAnotherAddressServeEmptyPostgres(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	be := pgproto3.NewBackend(conn, conn)
	if _, err := be.ReceiveStartupMessage(); err != nil {
		return
	}
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	be.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	status := byte('I')
	for be.Flush() == nil {
		msg, err := be.Receive()
		if err != nil {
			return
		}
		q, ok := msg.(*pgproto3.Query)
		if !ok {
			return
		}
		tag := "SELECT 0"
		switch sql := strings.ToLower(strings.TrimSpace(q.String)); {
		case strings.HasPrefix(sql, "select applied "):
			be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("applied"), DataTypeOID: 20, DataTypeSize: 8, TypeModifier: -1}}})
			be.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("0")}})
			tag = "SELECT 1"
		case strings.HasPrefix(sql, "begin"):
			tag, status = "BEGIN", 'T'
		case strings.HasPrefix(sql, "commit"), strings.HasPrefix(sql, "rollback"):
			tag, status = "COMMIT", 'I'
		}
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: status})
	}
}

// useYourAppFromAPageAtAnotherAddressCall is one request of a page. {n} in its path and body is another
// text each time, and {file} is a file that is there.
type useYourAppFromAPageAtAnotherAddressCall struct {
	service, method, path, body string
}

func useYourAppFromAPageAtAnotherAddressAsk(t *testing.T, stack *useYourAppFromAPageAtAnotherAddressStack, c useYourAppFromAPageAtAnotherAddressCall, headers map[string]string) (int, http.Header, string) {
	t.Helper()
	base := map[string]string{"data": stack.data.url, "realtime": stack.realtime.url, "storage": stack.storage.url}[c.service]
	fill := strings.NewReplacer("{n}", useYourAppFromAPageAtAnotherAddressWord(), "{file}", "a.png")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var body io.Reader
	if c.body != "" && c.method != http.MethodOptions {
		body = strings.NewReader(fill.Replace(c.body))
	}
	req, err := http.NewRequestWithContext(ctx, c.method, base+fill.Replace(c.path), body)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", map[bool]string{true: "image/png", false: "application/json"}[c.service == "storage"])
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := stack.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", c.method, c.path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var got string
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") && resp.StatusCode == http.StatusOK {
		// The first line has to come while the answer is still open.
		got, err = bufio.NewReader(resp.Body).ReadString('\n')
	} else {
		var raw []byte
		raw, err = io.ReadAll(resp.Body)
		got = string(raw)
	}
	if err != nil {
		t.Fatalf("%s %s: reading the answer: %v", c.method, c.path, err)
	}
	return resp.StatusCode, resp.Header, got
}

// TestUseYourAppFromAPageAtAnotherAddressEveryCall makes every call that a page
// makes with the web SDK, and some that go wrong: each answer, a listener's open
// stream too, has the headers for the page and none for a stranger, and is
// otherwise the one that a caller without an Origin gets. The browser's question
// before each call is answered without a token and allows all that the call sends.
func TestUseYourAppFromAPageAtAnotherAddressEveryCall(t *testing.T) {
	w := useYourAppFromAPageAtAnotherAddressWord()
	page := "https://page-" + w + ".example"
	stack, err := useYourAppFromAPageAtAnotherAddressStartStackOn(t, "http://localhost:5173,"+page, "", useYourAppFromAPageAtAnotherAddressEmptyPostgres(t))
	if err != nil {
		t.Fatal(err)
	}
	alice := "Bearer " + stack.jwks.token(t, "alice")
	const doc = `{"owner":"alice","visibility":"private","published":false,"readers":[],"title":"t"}`
	const file = "/v1/buckets/uploads/objects/users/alice/"
	sends := map[string][]string{
		"data":     {"Authorization", "Content-Type", "If-Match", "Idempotency-Key", "Last-Event-ID"},
		"realtime": {"Authorization", "Last-Event-ID"},
		"storage":  {"Authorization", "Content-Type"},
	}
	calls := []useYourAppFromAPageAtAnotherAddressCall{
		{"data", "POST", "/v1/documents/posts/{n}", doc},
		{"data", "PUT", "/v1/documents/posts/{n}", doc},
		{"data", "PATCH", "/v1/documents/posts/{n}?updateMask=title", `{"title":"x"}`},
		{"data", "DELETE", "/v1/documents/posts/{n}", ""},
		{"data", "GET", "/v1/documents/posts/{n}", ""},
		{"data", "POST", "/v1/query", `{"collection":"posts","where":[{"field":"owner","op":"==","value":"alice"}]}`},
		{"data", "POST", "/v1/aggregate", `{"collection":"posts","aggregations":[{"alias":"n","op":"count"}]}`},
		{"data", "POST", "/v1/search", `{"collection":"posts","text":"x"}`},
		{"data", "POST", "/v1/batch", `{"writes":[{"op":"set","path":"posts/{n}","data":` + doc + `}]}`},
		{"data", "POST", "/v1/transactions/commit", `{"reads":[],"writes":[{"op":"set","path":"posts/{n}","data":` + doc + `}]}`},
		{"data", "GET", "/v1/collections", ""},
		{"data", "POST", "/v1/queues/mail/tasks", `{"data":{"a":1}}`},
		{"data", "GET", "/v1/listen?doc=posts/{n}", ""},
		{"data", "GET", "/v1/nothing-{n}", ""},
		{"data", "DELETE", "/v1/query", ""},
		{"realtime", "GET", "/v1/listen?doc=posts/{n}", ""},
		{"realtime", "GET", "/v1/nothing-{n}", ""},
		{"storage", "PUT", file + "{file}", "png"},
		{"storage", "POST", file + "{file}", ""},
		{"storage", "GET", file + "{file}", ""},
		{"storage", "GET", file + "{file}?alt=url", ""},
		{"storage", "GET", "/v1/buckets/uploads/objects?folder=users/alice", ""},
		{"storage", "DELETE", file + "{n}.png", ""},
		{"storage", "GET", "/v1/nothing-{n}", ""},
	}
	for _, c := range calls {
		label := c.service + " " + c.method + " " + c.path
		plain, h, _ := useYourAppFromAPageAtAnotherAddressAsk(t, stack, c, map[string]string{"Authorization": alice})
		useYourAppFromAPageAtAnotherAddressCheckBlocked(t, label+" without an Origin", h, true)

		st, h, body := useYourAppFromAPageAtAnotherAddressAsk(t, stack, c, map[string]string{"Authorization": alice, "Origin": page})
		if st != plain {
			t.Errorf("%s from the page: status %d, but %d without an Origin: %s", label, st, plain, body)
		}
		useYourAppFromAPageAtAnotherAddressCheckAllowed(t, label+" from the page", h, page, []string{"ETag", "Retry-After"})
		if got := h.Values("Access-Control-Allow-Origin"); len(got) != 1 {
			t.Errorf("%s from the page: Access-Control-Allow-Origin is there %d times (%q), and a browser takes only one", label, len(got), got)
		}

		st, h, body = useYourAppFromAPageAtAnotherAddressAsk(t, stack, c, map[string]string{"Authorization": alice, "Origin": "https://not-" + w + ".example"})
		if st != plain {
			t.Errorf("%s from a stranger: status %d, but %d without an Origin: %s", label, st, plain, body)
		}
		useYourAppFromAPageAtAnotherAddressCheckBlocked(t, label+" from a stranger", h, true)

		// The question before the call.
		rulesBefore, s3Before, jwksBefore := stack.rules.calls.Load(), stack.s3.calls.Load(), stack.jwks.calls.Load()
		ask := c
		ask.method = http.MethodOptions
		question := map[string]string{
			"Origin":                         page,
			"Access-Control-Request-Method":  c.method,
			"Access-Control-Request-Headers": strings.ToLower(strings.Join(sends[c.service], ",")),
		}
		st, h, body = useYourAppFromAPageAtAnotherAddressAsk(t, stack, ask, question)
		if st != http.StatusNoContent && st != http.StatusOK {
			t.Errorf("%s: the browser's question before it got %d %s, want 204 or 200", label, st, body)
		}
		useYourAppFromAPageAtAnotherAddressCheckAllowed(t, label+": the question before it", h, page, nil)
		if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Access-Control-Allow-Methods", c.method) {
			t.Errorf("%s: the question before it allows the methods %q, without %s", label, h.Values("Access-Control-Allow-Methods"), c.method)
		}
		for _, name := range sends[c.service] {
			if !useYourAppFromAPageAtAnotherAddressHasToken(h, "Access-Control-Allow-Headers", name) {
				t.Errorf("%s: the question before it allows the headers %q, without %s", label, h.Values("Access-Control-Allow-Headers"), name)
			}
		}
		question["Origin"] = "https://not-" + w + ".example"
		_, h, _ = useYourAppFromAPageAtAnotherAddressAsk(t, stack, ask, question)
		useYourAppFromAPageAtAnotherAddressCheckBlocked(t, label+": a stranger's question before it", h, true)
		if r, s, j := stack.rules.calls.Load()-rulesBefore, stack.s3.calls.Load()-s3Before, stack.jwks.calls.Load()-jwksBefore; r+s+j != 0 {
			t.Errorf("%s: the questions before it reached the rules %d times, the store %d times and the token keys %d times, want none", label, r, s, j)
		}
	}
}

// TestUseYourAppFromAPageAtAnotherAddressOnlyTheExactAddress starts the services
// with many kinds of addresses. Each works, in whatever place it stands, and the
// same one in other letters or with something around it doesn't.
func TestUseYourAppFromAPageAtAnotherAddressOnlyTheExactAddress(t *testing.T) {
	w := useYourAppFromAPageAtAnotherAddressWord()
	port := 3000 + rand.IntN(2000)
	list := []string{
		"https://app-" + w + ".example",
		"https://app-" + w + ".example:8443",
		"http://plain-" + w + ".example",
		"http://box-" + w,
		fmt.Sprintf("http://localhost:%d", port),
		fmt.Sprintf("http://127.0.0.1:%d", port),
		fmt.Sprintf("http://[::1]:%d", port),
		"https://xn--bcher-kva.example",
	}
	rand.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
	stack, err := useYourAppFromAPageAtAnotherAddressStartStack(t, strings.Join(list, ","), "")
	if err != nil {
		t.Fatal(err)
	}
	strangers := []string{
		"https://APP-" + w + ".example",
		"https://app-" + w + ".Example",
		"HTTPS://app-" + w + ".example",
		"HTTP://plain-" + strings.ToUpper(w) + ".EXAMPLE",
		fmt.Sprintf("http://LocalHost:%d", port),
		"https://app-" + w + ".example/",
		"https://app-" + w + ".example.",
		"https://app-" + w + ".example:443",
		"https://plain-" + w + ".example",
		"app-" + w + ".example",
		list[0] + "," + list[1],
		list[0] + " " + list[1],
		strings.Join(list, ","),
		fmt.Sprintf("http://[::1]:%d", port+1),
		fmt.Sprintf("http://127.0.0.2:%d", port),
	}
	for _, svc := range []struct{ name, url, path string }{
		{"data", stack.data.url, "/v1/documents/posts/p1"},
		{"realtime", stack.realtime.url, "/v1/listen?doc=posts/p1"},
		{"storage", stack.storage.url, "/v1/buckets/uploads/objects/users/alice/a.png"},
	} {
		for _, origin := range list {
			_, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodGet, svc.url+svc.path, map[string]string{"Origin": origin}, nil)
			useYourAppFromAPageAtAnotherAddressCheckAllowed(t, svc.name+" GET from "+origin, h, origin, []string{"ETag", "Retry-After"})
		}
		for _, origin := range strangers {
			for _, method := range []string{http.MethodGet, http.MethodOptions} {
				_, h, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, method, svc.url+svc.path, map[string]string{
					"Origin": origin, "Access-Control-Request-Method": "GET", "Access-Control-Request-Headers": "authorization",
				}, nil)
				useYourAppFromAPageAtAnotherAddressCheckBlocked(t, svc.name+" "+method+" from "+origin, h, true)
			}
		}
		// OPTIONS that doesn't ask about a method isn't a browser's question.
		st, _, _ := useYourAppFromAPageAtAnotherAddressDo(t, stack.client, http.MethodOptions, svc.url+svc.path, map[string]string{"Origin": list[0]}, nil)
		if st < 400 {
			t.Errorf("%s OPTIONS without Access-Control-Request-Method: status %d, want a refusal as without the flag", svc.name, st)
		}
	}
}

// TestUseYourAppFromAPageAtAnotherAddressInTheDocs checks that each service's
// page tells of the flag, and the one on files that a signed link needs the
// store's own setting.
func TestUseYourAppFromAPageAtAnotherAddressInTheDocs(t *testing.T) {
	for _, name := range []string{"data-api.md", "realtime.md", "storage.md"} {
		raw, err := os.ReadFile(filepath.Join("../../docs", name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "-cors-origins") {
			t.Errorf("docs/%s doesn't mention -cors-origins", name)
		}
		if name == "storage.md" && !strings.Contains(strings.ReplaceAll(string(raw), "-cors-origins", ""), "CORS") {
			t.Errorf("docs/%s doesn't say that a file read from its signed link needs the CORS setting of the store itself", name)
		}
	}
}
