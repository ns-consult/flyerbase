package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCheck(t *testing.T) {
	ok := Program{Language: Python, Code: "print(1)"}
	cases := []struct {
		name string
		edit func(*Program)
		lim  Limits
		want string // "" = valid
	}{
		{"valid", func(*Program) {}, Limits{}, ""},
		{"language", func(p *Program) { p.Language = "ruby" }, Limits{}, "language"},
		{"empty", func(p *Program) { p.Code = "  \n" }, Limits{}, "empty"},
		{"big code", func(p *Program) { p.Code = strings.Repeat("x", 11) }, Limits{MaxCode: 10}, "code is 11 bytes"},
		{"too many files", func(p *Program) { p.Files = map[string]string{"a": "", "b": ""} }, Limits{MaxFiles: 1}, "2 files"},
		{"big files", func(p *Program) { p.Files = map[string]string{"a": "12345", "b": "123456"} }, Limits{MaxFileBytes: 10}, "files total"},
		{"big stdin", func(p *Program) { p.Stdin = "12345678901" }, Limits{MaxFileBytes: 10}, "stdin"},
		{"abs path", func(p *Program) { p.Files = map[string]string{"/etc/passwd": ""} }, Limits{}, "clean relative"},
		{"escape", func(p *Program) { p.Files = map[string]string{"../x": ""} }, Limits{}, "clean relative"},
		{"unclean", func(p *Program) { p.Files = map[string]string{"a/../b": ""} }, Limits{}, "clean relative"},
		{"main file", func(p *Program) { p.Files = map[string]string{"main.py": ""} }, Limits{}, "where the program"},
		{"nested ok", func(p *Program) { p.Files = map[string]string{"data/in.csv": "a,b"} }, Limits{}, ""},
		{"timeout", func(p *Program) { p.Timeout = 3 * time.Minute }, Limits{}, "timeout"},
		{"negative timeout", func(p *Program) { p.Timeout = -time.Second }, Limits{}, "negative"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := ok
			c.edit(&p)
			_, err := c.lim.Check(p)
			if c.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want ErrInvalid containing %q", err, c.want)
			}
		})
	}
	p, err := Limits{}.Check(ok)
	if err != nil || p.Timeout != Defaults.DefaultTimeout || p.MaxOutput != Defaults.MaxOutput {
		t.Fatalf("defaults not applied: %+v %v", p, err)
	}
	p, _ = Limits{MaxTimeout: 5 * time.Second}.Check(ok)
	if p.Timeout != 5*time.Second {
		t.Fatalf("default timeout %s above the max", p.Timeout)
	}
}

func TestClip(t *testing.T) {
	if s, cut := Clip("héllo", 2); s != "h" || !cut {
		t.Fatalf("Clip split a rune: %q %v", s, cut)
	}
	if s, cut := Clip("abc", 3); s != "abc" || cut {
		t.Fatalf("Clip cut a short string: %q %v", s, cut)
	}
}

type fakeBackend struct {
	mu       sync.Mutex
	got      []Program
	res      Result
	err      error
	block    chan struct{}
	inflight atomic.Int32
	peak     atomic.Int32
}

func (f *fakeBackend) Run(ctx context.Context, p Program) (Result, error) {
	n := f.inflight.Add(1)
	defer f.inflight.Add(-1)
	for {
		old := f.peak.Load()
		if n <= old || f.peak.CompareAndSwap(old, n) {
			break
		}
	}
	f.mu.Lock()
	f.got = append(f.got, p)
	f.mu.Unlock()
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
	return f.res, f.err
}

func connect(t *testing.T, s *Server) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).
		Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestRunCodeTool(t *testing.T) {
	f := &fakeBackend{res: Result{ExitCode: 1, Stdout: strings.Repeat("o", 20), Stderr: "Trace", DurationMs: 12}}
	cs := connect(t, &Server{Backend: f, Limits: Limits{MaxOutput: 8}})

	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 1 || list.Tools[0].Name != ToolRunCode || !list.Tools[0].Annotations.ReadOnlyHint {
		t.Fatalf("tools: %+v", list.Tools)
	}

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolRunCode, Arguments: map[string]any{
		"language": " Python ", "code": "import sys; sys.exit(1)", "stdin": "in",
		"files": map[string]string{"data.csv": "a,b"}, "timeoutSeconds": 5,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("a failing program is a result, not a tool error: %+v", res.Content)
	}
	var out Result
	b, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.ExitCode != 1 || out.Stdout != "oooooooo" || !out.Truncated || out.Stderr != "Trace" {
		t.Fatalf("result %+v", out)
	}
	p := f.got[0]
	if p.Language != Python || p.Stdin != "in" || p.Files["data.csv"] != "a,b" || p.Timeout != 5*time.Second || p.MaxOutput != 8 {
		t.Fatalf("program sent to backend: %+v", p)
	}

	// Refused input never reaches the backend and comes back as a tool error.
	res, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolRunCode, Arguments: map[string]any{
		"language": "cobol", "code": "x",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || len(f.got) != 1 {
		t.Fatalf("invalid program: IsError %v, backend calls %d", res.IsError, len(f.got))
	}
}

func TestConcurrencyLimit(t *testing.T) {
	f := &fakeBackend{block: make(chan struct{})}
	s := &Server{Backend: f, Limits: Limits{MaxConcurrent: 2}}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := s.Run(context.Background(), Program{Language: Shell, Code: "true"}); err != nil {
				t.Error(err)
			}
		})
	}
	deadline := time.Now().Add(2 * time.Second)
	for f.inflight.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(f.block)
	wg.Wait()
	if p := f.peak.Load(); p != 2 {
		t.Fatalf("peak concurrent runs %d, want 2", p)
	}

	// A caller that gives up while waiting for a slot gets an error.
	f2 := &fakeBackend{block: make(chan struct{})}
	s2 := &Server{Backend: f2, Limits: Limits{MaxConcurrent: 1}}
	go func() { _, _ = s2.Run(context.Background(), Program{Language: Shell, Code: "true"}) }()
	for f2.inflight.Load() < 1 {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s2.Run(ctx, Program{Language: Shell, Code: "true"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting caller: %v", err)
	}
	close(f2.block)
}

func TestExecutorClient(t *testing.T) {
	var got Program
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != RunPath {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		switch got.Code {
		case "bad":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"language \"x\""}`))
		case "boom":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"no space left"}`))
		default:
			_ = json.NewEncoder(w).Encode(Result{ExitCode: 0, Stdout: "hi\n", DurationMs: 3})
		}
	}))
	defer srv.Close()
	e := Executor{URL: srv.URL + "/"}
	p := Program{Language: Python, Code: "print('hi')", Timeout: 7 * time.Second, MaxOutput: 100}
	res, err := e.Run(context.Background(), p)
	if err != nil || res.Stdout != "hi\n" {
		t.Fatalf("%+v %v", res, err)
	}
	if got.Timeout != 7*time.Second || got.Language != Python {
		t.Fatalf("executor got %+v", got)
	}
	p.Code = "bad"
	if _, err := e.Run(context.Background(), p); !errors.Is(err, ErrInvalid) {
		t.Fatalf("400: %v", err)
	}
	p.Code = "boom"
	if _, err := e.Run(context.Background(), p); err == nil || errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "no space") {
		t.Fatalf("500: %v", err)
	}
}
