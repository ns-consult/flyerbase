package deskcli

import (
	"bytes"
	"errors"
	"flag"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// commandsOf lists the commands that a function of a file has a case for, in its order.
func commandsOf(t *testing.T, file, fn string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	ast.Inspect(f, func(n ast.Node) bool {
		if d, ok := n.(*ast.FuncDecl); ok {
			return d.Name.Name == fn
		}
		if c, ok := n.(*ast.CaseClause); ok {
			for _, x := range c.List {
				if lit, ok := x.(*ast.BasicLit); ok {
					if name, _ := strconv.Unquote(lit.Value); name != "help" && !strings.HasPrefix(name, "-") {
						names = append(names, name)
					}
				}
			}
		}
		return true
	})
	return names
}

// Whoever slips with a command of flyerbase desk, or asks for its help, reads what is about
// that command, and all of that.
func TestDeskHelp(t *testing.T) {
	commands := commandsOf(t, "desk.go", "run")
	if got := deskCommands(); len(got) < 30 || !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(commands))) {
		t.Fatalf("the usage tells of %v, and there are %v", got, commands)
	}
	about := func(args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		if err := newDeskCLI(nil, &out, &errb).run(args); !errors.Is(err, flag.ErrHelp) && !strings.HasPrefix(err.Error(), "flag provided but not defined") || out.Len() != 0 {
			t.Fatalf("%v: %v, stdout %q", args, err, out.String())
		}
		return errb.String()
	}
	const every = "\n\nEvery command takes -config FILE, "
	entries, _, _ := strings.Cut(deskUsage, "\n\nlogin flags:\n")
	of := map[string]int{} // how many commands' help has a line
	for _, name := range commands {
		help := about(name, "-h")
		says, rest, ok := strings.Cut(strings.TrimPrefix(help, "usage: flyerbase desk "+name+" [flags]\n\n"), every)
		if !ok || len(help) > 4000 || !strings.HasPrefix(says, "  "+name+" ") || !strings.HasSuffix(rest, "\n\nflyerbase desk help says what all commands do.\n") {
			t.Errorf("the help of %s is\n%s", name, help)
		}
		if slip := about(name, "-no-such-flag"); slip != "flag provided but not defined: -no-such-flag\n"+help {
			t.Errorf("a slip with %s says\n%s", name, slip)
		}
		says, flags, _ := strings.Cut(says, "\n\n")
		if want := map[bool]string{true: "login flags:\n  -desk URL "}[name == "login"]; !strings.HasPrefix(flags, want) || (flags == "") != (want == "") {
			t.Errorf("the flags of %s are\n%s", name, flags)
		}
		for line := range strings.Lines(says + "\n") {
			of[line]++
		}
	}
	entries += "\n"
	for line := range strings.Lines(entries) {
		if n := strings.Count(entries, line); strings.HasPrefix(line, "  ") && of[line] != n {
			t.Errorf("%d commands' help has the line %q, want %d", of[line], line, n)
		}
	}

	var out, errb bytes.Buffer
	if code := Desk([]string{"say", "-h"}, nil, &out, &errb); code != 0 || out.Len() != 0 || errb.String() != deskHelp("say")+"\n" {
		t.Errorf("help that was asked for exits with %d: %q", code, errb.String())
	}
	names := strings.Join(deskCommands(), ", ") + "; flyerbase desk help says what each does\n"
	for want, args := range map[string][]string{`unknown command "tell": want ` + names + mayBeTooOld: {"tell", "-h"}, "want a command: " + names: nil} {
		errb.Reset()
		if code := Desk(args, nil, &out, &errb); code != 1 || out.Len() != 0 || errb.String() != "flyerbase desk: "+want {
			t.Errorf("%q exits with %d: %q", args, code, errb.String())
		}
	}
	if code := Desk([]string{"help"}, nil, &out, &errb); code != 0 || out.String() != deskUsage+"\n" {
		t.Errorf("flyerbase desk help exits with %d: %q", code, out.String())
	}
}

// The same goes for flyerbase problems.
func TestProblemsHelp(t *testing.T) {
	if got := commandsOf(t, "problems.go", "problemsCmd"); !slices.Equal(got, problemsCommands) {
		t.Fatalf("the usage tells of %v, and there are %v", problemsCommands, got)
	}
	calls, rest, _ := strings.Cut(problemsUsage, "\n\n")
	var all []string
	for _, name := range problemsCommands {
		var out, errb bytes.Buffer
		if code := Problems([]string{name, "-h"}, nil, &out, &errb); code != 0 || out.Len() != 0 {
			t.Errorf("%s -h exits with %d, stdout %q", name, code, out.String())
		}
		parts := strings.Split(errb.String(), "\n\n")
		call := strings.TrimPrefix(parts[0], "usage: ")
		if !strings.HasPrefix(call, "flyerbase problems "+name+" ") || !strings.Contains(calls+"\n", " "+call+"\n") || strings.Contains(call, "\n") ||
			!strings.HasPrefix(parts[1], name+" ") || parts[len(parts)-1] != "flyerbase problems help says what all commands do.\n" {
			t.Errorf("the help of %s is\n%s", name, errb.String())
		}
		all = append(all, parts[1:len(parts)-1]...)
		help := errb.String()
		errb.Reset()
		if code := Problems([]string{name, "-no-such-flag"}, nil, &out, &errb); code != 1 || out.Len() != 0 ||
			errb.String() != "flag provided but not defined: -no-such-flag\n"+help+"flyerbase problems: flag provided but not defined: -no-such-flag\n"+mayBeTooOld {
			t.Errorf("a slip with %s exits with %d, stderr %q", name, code, errb.String())
		}
	}
	if got := strings.Join(all, "\n\n"); got != rest {
		t.Errorf("together, the commands' help says\n%s\nwant\n%s", got, rest)
	}

	var out, errb bytes.Buffer
	if code := Problems([]string{"help"}, nil, &out, &errb); code != 0 || out.String() != problemsUsage+"\n" || errb.Len() != 0 {
		t.Errorf("flyerbase problems help exits with %d: %q, %q", code, out.String(), errb.String())
	}
	out.Reset()
	names := strings.Join(problemsCommands[:6], ", ") + " or beta\n"
	for want, args := range map[string][]string{`unknown command "judge": want ` + names + mayBeTooOld: {"judge"}, "want a subcommand: " + names: nil} {
		want = calls + "\n\nflyerbase problems help says what each does.\nflyerbase problems: " + want
		errb.Reset()
		if code := Problems(args, nil, &out, &errb); code != 1 || out.Len() != 0 || errb.String() != want {
			t.Errorf("%q exits with %d: %q, want %q", args, code, errb.String(), want)
		}
	}
}
