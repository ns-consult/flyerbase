// Package localstack starts the whole of Flyerbase on one machine with one command, as
// an app's own tests would, and holds what that costs (docs/local-stack.md).
package localstack

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// stack is one flyerbase-emulator with all that it starts.
type stack struct {
	t          *testing.T
	data, auth string
	took       time.Duration // until it was ready
	tmp        string

	cmd    *exec.Cmd
	ended  chan struct{}
	mu     sync.Mutex
	stderr bytes.Buffer
}

func (s *stack) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stderr.Write(p)
}

func (s *stack) log() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stderr.String()
}

func start(t *testing.T, emulator, function string) *stack {
	t.Helper()
	s := &stack{t: t, tmp: t.TempDir(), ended: make(chan struct{})}
	args := []string{"-addr", "127.0.0.1:0", "-auth", "127.0.0.1:0", "-rules", "rules", "-types", "notes=Note,seen=Seen",
		"-functions", "functions"}
	for _, name := range []string{"on-note", "on-file", "send-email", "on-signed-up"} {
		args = append(args, "-function", name+"=exec "+function)
	}
	if pg := os.Getenv("FLYERBASE_TEST_PG"); pg != "" {
		args = append(args, "-pg", pg)
	}
	s.cmd = exec.Command(emulator, args...)
	s.cmd.Env = append(os.Environ(), "TMPDIR="+s.tmp)
	s.cmd.Stderr = s
	out, err := s.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	go func() {
		defer close(s.ended)
		first := true
		for sc := bufio.NewScanner(out); sc.Scan(); {
			line := sc.Text()
			if first {
				s.data, first = line, false
			}
			if u, ok := strings.CutPrefix(line, "export FLYERBASE_AUTH_URL="); ok {
				s.auth = u
			}
			if strings.HasPrefix(line, "ready:") {
				s.took = time.Since(began)
				close(ready)
			}
		}
		_ = s.cmd.Wait()
	}()
	t.Cleanup(func() { s.stop() })
	select {
	case <-ready:
	case <-s.ended:
		t.Fatalf("the stack ended before it was ready:\n%s", s.log())
	case <-time.After(3 * time.Minute):
		t.Fatalf("the stack isn't ready after three minutes:\n%s", s.log())
	}
	return s
}

func (s *stack) stop() {
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-s.ended:
	case <-time.After(30 * time.Second):
		s.t.Errorf("the stack didn't stop within 30 s:\n%s", s.log())
		_ = s.cmd.Process.Kill()
		<-s.ended
	}
}

// call sends body as JSON, or as it is if it is a string, and reads the answer.
func (s *stack) call(method, url, token string, body, out any) int {
	s.t.Helper()
	var b []byte
	kind := "application/json"
	if text, ok := body.(string); ok {
		b, kind = []byte(text), "text/plain"
	} else if body != nil {
		b, _ = json.Marshal(body)
	}
	req, err := http.NewRequestWithContext(s.t.Context(), method, url, bytes.NewReader(b))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", kind)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v\n%s", method, url, err, s.log())
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal(raw, out); err != nil {
			s.t.Fatalf("%s %s: %v in %s", method, url, err, raw)
		}
	}
	if resp.StatusCode >= 300 {
		s.t.Logf("%s %s: %d %s", method, strings.TrimPrefix(url, s.data), resp.StatusCode, bytes.TrimSpace(raw))
	}
	return resp.StatusCode
}

func (s *stack) signIn(who map[string]any) (token string) {
	s.t.Helper()
	var t struct {
		Token string `json:"access_token"`
	}
	if got := s.call("POST", s.auth+"/_emulator/signIn", "", who, &t); got != 200 {
		s.t.Fatalf("sign in as %v: %d", who, got)
	}
	return t.Token
}

// within asks until want is there.
func (s *stack) within(d time.Duration, what string, want int, ask func() int) {
	s.t.Helper()
	got := 0
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if got = ask(); got == want {
			return
		}
	}
	s.t.Fatalf("%s: %d after %s, want %d\n%s", what, got, d, want, s.log())
}

