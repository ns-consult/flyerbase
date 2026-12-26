package deskcli

import (
	"fmt"
	"slices"
	"strings"
)

// All that there is to say of flyerbase desk takes 18 KB, and of flyerbase problems 10 KB.
// Whoever asks about one of their commands, or gives it a flag that it doesn't have, gets
// what is about that one alone: agents make such slips too, and pay for every word that a
// command prints.

// deskHelp is what deskUsage says of one command: the entries under its name, its flags if
// they have a list of their own, and what goes for all commands. It is all of deskUsage if
// that has no such command.
func deskHelp(name string) string {
	var out, flags []string
	var every string
	of := "" // the command whose entry a line is in
	for _, part := range strings.Split(deskUsage, "\n\n") {
		lines := strings.Split(part, "\n")
		switch {
		case lines[0] == name+" flags:":
			flags = lines
		case strings.HasPrefix(part, "Every command takes "):
			every = part
		default:
			for _, line := range lines {
				if of = entryOf(line, of); of == name {
					out = append(out, line)
				}
			}
		}
	}
	if len(out) == 0 {
		return deskUsage
	}
	if flags != nil {
		out = append(append(out, ""), flags...)
	}
	return fmt.Sprintf("usage: flyerbase desk %s [flags]\n\n%s\n\n%s\n\nflyerbase desk help says what all commands do.", name, strings.Join(out, "\n"), every)
}

// entryOf is the command that a line of deskUsage is about, which was one that the line
// before it was about. An entry begins with its command, two spaces in, and what it says
// stands below each other further in.
func entryOf(line, was string) string {
	switch {
	case strings.HasPrefix(line, "   "):
		return was
	case strings.HasPrefix(line, "  "):
		return strings.Fields(line)[0]
	}
	return ""
}

// deskCommands are the commands that deskUsage has an entry for, in its order.
func deskCommands() []string {
	entries, _, _ := strings.Cut(deskUsage, "\n\nlogin flags:\n")
	var names []string
	for line := range strings.Lines(entries) {
		if name := entryOf(line, ""); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// problemsCommands are the commands of flyerbase problems.
var problemsCommands = []string{"check", "add-tests", "pin", "spec-check", "weak-spots", "task", "beta"}

// problemsHelp is what problemsUsage says of one command: how to call it, and the
// paragraphs from the one that begins with its name to the next command's.
func problemsHelp(name string) string {
	var out []string
	of := ""
	calls, rest, _ := strings.Cut(problemsUsage, "\n\n")
	for _, part := range strings.Split(rest, "\n\n") {
		if first := strings.Fields(part)[0]; slices.Contains(problemsCommands, first) {
			of = first
		}
		if of == name {
			out = append(out, part)
		}
	}
	for line := range strings.Lines(calls) {
		if call := strings.TrimSpace(strings.TrimPrefix(line, "usage:")); strings.HasPrefix(call, "flyerbase problems "+name+" ") {
			out = slices.Insert(out, 0, "usage: "+call)
		}
	}
	return strings.Join(append(out, "flyerbase problems help says what all commands do."), "\n\n")
}
