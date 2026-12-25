// Package claudecode counts the tokens that a session of Claude Code has taken, from the
// files that Claude Code keeps of it on the same machine.
//
// Claude Code says where these files are, and that what is in them can change with any
// release (https://code.claude.com/docs/en/sessions#where-transcripts-are-stored). So a
// count is best effort: a caller has to do without one, and it can be too low, since some
// releases don't write down all that the model wrote.
package claudecode

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Session is one session on this machine.
type Session struct {
	// ID is what Claude Code calls it, and Dir where it keeps its own files.
	ID, Dir string
}

// SessionEnv is the variable in which Claude Code tells the programs that it starts for
// an agent which session they run in.
const SessionEnv = "CLAUDE_CODE_SESSION_ID"

// sessionID is the form of a session's id, which is also the name of a file.
var sessionID = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z-]{7,63}$`)

// Current is the session that this program runs in, if it is one that Claude Code started
// for an agent.
func Current(getenv func(string) string) (Session, bool) {
	s := Session{ID: getenv(SessionEnv), Dir: getenv("CLAUDE_CONFIG_DIR")}
	if !sessionID.MatchString(s.ID) {
		return Session{}, false
	}
	if s.Dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Session{}, false
		}
		s.Dir = filepath.Join(home, ".claude")
	}
	return s, true
}

// Kept says whether there is a file of the session, which Claude Code begins with the first
// message to it. A person can have it keep none.
func (s Session) Kept() bool {
	projects, err := os.ReadDir(filepath.Join(s.Dir, "projects"))
	return err == nil && slices.ContainsFunc(projects, func(p os.DirEntry) bool {
		_, err := os.Stat(filepath.Join(s.Dir, "projects", p.Name(), s.ID+".jsonl"))
		return err == nil
	})
}

// Spent is how many tokens the session has taken since then, with its subagents and with
// other sessions of the same agent, by their ids: what the model read for the first time,
// what went into its cache, and what it wrote. What it read again from the cache isn't in
// it. It is 0 if the files say nothing of that.
func (s Session) Spent(since time.Time, others ...string) (int64, error) {
	// Each directory in there is named after one that sessions started in.
	projects, err := os.ReadDir(filepath.Join(s.Dir, "projects"))
	if err != nil {
		return 0, none(err)
	}
	answers := map[string]usage{}
	for _, p := range projects {
		for _, id := range append([]string{s.ID}, others...) {
			if p.Type().IsRegular() || !sessionID.MatchString(id) {
				continue
			}
			name := filepath.Join(s.Dir, "projects", p.Name(), id)
			if err := read(name+".jsonl", since, answers); none(err) != nil {
				return 0, err
			}
			err := filepath.WalkDir(filepath.Join(name, "subagents"), func(path string, e fs.DirEntry, err error) error {
				if err != nil || !e.Type().IsRegular() || !strings.HasSuffix(path, ".jsonl") {
					return err
				}
				return read(path, since, answers)
			})
			if none(err) != nil {
				return 0, err
			}
		}
	}
	var n int64
	for _, u := range answers {
		n += u.Input + u.Cached + u.Output
	}
	return n, nil
}

// none takes it as no error that something isn't there.
func none(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// usage is what one answer of the model took.
type usage struct {
	Input  int64 `json:"input_tokens"`
	Cached int64 `json:"cache_creation_input_tokens"`
	Output int64 `json:"output_tokens"`
}

// read adds the answers in a file since then to those that are known already, by their
// ids. The same one can be on several lines, one for each part of it, and in several files,
// such as after a session was continued as another. Its counts only grow.
func read(name string, since time.Time, answers map[string]usage) error {
	f, err := os.Open(name) //nolint:gosec // a file of the caller's own session, whose id has no path in it
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	for r := bufio.NewReaderSize(f, 1<<16); ; {
		line, err := r.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if bytes.Contains(line, []byte(`"usage"`)) {
			var e struct {
				Type      string    `json:"type"`
				Timestamp time.Time `json:"timestamp"`
				Message   struct {
					ID    string `json:"id"`
					Usage usage  `json:"usage"`
				} `json:"message"`
			}
			// The last line can be half written yet.
			if json.Unmarshal(line, &e) == nil && e.Type == "assistant" && e.Message.ID != "" && !e.Timestamp.Before(since) {
				had, now := answers[e.Message.ID], e.Message.Usage
				answers[e.Message.ID] = usage{max(had.Input, now.Input), max(had.Cached, now.Cached), max(had.Output, now.Output)}
			}
		}
		if err != nil {
			return nil
		}
	}
}
