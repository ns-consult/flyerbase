package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/preview"
)

const previewUsage = `usage: flyerbase preview plan -pr N -sha SHA -repo URL [-changed FILE] [-all] [-o yaml|json] MANIFEST...

Plans a pull request's preview: a copy of each Function in the manifests
that is built from -repo and whose source path the pull request changes,
named {name}-pr{N}, built from SHA, with no trigger and at most one
instance. It takes no production events or traffic.

  -changed FILE   the changed paths, one per line ('-' for stdin), such as
                  the output of git diff --name-only BASE...HEAD
  -all            preview every Function built from -repo
  -archive URL    build each preview from a .tar.gz of its directory at URL
                  instead of from Git; {name} is the Function, {dir} the last
                  element of its source path
  -o yaml         the Functions, for kubectl apply -f - (default)
  -o json         the plan, with each preview's stable and preview URLs and
                  the trigger to replay (flyerbase replay -trigger)

Tear a preview down with kubectl delete fn -A -l flyerbase.dev/preview=pr-N.`

func previewCmd(args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] != "plan" {
		fmt.Fprintln(os.Stderr, previewUsage)
		return errors.New("missing command")
	}
	fs := flag.NewFlagSet("preview plan", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, previewUsage) }
	pr := fs.Int("pr", 0, "pull request number")
	sha := fs.String("sha", "", "head commit")
	repo := fs.String("repo", "", "repository URL")
	changed := fs.String("changed", "", "file of changed paths")
	all := fs.Bool("all", false, "preview every function")
	archive := fs.String("archive", "", "build from this .tar.gz URL instead of Git ({name}, {dir})")
	out := fs.String("o", "yaml", "yaml or json")
	// Flags may come before or after the manifests.
	var manifests []string
	for rest := args[1:]; ; {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		manifests = append(manifests, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(manifests) == 0 {
		return errors.New("name at least one manifest")
	}
	o := preview.Options{PR: *pr, SHA: *sha, Repo: *repo, All: *all, Archive: *archive}
	if *changed != "" {
		var raw []byte
		var err error
		if *changed == "-" {
			raw, err = io.ReadAll(os.Stdin)
		} else {
			raw, err = os.ReadFile(*changed)
		}
		if err != nil {
			return err
		}
		for _, l := range strings.Split(string(raw), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				o.Changed = append(o.Changed, l)
			}
		}
	}
	var fns []v1alpha1.Function
	for _, m := range manifests {
		raw, err := os.ReadFile(m)
		if err != nil {
			return err
		}
		got, err := preview.Decode(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", m, err)
		}
		fns = append(fns, got...)
	}
	ps, err := preview.Plan(fns, o)
	if err != nil {
		return err
	}
	switch *out {
	case "yaml":
		y, err := preview.Encode(ps)
		if err != nil {
			return err
		}
		_, err = stdout.Write(y)
		return err
	case "json":
		if ps == nil {
			ps = []preview.Preview{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"selector": preview.Selector(*pr), "previews": ps})
	}
	return fmt.Errorf("-o %q: want yaml or json", *out)
}