// TestStack does what an app's end-to-end tests do, on two stacks at once.
func TestStack(t *testing.T) {
	if testing.Short() {
		t.Skip("starts two whole stacks")
	}
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	if os.Getenv("FLYERBASE_TEST_PG") == "" && os.Geteuid() == 0 {
		t.Skip("Postgres refuses to run as root")
	}
	emulator, function := built(t, "FLYERBASE_EMULATOR", "../../cmd/flyerbase-emulator"), built(t, "FLYERBASE_STACK_FUNCTION", "./function")
	a := start(t, emulator, function)
	watch := a.watchMemory()

	ana := a.signIn(map[string]any{"uid": "ana", "email": "ana@example.com"})
	note, seen := a.data+"/v1/documents/notes/n1", a.data+"/v1/documents/seen/"
	if got := a.call("POST", note, ana, map[string]any{"owner": "ana", "text": "hello"}, nil); got != 201 && got != 200 {
		t.Fatalf("write a note: %d", got)
	}
	reads := func(id string) func() int { return func() int { return a.call("GET", seen+id, ana, nil, nil) } }
	a.within(20*time.Second, "the note's function", 200, reads("on-note-n1"))

	object := "/v1/buckets/uploads/objects/users/ana/hello.txt"
	if got := a.upload(object, ana, "hello"); got >= 300 {
		t.Fatalf("upload: %d", got)
	}
	a.within(20*time.Second, "the file's function", 200, reads("on-file-hello.txt"))

	// The same token does more once an administrator has given ana the role.
	enqueue := func() int {
		return a.call("POST", a.data+"/v1/queues/emails/tasks", ana, map[string]any{"data": map[string]string{"to": "bo"}}, nil)
	}
	if got := enqueue(); got != 403 {
		t.Fatalf("enqueue without the role: %d", got)
	}
	admin := a.signIn(map[string]any{"workload": "emulator-admin"})
	if got := a.call("POST", a.auth+"/v1/accounts:setClaims", admin, map[string]any{"uid": "ana", "roles": []string{"worker"}}, nil); got >= 300 {
		t.Fatalf("setClaims: %d", got)
	}
	a.within(10*time.Second, "enqueue with the role", 201, enqueue)
	a.within(20*time.Second, "the queue's function", 200, reads("send-email-bo"))

	if got := a.call("POST", a.data+"/v1/topics/signed-up/messages", ana, map[string]any{"json": map[string]string{"plan": "pro"}}, nil); got >= 300 {
		t.Fatalf("publish: %d", got)
	}
	a.within(20*time.Second, "the topic's function", 200, reads("on-signed-up-signed-up"))

	// Somebody else on this machine starts a stack of their own.
	b := start(t, emulator, function)
	bAna := b.signIn(map[string]any{"uid": "ana", "roles": []string{"worker"}})
	if got := b.call("GET", b.data+"/v1/documents/notes/n1", bAna, nil, nil); got != 404 && got != 403 {
		t.Errorf("the other stack has the first one's note: %d", got)
	}
	if got := b.call("GET", b.data+object, bAna, nil, nil); got != 404 {
		t.Errorf("the other stack has the first one's file: %d", got)
	}
	if got := b.call("GET", b.data+"/v1/documents/seen/on-note-n1", ana, nil, nil); got == 200 {
		t.Error("the other stack has what the first one's functions wrote")
	}
	if got := b.call("POST", b.data+"/v1/documents/notes/n2", bAna, map[string]any{"owner": "ana", "text": "mine"}, nil); got >= 300 {
		t.Fatalf("write to the other stack: %d", got)
	}
	b.within(20*time.Second, "the other stack's function", 200, func() int { return b.call("GET", b.data+"/v1/documents/seen/on-note-n2", bAna, nil, nil) })
	if got := reads("on-note-n2")(); got != 404 {
		t.Errorf("the first stack saw the other one's note: %d", got)
	}

	most := watch()
	t.Logf("ready after %.1f s and %.1f s; the first stack took at most %d MB", a.took.Seconds(), b.took.Seconds(), most>>20)
	budget(t, "FLYERBASE_STACK_SECONDS", "seconds until it is ready", int64(a.took.Seconds()))
	budget(t, "FLYERBASE_STACK_MB", "MB of memory", most>>20)

	for name, s := range map[string]*stack{"the first": a, "the other": b} {
		pids := s.processes()
		if len(pids) < 5 {
			t.Errorf("%s stack has %d processes, want itself and four functions at least", name, len(pids))
		}
		s.stop()
		for pid := range pids {
			if gone := waitGone(pid); !gone {
				t.Errorf("%s stack left process %d: %s", name, pid, commandLine(pid))
			}
		}
		if left, err := os.ReadDir(s.tmp); err != nil || len(left) > 0 {
			t.Errorf("%s stack left files: %v %v", name, left, err)
		}
	}
}

