package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func need(t *testing.T, bins ...string) {
	t.Helper()
	for _, b := range bins {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
}

func runner(t *testing.T) *Runner {
	t.Helper()
	return &Runner{Dir: t.TempDir()}
}

func TestRunnerLanguages(t *testing.T) {
	cases := []struct {
		lang Language
		bin  string
		code string
	}{
		{Python, "python3", "import sys\nprint(open('data/in.txt').read().strip() + sys.stdin.read())"},
		{JavaScript, "node", "const fs=require('fs');console.log(fs.readFileSync('data/in.txt','utf8').trim()+fs.readFileSync(0,'utf8'))"},
		{Shell, "bash", "echo \"$(cat data/in.txt)$(cat)\""},
	}
	for _, c := range cases {
		t.Run(string(c.lang), func(t *testing.T) {
			need(t, c.bin)
			res, err := runner(t).Run(context.Background(), Program{Language: c.lang, Code: c.code, Stdin: "-stdin",
				Files: map[string]string{"data/in.txt": "file\n"}})
			if err != nil {
				t.Fatal(err)
			}
			if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "file-stdin" {
				t.Fatalf("%+v", res)
			}
		})
	}
}

func TestRunnerFailureIsAResult(t *testing.T) {
	need(t, "python3")
	res, err := runner(t).Run(context.Background(), Program{Language: Python, Code: "raise ValueError('nope')"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 1 || !strings.Contains(res.Stderr, "ValueError: nope") {
		t.Fatalf("%+v", res)
	}
}

func TestRunnerTimeoutKillsChildren(t *testing.T) {
	need(t, "bash")
	r := runner(t)
	start := time.Now()
	// The child keeps stdout open; killing only bash would hang Wait.
	res, err := r.Run(context.Background(), Program{Language: Shell, Code: "echo started; sleep 30 & sleep 30", Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.ExitCode == 0 || !strings.Contains(res.Stdout, "started") {
		t.Fatalf("%+v", res)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %s to stop", d)
	}
}

func TestRunnerCapsOutputAndCleansUp(t *testing.T) {
	need(t, "python3")
	r := runner(t)
	res, err := r.Run(context.Background(), Program{Language: Python, Code: "print('é' * 100000)", MaxOutput: 9})
	if err != nil {
		t.Fatal(err)
	}
	// 9 bytes hold four 2-byte runes; the split fifth is dropped.
	if !res.Truncated || res.Stdout != "éééé" {
		t.Fatalf("%q truncated %v", res.Stdout, res.Truncated)
	}
	left, _ := os.ReadDir(r.Dir)
	if len(left) != 0 {
		t.Fatalf("run directories left behind: %v", left)
	}
}

func TestRunnerEnvironmentIsClean(t *testing.T) {
	need(t, "bash")
	t.Setenv("FLYERBASE_SECRET", "leak")
	res, err := runner(t).Run(context.Background(), Program{Language: Shell, Code: "env"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, "leak") {
		t.Fatalf("executor environment reached the program: %s", res.Stdout)
	}
}

func TestRunnerHTTP(t *testing.T) {
	need(t, "bash")
	r := runner(t)
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()
	e := Executor{URL: srv.URL}
	p, _ := Limits{}.Check(Program{Language: Shell, Code: "echo hi"})
	res, err := e.Run(context.Background(), p)
	if err != nil || res.Stdout != "hi\n" {
		t.Fatalf("%+v %v", res, err)
	}
	// The executor checks limits itself and refuses with 400.
	p.Files = map[string]string{"../escape": "x"}
	if _, err := e.Run(context.Background(), p); !errors.Is(err, ErrInvalid) {
		t.Fatalf("escape: %v", err)
	}
	// One run at a time.
	r.mu.Lock()
	resp, err := http.Post(srv.URL+RunPath, "application/json", strings.NewReader(`{}`))
	r.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("busy executor: %d %v", resp.StatusCode, body)
	}
}

func TestRunnerTimeoutKeepsOutput(t *testing.T) {
	need(t, "python3", "node")
	// Each program makes a file once it has printed. On a busy machine an
	// interpreter may not get that far before a short timeout ends. Then it
	// lost no output, and gets more time.
	for lang, code := range map[Language]string{
		Python:     "import time\nprint('before', flush=False)\nopen(%q, 'w').close()\ntime.sleep(60)",
		JavaScript: "console.log('before'); require('fs').writeFileSync(%q, ''); setTimeout(() => {}, 60000)",
	} {
		printed := filepath.Join(t.TempDir(), "printed")
		for timeout := 500 * time.Millisecond; ; timeout *= 2 {
			res, err := runner(t).Run(context.Background(), Program{Language: lang, Code: fmt.Sprintf(code, printed), Timeout: timeout})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(printed); err != nil && timeout < 10*time.Second {
				continue
			}
			if !res.TimedOut || res.Stdout != "before\n" {
				t.Errorf("%s: output printed before the timeout was lost: %+v", lang, res)
			}
			break
		}
	}
}
