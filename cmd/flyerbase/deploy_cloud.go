package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// cloudURL is the hosted Flyerbase.
const cloudURL = "https://built.flyer-base.com"

// What an app's folder has of the hosted Flyerbase, as its online.mjs left it there.
const (
	cloudDir  = ".flyerbase"
	cloudKey  = cloudDir + "/key"
	cloudBase = cloudDir + "/base" // the version that the folder is of
	cloudAt   = cloudDir + "/url"  // where the key is for, if that isn't cloudURL
)

// cloudParts are the directories of an app there. It needn't have functions.
var cloudParts = []string{"app", "rules", cloudFunctions}

// cloudDeploy takes the app in a folder to the hosted Flyerbase, with the app's own key.
type cloudDeploy struct {
	dir, url, key string
	pull          bool
	// done is the item that this finishes, and note what is new.
	done, note string
	http       *http.Client
	out        io.Writer
}

// cloudAnswer is what /api/app says of a folder.
type cloudAnswer struct {
	Address   string            `json:"address"`
	Beta      bool              `json:"beta"`
	Base      string            `json:"base"`
	Changed   map[string][]byte `json:"changed"`
	Removed   []string          `json:"removed"`
	Conflicts []string          `json:"conflicts"`
	Faults    []string          `json:"faults"`
	Done      string            `json:"done"`
	Warning   string            `json:"warning"`
	Error     string            `json:"error"`
}

// isCloudFolder says whether online.mjs made the folder an app's.
func isCloudFolder(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, cloudKey))
	return err == nil
}

func (d *cloudDeploy) say(format string, args ...any) {
	_, _ = fmt.Fprintf(d.out, format+"\n", args...)
}

// signIn checks the address and finds the key for it.
func (d *cloudDeploy) signIn(root *os.Root) error {
	if d.url == "" {
		b, err := root.ReadFile(cloudAt)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		d.url = cloudURL
		if at := strings.TrimSpace(string(b)); at != "" {
			// The folder says where to, so nothing but the folder's own key may go there.
			d.url, d.key = at, ""
		}
	}
	u, err := url.Parse(d.url)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		return fmt.Errorf("-url %q: want an https address, since the key goes there", d.url)
	}
	if d.key == "" {
		b, err := root.ReadFile(cloudKey)
		if err != nil {
			return fmt.Errorf("no key of a hosted app: set $FLYERBASE_KEY, or run this in the app's folder, where %s has it", cloudKey)
		}
		d.key = strings.TrimSpace(string(b))
	}
	return nil
}

func (d *cloudDeploy) run(ctx context.Context) error {
	root, err := os.OpenRoot(d.dir) // so that no name in an answer leads out of it
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := d.signIn(root); err != nil {
		return err
	}
	base, err := root.ReadFile(cloudBase)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := d.prepareFunctions(root); err != nil {
		return err
	}
	files, err := cloudFiles(root)
	if err != nil {
		return err
	}
	if err := checkFunctionsSize(files); err != nil && !d.pull {
		return err
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("base", strings.TrimSpace(string(base)))
	// Without this, a folder without functions is that of a tool that doesn't know them.
	_ = form.WriteField("parts", strings.Join(cloudParts, " "))
	if d.pull {
		_ = form.WriteField("pull", "yes")
	}
	if d.done != "" {
		_ = form.WriteField("task", d.done)
		_ = form.WriteField("note", d.note)
	}
	_ = form.WriteField("faults", "yes")
	for _, name := range slices.Sorted(maps.Keys(files)) {
		w, err := form.CreateFormFile(name, path.Base(name))
		if err != nil {
			return err
		}
		_, _ = w.Write(files[name])
	}
	_ = form.Close()
	got, err := d.send(ctx, &body, form.FormDataContentType())
	if err != nil {
		return err
	}

	changed := slices.Sorted(maps.Keys(got.Changed))
	for _, name := range append(slices.Clone(changed), got.Removed...) {
		if !inCloudApp(name) {
			return fmt.Errorf("the answer has a file that isn't the app's: %q", name)
		}
	}
	for _, name := range append(slices.Clone(changed), got.Removed...) {
		if err := noLinks(root, name); err != nil {
			return err
		}
	}
	for _, name := range changed {
		if err := errors.Join(root.MkdirAll(path.Dir(name), 0o755), root.WriteFile(name, got.Changed[name], 0o644)); err != nil {
			return err
		}
	}
	for _, name := range got.Removed {
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	// Last: a folder that says it is of a version and lacks its files would undo them.
	if got.Base != "" {
		if err := errors.Join(root.MkdirAll(cloudDir, 0o700), root.WriteFile(cloudBase, []byte(got.Base+"\n"), 0o600)); err != nil {
			return err
		}
	}
	if len(got.Conflicts) > 0 {
		return fmt.Errorf("nothing went online: somebody else changed the same lines meanwhile. These files now have both versions, between <<<<<<< and >>>>>>>, "+
			"first what is online and then yours:\n  %s\nkeep what both wanted, take the markers out and run this again", onLines(got.Conflicts))
	}
	if len(changed)+len(got.Removed) > 0 {
		d.say("others' changes are in this folder now:\n  %s", onLines(append(changed, got.Removed...)))
	}
	if len(got.Faults) > 0 {
		return fmt.Errorf("nothing went online, because this would stop the app:\n  %s\nput it right and run this again", onLines(got.Faults))
	}
	switch {
	case d.pull:
		d.say("this folder has all that is online; your own changes are still in it, and not online yet")
	case got.Beta:
		d.say("on beta: %s\nOpen the app's Release page to give it to everybody", onOneLine(got.Address))
	default:
		d.say("online: %s", onOneLine(got.Address))
	}
	if got.Done != "" {
		d.say("done: %s", onOneLine(got.Done))
	}
	if got.Warning != "" {
		return errors.New(onOneLine(got.Warning))
	}
	return nil
}

// noLinks refuses a name that is a link here, or below one. An os.Root keeps to its folder by
// itself, but not in every sandbox: some versions of gVisor let it follow a link out.
func noLinks(root *os.Root, name string) error {
	for i, c := range name + "/" {
		if c != '/' {
			continue
		}
		dir := name[:i] // from the top, since what is below a link isn't this folder's
		switch info, err := root.Lstat(dir); {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("the answer has the file %q, and here %s is a link", name, dir)
		}
	}
	return nil
}

func onLines(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = onOneLine(n)
	}
	return strings.Join(out, "\n  ")
}

func (d *cloudDeploy) send(ctx context.Context, body io.Reader, kind string) (*cloudAnswer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, strings.TrimSuffix(d.url, "/")+"/api/app", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+d.key)
	req.Header.Set("Content-Type", kind)
	res, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var got cloudAnswer
	err = json.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(&got)
	if res.StatusCode != http.StatusOK {
		return nil, errors.New(onOneLine(cmp.Or(got.Error, "it answers with "+res.Status)))
	}
	return &got, err
}

