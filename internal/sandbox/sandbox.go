// Package sandbox runs code that agents write, away from the agent (issue
// #243, ADR-0012). Server is an MCP server with one tool, run_code, that
// agents reach through the tool proxy like any other MCP tool, so every
// call is already authenticated and decided by the rules engine. Server
// checks the program against its Limits and hands it to a Backend, which
// runs it somewhere isolated: one Agent Sandbox pod per run in a cluster,
// or a plain executor for local development.
//
// A program that fails is a result, not an error: its exit code and
// stderr go back to the model so it can fix the code.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Language is what a program is written in.
type Language string

// Languages the sandbox image runs.
const (
	Python     Language = "python"
	JavaScript Language = "javascript"
	Shell      Language = "bash"
)

// Languages lists the supported languages, in the order the tool shows them.
var Languages = []Language{Python, JavaScript, Shell}

// Program is one run: the code, what it reads on stdin, extra files in its
// working directory, and how long it may take.
type Program struct {
	Language Language          `json:"language"`
	Code     string            `json:"code"`
	Stdin    string            `json:"stdin,omitempty"`
	Files    map[string]string `json:"files,omitempty"`
	// Timeout bounds the run's wall-clock time.
	Timeout time.Duration `json:"timeoutNanos"`
	// MaxOutput caps stdout and stderr, each, in bytes.
	MaxOutput int `json:"maxOutput"`
}

// Result is how a run ended.
type Result struct {
	ExitCode int    `json:"exitCode"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	// Truncated is set when stdout or stderr was cut at the output cap.
	Truncated bool `json:"truncated,omitempty"`
	// TimedOut is set when the run was killed at its timeout.
	TimedOut   bool  `json:"timedOut,omitempty"`
	DurationMs int64 `json:"durationMs"`
}

// Backend runs one program somewhere isolated. An error means the program
// could not be run; a program that ran and failed is a Result.
type Backend interface {
	Run(ctx context.Context, p Program) (Result, error)
}

// Limits bound what one call may ask for. Zero fields take the defaults.
type Limits struct {
	// MaxCode is the largest program, in bytes.
	MaxCode int
	// MaxFiles is the most extra files, and MaxFileBytes their total size.
	MaxFiles     int
	MaxFileBytes int
	// DefaultTimeout applies when a call names none; MaxTimeout caps it.
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
	// MaxOutput caps stdout and stderr, each, in bytes.
	MaxOutput int
	// MaxConcurrent is how many runs may be in flight at once; more wait.
	MaxConcurrent int
}

// Defaults are the limits used when a field is zero.
var Defaults = Limits{
	MaxCode:        64 << 10,
	MaxFiles:       16,
	MaxFileBytes:   1 << 20,
	DefaultTimeout: 30 * time.Second,
	MaxTimeout:     120 * time.Second,
	MaxOutput:      64 << 10,
	MaxConcurrent:  8,
}

func (l Limits) withDefaults() Limits {
	d := Defaults
	pick := func(v, def int) int {
		if v > 0 {
			return v
		}
		return def
	}
	pickD := func(v, def time.Duration) time.Duration {
		if v > 0 {
			return v
		}
		return def
	}
	return Limits{
		MaxCode:        pick(l.MaxCode, d.MaxCode),
		MaxFiles:       pick(l.MaxFiles, d.MaxFiles),
		MaxFileBytes:   pick(l.MaxFileBytes, d.MaxFileBytes),
		DefaultTimeout: min(pickD(l.DefaultTimeout, d.DefaultTimeout), pickD(l.MaxTimeout, d.MaxTimeout)),
		MaxTimeout:     pickD(l.MaxTimeout, d.MaxTimeout),
		MaxOutput:      pick(l.MaxOutput, d.MaxOutput),
		MaxConcurrent:  pick(l.MaxConcurrent, d.MaxConcurrent),
	}
}

// ErrInvalid marks a program refused before it ran.
var ErrInvalid = errors.New("invalid program")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Check validates a program against the limits, fills in its timeout and
// output cap, and returns it. The executor calls it too, so a program is
// checked again where it runs.
func (l Limits) Check(p Program) (Program, error) {
	l = l.withDefaults()
	if !slices.Contains(Languages, p.Language) {
		return p, invalid("language %q: use one of %v", p.Language, Languages)
	}
	if strings.TrimSpace(p.Code) == "" {
		return p, invalid("code is empty")
	}
	if len(p.Code) > l.MaxCode {
		return p, invalid("code is %d bytes; at most %d", len(p.Code), l.MaxCode)
	}
	if len(p.Stdin) > l.MaxFileBytes {
		return p, invalid("stdin is %d bytes; at most %d", len(p.Stdin), l.MaxFileBytes)
	}
	if len(p.Files) > l.MaxFiles {
		return p, invalid("%d files; at most %d", len(p.Files), l.MaxFiles)
	}
	total := 0
	for name, body := range p.Files {
		if err := FileName(name); err != nil {
			return p, err
		}
		total += len(body)
	}
	if total > l.MaxFileBytes {
		return p, invalid("files total %d bytes; at most %d", total, l.MaxFileBytes)
	}
	switch {
	case p.Timeout < 0:
		return p, invalid("timeout is negative")
	case p.Timeout == 0:
		p.Timeout = l.DefaultTimeout
	case p.Timeout > l.MaxTimeout:
		return p, invalid("timeout %s; at most %s", p.Timeout, l.MaxTimeout)
	}
	if p.MaxOutput <= 0 || p.MaxOutput > l.MaxOutput {
		p.MaxOutput = l.MaxOutput
	}
	return p, nil
}

// MainFiles are the names the program itself is written to, by language.
// Extra files may not use them.
var MainFiles = map[Language]string{Python: "main.py", JavaScript: "main.js", Shell: "main.sh"}

// FileName checks the name of an extra file: a relative path inside the
// working directory, not one of the main files.
func FileName(name string) error {
	if name == "" || !utf8.ValidString(name) || strings.ContainsAny(name, "\x00\\") {
		return invalid("file name %q", name)
	}
	if path.IsAbs(name) || path.Clean(name) != name || name == "." || strings.HasPrefix(name, "../") || name == ".." {
		return invalid("file name %q must be a clean relative path", name)
	}
	for _, m := range MainFiles {
		if name == m {
			return invalid("file name %q is where the program is written", name)
		}
	}
	return nil
}

// Clip cuts s to at most n bytes on a rune boundary and says whether it did.
func Clip(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	// Back up to the start of the rune that straddles the cut.
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}