// TestFunctionThatDoesNotStart ends the emulator and says which one it is.
func TestFunctionThatDoesNotStart(t *testing.T) {
	pg := os.Getenv("FLYERBASE_TEST_PG")
	if testing.Short() || pg == "" {
		t.Skip("needs FLYERBASE_TEST_PG")
	}
	emulator := built(t, "FLYERBASE_EMULATOR", "../../cmd/flyerbase-emulator")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, emulator, "-addr", "127.0.0.1:0", "-pg", pg, "-rules", "rules", "-types", "notes=Note,seen=Seen",
		"-functions", "functions", "-function", "on-note=echo no such module; exit 3").CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || ctx.Err() != nil {
		t.Fatalf("want it to end with an error: %v\n%s", err, out)
	}
	for _, want := range []string{"[on-note] no such module", "function on-note: its program ended (exit status 3)"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("it doesn't say %q:\n%s", want, out)
		}
	}
}

func (s *stack) upload(object, token, text string) int {
	s.t.Helper()
	return s.call("PUT", s.data+object, token, text, nil)
}

// built is the program that the variable names, or one made now.
func built(t *testing.T, variable, dir string) string {
	t.Helper()
	if p := os.Getenv(variable); p != "" {
		return p
	}
	bin := filepath.Join(t.TempDir(), "program")
	if out, err := exec.Command("go", "build", "-o", bin, dir).CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", dir, err, out)
	}
	return bin
}

func budget(t *testing.T, variable, what string, got int64) {
	t.Helper()
	if most, err := strconv.ParseInt(os.Getenv(variable), 10, 64); err == nil && got > most {
		t.Errorf("%d %s, and %s allows %d", got, what, variable, most)
	}
}

// watchMemory adds up the memory of all the stack's processes a few times a
// second. What it returns ends that and gives the most it was, in bytes.
func (s *stack) watchMemory() func() int64 {
	end, done := make(chan struct{}), make(chan struct{})
	var most int64
	go func() {
		defer close(done)
		for {
			var sum int64
			for pid := range s.processes() {
				sum += proportional(pid)
			}
			most = max(most, sum)
			select {
			case <-end:
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	return func() int64 { close(end); <-done; return most }
}

// proportional is a process's memory, with its share of what others use too.
func proportional(pid int) int64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	if err != nil {
		return 0 // it has ended
	}
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "Pss:" {
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}

// processes are the emulator, what it started, and its Postgres, which leaves
// its parent but has the stack's directory in its command.
func (s *stack) processes() map[int]bool {
	entries, _ := os.ReadDir("/proc")
	parent := map[int]int{}
	found := map[int]bool{s.cmd.Process.Pid: true}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		// pid (name) state ppid ..., and a name can have anything in it.
		if f := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:])); len(f) > 1 {
			parent[pid], _ = strconv.Atoi(f[1])
		}
		if strings.Contains(commandLine(pid), s.tmp) {
			found[pid] = true
		}
	}
	for more := true; more; {
		more = false
		for pid, of := range parent {
			if found[of] && !found[pid] {
				found[pid], more = true, true
			}
		}
	}
	return found
}

func commandLine(pid int) string {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return strings.ReplaceAll(string(b), "\x00", " ")
}

func waitGone(pid int) bool {
	for range 50 {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}