// inCloudApp says whether a name is that of a file of the app, as its server names them.
func inCloudApp(name string) bool {
	dir, _, ok := strings.Cut(name, "/")
	return ok && slices.Contains(cloudParts, dir) && fs.ValidPath(name) && !strings.Contains(name, `\`) && (!strings.Contains(name, "/.") || isEnvFile(name))
}

// prepareFunctions writes the file with the functions' packages and looks at their
// variables. A pull sends the folder as it is, since its packages may not be installed yet.
func (d *cloudDeploy) prepareFunctions(root *os.Root) error {
	if _, err := root.Stat(cloudFunctions); errors.Is(err, fs.ErrNotExist) || d.pull {
		return nil
	} else if err != nil {
		return err
	}
	dir := filepath.Join(d.dir, cloudFunctions)
	env, err := filepath.Glob(filepath.Join(dir, ".env*"))
	if err != nil {
		return err
	}
	for _, file := range env {
		if !isEnvFile(cloudFunctions + "/" + filepath.Base(file)) {
			continue
		}
		if err := checkEnvFile(file); err != nil {
			return err
		}
	}
	b, err := packages(dir)
	if err != nil {
		return err
	}
	if b != nil {
		return root.WriteFile(cloudPackages, b, 0o644)
	}
	if err := root.Remove(cloudPackages); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// cloudFiles are the files that go online. Hidden ones stay.
func cloudFiles(root *os.Root) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, part := range cloudParts {
		err := fs.WalkDir(root.FS(), part, func(name string, e fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case e.IsDir() && (strings.HasPrefix(e.Name(), ".") || e.Name() == "node_modules"):
				return fs.SkipDir
			case strings.HasPrefix(e.Name(), ".") && !isEnvFile(name) || !e.Type().IsRegular():
				return nil
			}
			out[name], err = root.ReadFile(filepath.FromSlash(name))
			return err
		})
		if errors.Is(err, fs.ErrNotExist) && part == cloudFunctions {
			continue
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("a hosted app has the directories app and rules, and %s isn't here", part)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func hostedApp(dir, address string, out io.Writer) *cloudDeploy {
	return &cloudDeploy{dir: dir, url: address, key: os.Getenv("FLYERBASE_KEY"), out: out, http: &http.Client{
		Timeout: 5 * time.Minute,
		// The key is for this address only.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// toCloud is flyerbase deploy for a hosted app.
func toCloud(ctx context.Context, dir, address string, pull bool, done, note string, out io.Writer) error {
	d := hostedApp(dir, address, out)
	d.pull, d.done, d.note = pull, done, note
	return d.run(ctx)
}
