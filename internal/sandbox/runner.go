package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// Runner is the executor: it runs one program at a time in a fresh
// directory under Dir and answers POST /v1/run. It runs inside the
// sandbox pod, so it has no isolation of its own beyond a process group,
// a clean environment and the timeout; the pod is the boundary.
type Runner struct {
	// Dir is where each run gets its working directory (a tmpfs in the
	// sandbox image).
	Dir string
	// Limits are checked again here, after the broker.
	Limits Limits
	// Interpreters maps a language to the command that runs its main
	// file; nil means python3, node and bash.
	Interpreters map[Language][]string

	mu sync.Mutex
}

// DefaultInterpreters are the commands in the sandbox image.
var DefaultInterpreters = map[Language][]string{
	// -I ignores PYTHON* variables, so unbuffered output needs -u: a
	// program killed at its timeout keeps what it printed.
	Python:     {"python3", "-I", "-B", "-u"},
	JavaScript: {"node"},
	Shell:      {"bash", "--noprofile", "--norc"},
}

// Handler serves the executor's API.
func (r *Runner) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+RunPath, r.serveRun)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}

func (r *Runner) serveRun(w http.ResponseWriter, req *http.Request) {
	// One program at a time: a sandbox serves one run and is discarded.
	if !r.mu.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a program is already running"})
		return
	}
	defer r.mu.Unlock()
	var p Program
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 8<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request: " + err.Error()})
		return
	}
	res, err := r.Run(req.Context(), p)
	switch {
	case errors.Is(err, ErrInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case err != nil:
		slog.ErrorContext(req.Context(), "run", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusOK, res)
	}
}

// Run runs one program and removes its directory afterwards.
func (r *Runner) Run(ctx context.Context, p Program) (Result, error) {
	p, err := r.Limits.Check(p)
	if err != nil {
		return Result{}, err
	}
	interp := r.Interpreters
	if interp == nil {
		interp = DefaultInterpreters
	}
	argv, ok := interp[p.Language]
	if !ok {
		return Result{}, invalid("language %q is not installed here", p.Language)
	}
	dir, err := os.MkdirTemp(r.Dir, "run-")
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	main := MainFiles[p.Language]
	if err := os.WriteFile(filepath.Join(dir, main), []byte(p.Code), 0o600); err != nil {
		return Result{}, err
	}
	for name, body := range p.Files {
		f := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			return Result{}, err
		}
		if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
			return Result{}, err
		}
	}

	rctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, argv[0], append(argv[1:], main)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + dir, "TMPDIR=" + dir, "LANG=C.UTF-8"}
	cmd.Stdin = bytes.NewReader([]byte(p.Stdin))
	stdout, stderr := &capped{n: p.MaxOutput}, &capped{n: p.MaxOutput}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// Kill the whole process group, so children the program started die
	// with it at the timeout.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second

	start := time.Now()
	err = cmd.Run()
	res := Result{
		Stdout: stdout.String(), Stderr: stderr.String(),
		Truncated:  stdout.cut || stderr.cut,
		DurationMs: time.Since(start).Milliseconds(),
	}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	if rctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		res.TimedOut = true
		if res.ExitCode == 0 {
			res.ExitCode = -1
		}
		return res, nil
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) && !errors.Is(err, exec.ErrWaitDelay) {
		return res, fmt.Errorf("start %s: %w", argv[0], err)
	}
	return res, nil
}

// capped keeps the first n bytes written to it and drops the rest, so a
// program printing forever cannot fill the executor's memory.
type capped struct {
	buf bytes.Buffer
	n   int
	cut bool
}

func (c *capped) Write(b []byte) (int, error) {
	if room := c.n - c.buf.Len(); room < len(b) {
		c.cut = true
		if room > 0 {
			c.buf.Write(b[:room])
		}
		return len(b), nil
	}
	return c.buf.Write(b)
}

func (c *capped) String() string {
	s := c.buf.String()
	if !c.cut {
		return s
	}
	// The cut may have split a rune: drop its first bytes.
	for i := len(s) - 1; i >= 0 && i >= len(s)-utf8.UTFMax; i-- {
		if utf8.RuneStart(s[i]) {
			if !utf8.FullRuneInString(s[i:]) {
				s = s[:i]
			}
			break
		}
	}
	return s
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
