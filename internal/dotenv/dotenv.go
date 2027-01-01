// Package dotenv reads .env files the way that Firebase's CLI and Node read them.
package dotenv

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

var nameLike = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Files reads the files one after the other. A later one wins.
func Files(files ...string) (map[string]string, error) {
	out := map[string]string{}
	for _, file := range files {
		b, err := os.ReadFile(file) //nolint:gosec // the caller's own path
		if err != nil {
			return nil, err
		}
		if err := parse(string(b), out); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	return out, nil
}

// parse adds the text's variables to out. A value is never in an error: it may be a
// password.
func parse(text string, out map[string]string) error {
	text = strings.ReplaceAll(strings.TrimPrefix(text, "\ufeff"), "\r\n", "\n")
	for line := 1; text != ""; {
		row, rest, _ := strings.Cut(text, "\n")
		at := line
		line++
		trimmed := strings.TrimSpace(row)
		if trimmed == "" || trimmed[0] == '#' {
			text = rest
			continue
		}
		name, value, ok := strings.Cut(row, "=")
		name = strings.TrimSpace(name)
		if after, cut := strings.CutPrefix(name, "export "); cut {
			name = strings.TrimSpace(after)
		}
		if !ok || !nameLike.MatchString(name) {
			return fmt.Errorf("line %d isn't NAME=value", at)
		}
		value = strings.TrimLeft(value, " \t")
		if value == "" || !strings.ContainsRune("\"'`", rune(value[0])) {
			value, _, _ = strings.Cut(value, "#") // also without a space before it
			out[name] = strings.TrimSpace(value)
			text = rest
			continue
		}
		// A quoted value may have several lines.
		quote := value[0]
		from := text[len(row)-len(value)+1:]
		end := closing(from, quote)
		if end < 0 {
			return fmt.Errorf("line %d: the value of %s has no closing %c", at, name, quote)
		}
		after, next, _ := strings.Cut(from[end+1:], "\n")
		if after = strings.TrimSpace(after); after != "" && after[0] != '#' {
			return fmt.Errorf("line %d: there is something after the value of %s", at, name)
		}
		if value = from[:end]; quote == '"' {
			value = unescape.Replace(value)
		}
		out[name] = value
		line += strings.Count(from[:end], "\n")
		text = next
	}
	return nil
}

var unescape = strings.NewReplacer(`\\`, `\`, `\n`, "\n", `\r`, "\r", `\t`, "\t", `\"`, `"`)

// closing is where the quote ends. In double quotes a backslash keeps the next
// character from ending it.
func closing(s string, quote byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && quote == '"' {
			i++
		} else if s[i] == quote {
			return i
		}
	}
	return -1
}
