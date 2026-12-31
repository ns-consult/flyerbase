package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/localfn"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// functionsTriggersCmd is flyerbase functions triggers.
func functionsTriggersCmd(args []string, usage func(), stdout io.Writer) error {
	flags := flag.NewFlagSet("functions triggers", flag.ContinueOnError)
	flags.Usage = usage
	project := flags.String("project", "demo", "project")
	env := flags.String("env", "dev", "environment")
	urls := map[string]string{}
	flags.Func("url", "where a function answers, as NAME=URL; once for each function", func(s string) error {
		name, addr, ok := strings.Cut(s, "=")
		if !ok || name == "" {
			return errors.New("want NAME=URL, such as thumbnails=http://127.0.0.1:9000")
		}
		if _, twice := urls[name]; twice {
			return fmt.Errorf("function %q has an address already", name)
		}
		if err := localfn.CheckURL(addr); err != nil {
			return fmt.Errorf("function %q: %w", name, err)
		}
		urls[name] = addr
		return nil
	})
	var paths []string
	for {
		if err := flags.Parse(args); err != nil {
			return err
		}
		if flags.NArg() == 0 {
			break
		}
		paths = append(paths, flags.Arg(0))
		args = flags.Args()[1:]
	}
	if len(paths) == 0 {
		return errors.New("give the files or directories that the Function resources are in")
	}
	if _, err := (subject.Scope{Project: *project, Env: *env, Database: "default"}).DocumentPattern("x/{id}"); err != nil {
		return err
	}

	files, err := localfn.Files(paths)
	if err != nil {
		return err
	}
	in := map[string]string{} // the file that each function is in
	triggers := []dispatch.FileTrigger{}
	var left []string
	for _, file := range files {
		fns, err := localfn.Read(file)
		if err != nil {
			return fmt.Errorf("%s: %w", onOneLine(file), err)
		}
		for _, fn := range fns {
			if other, twice := in[fn.Name]; twice {
				return fmt.Errorf("%s: function %q is in %s too, and each needs a name of its own", onOneLine(file), fn.Name, onOneLine(other))
			}
			in[fn.Name] = file
			tr, err := localfn.Trigger(*project, *env, fn, urls[fn.Name])
			switch {
			case err != nil:
				return fmt.Errorf("%s: function %q: %w", onOneLine(file), fn.Name, err)
			case tr == nil:
				left = append(left, fmt.Sprintf("%s has no trigger, so no event wakes it: left out", fn.Name))
			case tr.URL == "":
				left = append(left, fmt.Sprintf("%s has no -url %s=URL: left out", fn.Name, fn.Name))
			default:
				triggers = append(triggers, *tr)
			}
		}
	}
	var unknown []string
	for name := range urls {
		if _, ok := in[name]; !ok {
			unknown = append(unknown, strconv.Quote(name))
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return fmt.Errorf("-url names a function that none of the files has: %s", strings.Join(unknown, ", "))
	}

	slices.SortFunc(triggers, func(a, b dispatch.FileTrigger) int { return strings.Compare(a.Name, b.Name) })
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // an address stays as it was given
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"triggers": triggers}); err != nil {
		return err
	}
	slices.Sort(left)
	for _, l := range left {
		fmt.Fprintln(os.Stderr, l)
	}
	_, err = stdout.Write(out.Bytes())
	return err
}
