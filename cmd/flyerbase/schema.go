package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/docs/schemas"
)

const schemaUsage = `usage: flyerbase schema diff [flags] <old-dir> <new-dir>
       flyerbase schema consumers <file|dir>...

consumers checks the reads of every Function and Agent in the manifests
(YAML files, directories walked; Helm templates skipped): each event type
must have a schema and each field must be in it (docs/events.md#consumers).

diff
Compares two event schema directories laid out like docs/schemas (the base
branch's and this change's). Inside v1 a schema may only gain optional
properties and change its documentation; anything else is breaking.
With -old-goldens and -new-goldens it also replays the base's golden events:
each must still exist unchanged and validate against the new schemas.
Exits 1 on a breaking change or a failed golden.

Flags: -old-goldens DIR -new-goldens DIR`

var errBreaking = errors.New("breaking schema changes")

func schemaCmd(args []string, stdout io.Writer) error {
	if len(args) > 0 && args[0] == "consumers" {
		return consumersCmd(args[1:], stdout)
	}
	if len(args) == 0 || args[0] != "diff" {
		fmt.Fprintln(os.Stderr, schemaUsage)
		return errors.New("unknown command")
	}
	fs := flag.NewFlagSet("schema diff", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, schemaUsage) }
	oldGoldens := fs.String("old-goldens", "", "golden events of the base")
	newGoldens := fs.String("new-goldens", "", "golden events of this change")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		fs.Usage()
		return errors.New("want <old-dir> <new-dir>")
	}
	if (*oldGoldens == "") != (*newGoldens == "") {
		return errors.New("-old-goldens and -new-goldens go together")
	}
	oldFS, newFS := os.DirFS(fs.Arg(0)), os.DirFS(fs.Arg(1))
	changes, err := schemas.Diff(oldFS, newFS)
	if err != nil {
		return err
	}
	for _, c := range changes {
		_, _ = fmt.Fprintln(stdout, c)
	}
	failed := schemas.Breaking(changes)
	if *oldGoldens != "" {
		set, err := schemas.Load(newFS)
		if err != nil {
			return err
		}
		errs := schemas.CheckGoldens(set, os.DirFS(*oldGoldens), os.DirFS(*newGoldens))
		for _, e := range errs {
			_, _ = fmt.Fprintln(stdout, "GOLDEN", e)
		}
		failed = failed || len(errs) > 0
	}
	if failed {
		return errBreaking
	}
	_, _ = fmt.Fprintf(stdout, "%d changes, none breaking\n", len(changes))
	return nil
}

func consumersCmd(paths []string, stdout io.Writer) error {
	if len(paths) == 0 {
		fmt.Fprintln(os.Stderr, schemaUsage)
		return errors.New("want manifests")
	}
	var files []string
	for _, p := range paths {
		err := filepath.WalkDir(p, func(f string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "templates") {
				return filepath.SkipDir
			}
			if !d.IsDir() && (strings.HasSuffix(f, ".yaml") || strings.HasSuffix(f, ".yml")) {
				files = append(files, f)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	consumers, failed := 0, 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if bytes.Contains(raw, []byte("{{")) {
			continue // a Helm template
		}
		decls, err := readDecls(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		for _, d := range decls {
			consumers++
			for _, r := range d.reads {
				if err := schemas.CheckReads(r.Type, r.Fields); err != nil {
					failed++
					_, _ = fmt.Fprintf(stdout, "FAIL  %s %s/%s: %v\n", f, d.kind, d.name, err)
				}
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%w: %d declared reads do not match the schemas", errBreaking, failed)
	}
	_, _ = fmt.Fprintf(stdout, "%d files, %d Functions and Agents, every declared read matches\n", len(files), consumers)
	return nil
}

type decl struct {
	kind, name string
	reads      []v1alpha1.EventRead
}

// readDecls reads the reads of the Functions and Agents in a YAML stream.
func readDecls(raw []byte) ([]decl, error) {
	var out []decl
	for _, doc := range bytes.Split(raw, []byte("\n---")) {
		var m struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Metadata   struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Reads []v1alpha1.EventRead `json:"reads"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(doc, &m); err != nil {
			return nil, err
		}
		if (m.Kind != "Function" && m.Kind != "Agent") || !strings.HasPrefix(m.APIVersion, v1alpha1.GroupName+"/") {
			continue
		}
		out = append(out, decl{kind: m.Kind, name: m.Metadata.Name, reads: m.Spec.Reads})
	}
	return out, nil
}
