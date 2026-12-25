package claudecode

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	id     = "0f6e2c1a-5b7d-4e1f-9a3c-2d4b6a8c0e1f"
	before = "7d1c9a42-0e3b-4f58-8c6d-1a2b3c4d5e6f" // a session of the same agent
)

var began = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

// answer is a line of a session's file with a part of one of the model's answers, some
// minutes after the work began.
func answer(message string, minutes int, input, cached, again, output int64) string {
	return fmt.Sprintf(`{"parentUuid":"p","isSidechain":false,"sessionId":%q,"type":"assistant","timestamp":%q,"requestId":"r",`+
		`"message":{"id":%q,"role":"assistant","content":[{"type":"text","text":"It says \"usage\"."}],"stop_reason":null,`+
		`"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"cache_creation":{"ephemeral_5m_input_tokens":0},"output_tokens":%d,"service_tier":"standard"}}}`+"\n",
		id, began.Add(time.Duration(minutes)*time.Minute).Format("2006-01-02T15:04:05.000Z"), message, input, cached, again, output)
}

// keep writes files of a session, by their names under projects.
func keep(t *testing.T, files map[string]string) Session {
	t.Helper()
	s := Session{ID: id, Dir: t.TempDir()}
	for name, body := range files {
		name = filepath.Join(s.Dir, "projects", name)
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// A session takes what is new to the model, and what its subagents take, each answer once.
func TestSpent(t *testing.T) {
	user := `{"type":"user","timestamp":"2026-12-25T12:30:00.000Z","message":{"id":"m9","role":"user","usage":{"input_tokens":5}}}` + "\n"
	for name, c := range map[string]struct {
		files map[string]string
		want  int64
		fails bool
	}{
		"nothing of it": {files: map[string]string{"-home-al/other.jsonl": answer("m1", 1, 10, 200, 3000, 40)}},
		"an answer":     {files: map[string]string{"-home-al/" + id + ".jsonl": answer("m1", 1, 10, 200, 3000, 40)}, want: 250},
		"since then": {files: map[string]string{"-home-al/" + id + ".jsonl": answer("m1", -1, 10, 200, 3000, 40) +
			answer("m2", 0, 1, 20, 3000, 4) + answer("m3", 30, 2, 30, 3000, 5)}, want: 62},
		"one answer in parts": {files: map[string]string{"-home-al/" + id + ".jsonl": answer("m1", 1, 10, 200, 3000, 1) +
			answer("m1", 1, 10, 200, 3000, 40) + answer("m1", 2, 10, 200, 3000, 7)}, want: 250},
		"with its subagents": {files: map[string]string{"-home-al/" + id + ".jsonl": answer("m1", 1, 10, 200, 3000, 40),
			"-home-al/" + id + "/subagents/agent-1.jsonl":                answer("m2", 1, 1, 20, 0, 4),
			"-home-al/" + id + "/subagents/deeper/agent-2.jsonl":         answer("m3", 1, 2, 30, 0, 5),
			"-home-al/" + id + "/subagents/agent-1.meta.json":            answer("m4", 1, 1000, 0, 0, 0),
			"-home-al/" + id + "/tool-results/agent-1.jsonl":             answer("m5", 1, 1000, 0, 0, 0),
			"-home-al/another-session-of-theirs/subagents/agent-3.jsonl": answer("m6", 1, 1000, 0, 0, 0)}, want: 312},
		"in two places": {files: map[string]string{"-home-al/" + id + ".jsonl": answer("m1", 1, 10, 200, 3000, 40),
			"-home-al-app/" + id + ".jsonl": answer("m1", 1, 10, 200, 3000, 40) + answer("m2", 1, 1, 20, 0, 4)}, want: 275},
		"among other lines": {files: map[string]string{"-home-al/" + id + ".jsonl": user + "\n" + `{"usage":"of what?"}` + "\n" + `not "usage"` + "\n" +
			strings.Repeat("x", 1<<17) + "\n" + answer("m1", 1, 10, 200, 3000, 40) + `{"type":"assistant","message":{"id":"m2","usage":{"input_tok`}, want: 250},
		"beside something else": {files: map[string]string{"notes.txt": "Projects.", "-home-al/" + id + ".jsonl": answer("m1", 1, 10, 200, 3000, 40)}, want: 250},
		"out of its place":      {files: map[string]string{"../notes.jsonl": answer("m1", 1, 1000, 0, 0, 0), "-home-al/" + id + ".jsonl": answer("m2", 1, 10, 200, 3000, 40)}, want: 250},
		"without ids":           {files: map[string]string{"-home-al/" + id + ".jsonl": answer("", 1, 10, 200, 3000, 40) + answer("", 2, 1, 20, 0, 4)}},
		"in another form":       {files: map[string]string{"-home-al/" + id + ".jsonl": strings.ReplaceAll(answer("m1", 1, 10, 200, 3000, 40), "_tokens", "Tokens")}},
		"with one before it": {files: map[string]string{"-home-al/" + id + ".jsonl": answer("m1", 1, 10, 200, 3000, 40) + answer("m2", 3, 1, 20, 0, 4),
			"-home-al/" + before + ".jsonl":                   answer("m1", 1, 10, 200, 3000, 40),
			"-home-al/" + before + "/subagents/agent-1.jsonl": answer("m3", 1, 2, 30, 0, 5)}, want: 312},
		"that can't be read": {files: map[string]string{"-home-al/" + id + ".jsonl": answer("m1", 1, 10, 200, 3000, 40),
			"-home-al/" + before + ".jsonl/a-directory": ""}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := keep(t, c.files)
			got, err := s.Spent(began, before, "../../notes")
			if (err != nil) != c.fails || got != c.want {
				t.Errorf("took %d, %v; want %d", got, err, c.want)
			}
			if _, want := c.files["-home-al/"+id+".jsonl"]; s.Kept() != want {
				t.Errorf("there is a file of it: %t, want %t", s.Kept(), want)
			}
		})
	}
}

// Only a program that Claude Code started for an agent is in a session, and an id that
// isn't one names no other file.
func TestCurrent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for name, c := range map[string]struct {
		env  map[string]string
		want Session
	}{
		"none":              {},
		"one":               {env: map[string]string{"CLAUDE_CODE_SESSION_ID": id}, want: Session{ID: id, Dir: filepath.Join(home, ".claude")}},
		"in another place":  {env: map[string]string{"CLAUDE_CODE_SESSION_ID": id, "CLAUDE_CONFIG_DIR": "/srv/a"}, want: Session{ID: id, Dir: "/srv/a"}},
		"a path":            {env: map[string]string{"CLAUDE_CODE_SESSION_ID": "../../etc/passwd"}},
		"a pattern":         {env: map[string]string{"CLAUDE_CODE_SESSION_ID": "????????????"}},
		"too short for one": {env: map[string]string{"CLAUDE_CODE_SESSION_ID": "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := Current(func(k string) string { return c.env[k] })
			if got != c.want || ok != (c.want.ID != "") {
				t.Errorf("got %+v, %v; want %+v", got, ok, c.want)
			}
		})
	}
}
