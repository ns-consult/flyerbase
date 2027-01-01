package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/ns-consult/flyerbase/internal/dotenv"
	"github.com/ns-consult/flyerbase/internal/functions"
)

const (
	cloudFunctions = "functions"
	// cloudPackages has the files of the npm packages that the functions use, by their
	// names in node_modules, as a JSON object. The platform installs nothing.
	// migrate/firebase-bridge/src/app-files.ts reads it.
	cloudPackages = cloudFunctions + "/npm-packages.json"
	// maxPacked is what all files of the functions may have once they are packed
	// (spec.app.functions.files), and maxUnpacked before.
	maxPacked, maxUnpacked = 512 << 10, 8 << 20
)

// isEnvFile says whether a file has variables of the functions. It is the only kind of
// hidden file that goes online.
func isEnvFile(name string) bool {
	dir, file := path.Split(name)
	return dir == cloudFunctions+"/" && (file == ".env" || file == ".env.beta" || file == ".env.prod")
}

// keyLike are the beginnings of values that are keys of well-known services.
var keyLike = regexp.MustCompile(`^(sk[-_]|rk_(live|test)_|whsec_|gh[pousr]_|github_pat_|glpat-|xox[abprs]-|AKIA[0-9A-Z]{16}|SG\.|re_[A-Za-z0-9]{8}|npm_|-----BEGIN )`)

// checkEnvFile refuses what shouldn't be read by everybody who works on the app.
func checkEnvFile(file string) error {
	vars, err := dotenv.Files(file)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		if functions.Reserved(name) {
			return fmt.Errorf("%s: %s is set by the platform", onOneLine(file), name)
		}
		if keyLike.MatchString(vars[name]) {
			return fmt.Errorf("%s: %s looks like a key. These files go online with the code, and every tool that works on the app reads them: "+
				"take it out, and run flyerbase functions secrets set %s", onOneLine(file), name, name)
		}
	}
	return nil
}

// packages gives the content of cloudPackages for the functions in dir: the files of the
// packages that their code imports, and nil if it imports none. It runs none of the code.
func packages(dir string) ([]byte, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil { // the names below are of real files
		return nil, err
	}
	entry, err := functionsEntry(dir)
	if err != nil {
		return nil, err
	}
	res := api.Build(api.BuildOptions{
		EntryPoints: []string{entry}, AbsWorkingDir: dir, Bundle: true, Metafile: true, Outfile: "out.js",
		Platform: api.PlatformNode, Format: api.FormatESModule, LogLevel: api.LogLevelSilent,
		// The platform has these.
		External: []string{"firebase-functions", "firebase-functions/*", "firebase-admin", "firebase-admin/*"},
	})
	if len(res.Errors) > 0 {
		e := res.Errors[0]
		at := ""
		if e.Location != nil {
			at = fmt.Sprintf("%s:%d: ", e.Location.File, e.Location.Line)
		}
		hint := ""
		switch {
		case strings.HasPrefix(e.Text, "Could not resolve"):
			hint = ": run npm install in " + cloudFunctions + "/ if it is a package"
		case strings.HasPrefix(e.Text, "No loader is configured"):
			hint = ": a package with a part that isn't JavaScript doesn't run there"
		}
		return nil, fmt.Errorf("%s/%s%s%s", cloudFunctions, onOneLine(at), onOneLine(e.Text), hint)
	}
	var meta struct{ Inputs map[string]any }
	if err := json.Unmarshal([]byte(res.Metafile), &meta); err != nil {
		return nil, err
	}
	const modules = "node_modules/"
	files := map[string]string{}
	add := func(name string) error {
		b, err := os.ReadFile(filepath.Join(dir, modules, filepath.FromSlash(name)))
		if err != nil {
			return err
		}
		files[name] = string(b)
		// Without comments and blanks they take half the room. Names stay, which Node
		// looks for when an ES module imports from one that isn't.
		if slices.Contains([]string{".js", ".cjs", ".mjs"}, path.Ext(name)) {
			small := api.Transform(files[name], api.TransformOptions{Loader: api.LoaderJS, MinifyWhitespace: true, Platform: api.PlatformNode, LegalComments: api.LegalCommentsInline, LogLevel: api.LogLevelSilent})
			if len(small.Errors) == 0 {
				files[name] = string(small.Code)
			}
		}
		return nil
	}
	for name := range meta.Inputs {
		rest, ok := strings.CutPrefix(name, modules)
		switch {
		case ok && strings.HasPrefix(rest, "."):
			return nil, fmt.Errorf("the packages in %s/%s aren't laid out as npm does it: run npm install there", cloudFunctions, modules)
		case !ok && !filepath.IsLocal(filepath.FromSlash(name)):
			return nil, fmt.Errorf("the functions use %s, which isn't in %s/", onOneLine(name), cloudFunctions)
		case !ok:
			continue
		}
		if err := add(rest); err != nil {
			return nil, err
		}
		// Node reads what each package says about itself.
		for d := path.Dir(rest); d != "."; d = path.Dir(d) {
			if err := add(d + "/package.json"); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	b, err := json.MarshalIndent(files, "", " ") // a line for each, and always in the same order
	return append(b, '\n'), err
}

// functionsEntry is the module that exports the functions, as entryOf of app-files.ts
// finds it.
func functionsEntry(dir string) (string, error) {
	var pkg struct{ Main string }
	b, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err == nil {
		if err := json.Unmarshal(b, &pkg); err != nil {
			return "", fmt.Errorf("%s/package.json: %w", cloudFunctions, err)
		}
	}
	for _, name := range []string{pkg.Main, "index.js", "index.mjs", "index.ts"} {
		if name == "" || !filepath.IsLocal(name) {
			continue
		}
		if i, err := os.Stat(filepath.Join(dir, name)); err == nil && i.Mode().IsRegular() {
			return "./" + filepath.ToSlash(filepath.Clean(name)), nil
		}
	}
	return "", fmt.Errorf("%s/ has no index.js, and its package.json names no other file as main", cloudFunctions)
}

// checkFunctionsSize says before the upload what the platform would refuse.
func checkFunctionsSize(files map[string][]byte) error {
	of, total := map[string]string{}, 0
	for name, b := range files {
		if rest, ok := strings.CutPrefix(name, cloudFunctions+"/"); ok {
			of[rest] = string(b)
			total += len(b)
		}
	}
	if len(of) == 0 {
		return nil
	}
	var packed bytes.Buffer
	w := gzip.NewWriter(&packed)
	if err := errors.Join(json.NewEncoder(w).Encode(of), w.Close()); err != nil {
		return err
	}
	if total > maxUnpacked || packed.Len() > maxPacked {
		return fmt.Errorf("the functions and their packages are too large: %d KiB, and %d packed, where %d and %d are allowed. A smaller package, or a plain fetch, often does",
			total>>10, packed.Len()>>10, maxUnpacked>>10, maxPacked>>10)
	}
	return nil
}
