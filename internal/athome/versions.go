package athome

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/boards"
	"github.com/ns-consult/flyerbase/internal/environments"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/repos"
)

const (
	maxUpload = 25 << 20
	maxFiles  = 500
	typesFile = "rules/types.json"
)

var (
	toolName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,40}$`)
	// clash is a line that a merge leaves where two tools changed the same thing.
	clash = regexp.MustCompile(`(?m)^(<<<<<<<|>>>>>>>) `)
)

// version is the files of a folder as an app runs them.
type version struct {
	page map[string][]byte
	app  v1alpha1.EnvironmentApp
}

func read(files map[string][]byte) (*version, error) {
	v := &version{page: map[string][]byte{}, app: v1alpha1.EnvironmentApp{Rules: map[string]string{}, Types: map[string]string{}}}
	functions := map[string]string{}
	for name, b := range files {
		dir, rest, _ := strings.Cut(name, "/")
		switch {
		case clash.Match(b):
			return nil, Error(name + " still has two versions of the same lines, between <<<<<<< and >>>>>>>. Keep what both wanted and take the markers out.")
		case dir == "app":
			v.page[rest] = b
		case name == typesFile:
			if json.Unmarshal(b, &v.app.Types) != nil {
				return nil, Error(typesFile + ` must look like {"items": "Item"}.`)
			}
		case !utf8.Valid(b):
			return nil, Error(name + " isn't text.")
		case dir == "functions":
			functions[rest] = string(b)
		default:
			v.app.Rules[rest] = string(b)
		}
	}
	switch {
	case v.page["index.html"] == nil:
		return nil, Error("app/index.html is missing.")
	case len(v.app.Rules) == 0 || len(v.app.Types) == 0:
		return nil, Error("The rules are missing: rules/*.cedar, rules/schema.cedarschema and " + typesFile + ".")
	case len(functions) == 0:
		return v, nil
	}
	raw, err := json.Marshal(functions)
	if err != nil {
		return nil, err
	}
	var packed bytes.Buffer
	w := gzip.NewWriter(&packed)
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	v.app.Functions = &v1alpha1.EnvironmentFunctions{}
	err = w.Close()
	v.app.Functions.Files = packed.Bytes()
	return v, err
}

// kept are the files of a page that its host put there: the web SDK and where it finds
// the app. They are in no repository.
func kept(name string) bool { return name == "config.json" || strings.HasPrefix(name, "sdk/") }

// online has an environment run files. The rules come first: a page that is newer than
// its rules gets refusals.
func (s *Server) online(ctx context.Context, env string, files map[string][]byte) error {
	v, err := read(files)
	if err != nil {
		return err
	}
	var no environments.Refused
	if err := s.Mover.Run(ctx, s.Project+"-"+env, v.app); errors.As(err, &no) {
		return Error("The rules or functions were refused, and those before still count: " + no.Reason)
	} else if err != nil {
		return err
	}
	by := event.Origin{Source: "flyerbase-open", AuthType: event.AuthUser, AuthID: s.owner}
	return s.Mover.Publish(ctx, s.Project, env, s.Env, v.page, kept, by)
}

// startBeta makes the app's beta where there is none. The other cluster's had data of its
// own, which didn't come along.
func (s *Server) startBeta(ctx context.Context) error {
	if err := s.Mover.Beside(ctx, s.Project, Beta, s.Env); err != nil {
		return fmt.Errorf("the beta: %w", err)
	}
	has, err := s.Mover.Published(ctx, s.Project, Beta)
	if err != nil {
		return fmt.Errorf("the beta's page: %w", err)
	}
	if !has {
		var now boards.FilesOut
		if err := s.onBoard(ctx, http.MethodGet, "/files", "", nil, &now); err != nil {
			return err
		}
		if err := s.online(ctx, Beta, now.Files); err != nil {
			return err
		}
	}
	return s.onBoard(ctx, http.MethodPost, "/beta", "", nil, nil)
}

// standing is where the branches are, for the Release page.
type standing struct {
	*repos.Released
	BetaAddress string `json:"betaAddress"`
}

func (s *Server) releases(ctx context.Context) (*standing, error) {
	out := &standing{BetaAddress: s.address(Beta)}
	return out, s.onBoard(ctx, http.MethodGet, "/releases", "", nil, &out.Released)
}

// release puts what is on beta, or an earlier release, online for everybody.
func (s *Server) release(r *http.Request) (*standing, error) {
	var in boards.ReleaseIn
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || json.NewDecoder(r.Body).Decode(&in) != nil {
		return nil, Error("Say which version.")
	}
	s.landing.Lock()
	defer s.landing.Unlock()
	// Once it began it goes on, also when the page is closed.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	now, err := s.releases(ctx)
	if err != nil {
		return nil, err
	}
	known := in.Commit == now.Beta || slices.ContainsFunc(now.Releases, func(x repos.Release) bool { return x.Commit == in.Commit })
	if now.Main != in.On || in.Commit == "" || !known {
		return nil, Error("Something new came in meanwhile. Load the page again and look at it first.")
	}
	var v boards.FilesOut
	if err := s.onBoard(ctx, http.MethodGet, "/files?commit="+in.Commit, "", nil, &v); err != nil {
		return nil, err
	}
	if err := s.online(ctx, s.Env, v.Files); err != nil {
		return nil, err
	}
	token, err := s.person("")
	if err != nil {
		return nil, err
	}
	if err := s.onBoard(ctx, http.MethodPost, "/release", token, in, nil); err != nil {
		return nil, fmt.Errorf("it is online, but not on record: %w", err)
	}
	return s.releases(ctx)
}

// folder is what a tool sends, as flyerbase deploy does.
type folder struct {
	files                  map[string][]byte
	base, task, note       string
	pull, faults, hasParts bool
}

func receive(w http.ResponseWriter, r *http.Request) (*folder, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
	in, err := r.MultipartReader()
	if err != nil {
		return nil, Error("Send the files as a form (multipart/form-data).")
	}
	f := &folder{files: map[string][]byte{}}
	const tooMuch = Error("At most 500 files and 25 MB together.")
	for {
		part, err := in.NextPart()
		if errors.Is(err, io.EOF) {
			return f, nil
		}
		if err != nil || len(f.files) >= maxFiles {
			return nil, tooMuch
		}
		b, err := io.ReadAll(part)
		if err != nil {
			return nil, tooMuch
		}
		switch name := part.FormName(); name {
		case "base":
			f.base = string(b)
		case "task":
			f.task = string(b)
		case "note":
			f.note = string(b)
		case "pull":
			f.pull = true
		case "faults":
			f.faults = true
		case "parts":
			f.hasParts = true
		default:
			if dir, _, ok := strings.Cut(name, "/"); !ok || !slices.Contains([]string{"app", "rules", "functions"}, dir) || path.Clean(name) != name {
				return nil, Error("Only files in app/, rules/ and functions/ go online, and not " + name)
			}
			f.files[name] = b
		}
	}
}

// landed is what a tool hears after it has sent its folder (cmd/flyerbase, cloudAnswer).
type landed struct {
	Address string `json:"address"`
	Beta    bool   `json:"beta"`
	// Base is the version that the folder is of, once it has Changed and is without Removed.
	Base      string            `json:"base,omitempty"`
	Changed   map[string][]byte `json:"changed,omitempty"`
	Removed   []string          `json:"removed,omitempty"`
	Conflicts []string          `json:"conflicts,omitempty"`
	// Faults are mistakes that stop the app. Nothing went online then.
	Faults  []string `json:"faults,omitempty"`
	Pulled  bool     `json:"pulled,omitempty"`
	Done    string   `json:"done,omitempty"`
	Warning string   `json:"warning,omitempty"`
}

// put merges a tool's folder with what others changed since its base, and puts it on beta.
func (s *Server) put(w http.ResponseWriter, r *http.Request, tool string) (*landed, error) {
	f, err := receive(w, r)
	if err != nil {
		return nil, err
	}
	if !f.hasParts {
		return nil, Error("This tool may not know of functions/. Take a newer flyerbase.")
	}
	if !f.pull {
		if _, err := read(f.files); err != nil {
			return nil, err
		}
	}
	s.landing.Lock()
	defer s.landing.Unlock()
	ctx := r.Context()
	if f.base == "" {
		return nil, Error("This folder doesn't say which version it is of. Begin with one that flyerbase projects open made.")
	}
	note, _, _ := strings.Cut(strings.TrimSpace(f.note), "\n")
	var m boards.MergeOut
	if err := s.onBoard(ctx, http.MethodPost, "/merge", "", repos.Change{Base: f.base, Files: f.files, Author: tool, Message: cmp.Or(note, "A new version by "+tool), Task: f.task}, &m); err != nil {
		return nil, err
	}
	out := &landed{Address: s.address(Beta), Beta: true, Base: cmp.Or(m.Commit, m.On), Changed: map[string][]byte{}, Conflicts: m.Conflicts, Pulled: f.pull}
	for name, b := range m.Files {
		if have, ok := f.files[name]; !ok || !bytes.Equal(have, b) {
			out.Changed[name] = b
		}
	}
	for name := range f.files {
		if _, ok := m.Files[name]; !ok {
			out.Removed = append(out.Removed, name)
		}
	}
	slices.Sort(out.Removed)
	if !f.pull {
		for _, x := range m.Faults {
			at := x.Path
			if x.Line > 0 {
				at = fmt.Sprintf("%s:%d", at, x.Line)
			}
			out.Faults = append(out.Faults, at+": "+x.Text)
		}
	}
	if len(out.Faults) > 0 && !f.faults {
		return nil, Error("Nothing went online, because this would stop the app:\n  " + strings.Join(out.Faults, "\n  "))
	}
	if len(out.Conflicts)+len(out.Faults) > 0 || f.pull {
		out.Base = m.On
		return out, nil
	}
	// From here on it goes on, also when the tool is gone: nothing may leave beta half
	// changed, or its repository behind.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if m.Commit != m.On {
		if err := s.online(ctx, Beta, m.Files); err != nil {
			return nil, err
		}
	}
	token, err := s.person(tool)
	if err != nil {
		return nil, err
	}
	in := boards.LandIn{On: m.On, Commit: m.Commit, Task: f.task, Note: f.note}
	if f.task == "" && m.Commit == m.On {
		return out, nil
	}
	if err = s.onBoard(ctx, http.MethodPost, "/land", token, in, nil); err == nil {
		out.Done = f.task
		return out, nil
	}
	if f.task == "" {
		return nil, err
	}
	out.Warning = "It is on beta, but the item isn't marked as done: " + err.Error()
	in.Task, in.Note = "", ""
	return out, s.onBoard(ctx, http.MethodPost, "/land", token, in, nil)
}

var toolsPage = template.Must(template.New("tools").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Add agents</title><style>body{font:16px/1.6 system-ui,sans-serif;max-width:44rem;margin:3rem auto;padding:0 1rem;color:#1d2433}pre{background:#f2f4f7;padding:1rem;border-radius:8px;white-space:pre-wrap;overflow-wrap:anywhere}</style>
<p><a href="/swarm/problems/">Back to {{.Title}}</a></p><h1>Add agents</h1>
<p>Each tool works in a folder of its own on this computer. Make one, with a name for the tool:</p>
<pre>{{.Join}}</pre>
<p>Then open the folder that it names in your tool, and tell it to read GUIDE.md. Do it again with another name for a second tool: they share the roadmap, and look at each other's work.</p></html>`))

func (s *Server) tools(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = toolsPage.Execute(w, map[string]string{"Title": s.title, "Join": s.Join})
}
