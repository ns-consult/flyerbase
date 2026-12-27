package hosting

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Local serves a directory as a Server does after a deploy of it. It needs
// no NATS and no object storage, and reads the files again for each request,
// so a change shows on the next one.
type Local struct {
	dir    string
	config func() ([]byte, error) // nil without a config
}

// NewLocal serves dir with the config in configFile, unless that is "". What
// a deploy refuses is an error here.
func NewLocal(dir, configFile string) (*Local, error) {
	if _, _, err := Scan(dir); err != nil {
		return nil, err
	}
	l := &Local{dir: dir}
	if configFile != "" {
		l.config = func() ([]byte, error) {
			return os.ReadFile(configFile) //nolint:gosec // whoever starts this says which file it is
		}
		raw, err := l.config()
		if err != nil {
			return nil, err
		}
		if info, err := os.Stat(configFile); err == nil && !info.Mode().IsRegular() {
			// A pipe, such as a shell's <(...), gives its text only once.
			l.config = func() ([]byte, error) { return raw, nil }
		}
		if _, err := ParseConfig(raw); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// ServeHTTP answers any host with the site, as its directory and its config
// are now.
func (l *Local) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// For a redirect too: a browser keeps a 301 for good otherwise, and the
	// next site on this port may not have it.
	w.Header().Set("Cache-Control", "no-cache")
	m, bodies, err := l.release(r.URL.Path)
	if err != nil {
		http.Error(w, "a deploy would refuse this site now: "+err.Error(), http.StatusInternalServerError)
		return
	}
	m.answer(w, r, backend{cache: "no-cache", function: namesFunction, body: func(f File) ([]byte, error) {
		return bodies[f.Hash], nil
	}})
}

// release is what a deploy would make of the directory now, but only with
// the files that the answer for a URL path may need. The bodies are by hash.
func (l *Local) release(urlPath string) (*loaded, map[string][]byte, error) {
	m := &Manifest{Files: map[string]File{}}
	if l.config != nil {
		raw, err := l.config()
		if err != nil {
			return nil, nil, err
		}
		if m.Config, err = ParseConfig(raw); err != nil {
			return nil, nil, err
		}
	}
	rules, err := m.Config.compile()
	if err != nil {
		return nil, nil, err
	}
	bodies := map[string][]byte{}
	add := func(names ...string) error {
		for _, name := range names {
			f, body, err := l.file(name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			m.Files[name], bodies[f.Hash] = f, body
			break // the first one is the one that counts
		}
		return nil
	}
	err = add(candidates(urlPath)...)
	if rw, ok := rules.rewrite(path.Clean("/" + urlPath)); ok && rw.Destination != "" && err == nil {
		err = add(candidates(rw.Destination)...)
	}
	if err == nil {
		err = add("/404.html")
	}
	return &loaded{m, rules}, bodies, err
}

// file reads the file that a deploy would have under a name such as
// /about.html: no hidden one, none behind a link, and only by the name that
// it has, also where the disk takes About.html for the same.
func (l *Local) file(name string) (File, []byte, error) {
	p := l.dir
	parts := strings.Split(strings.TrimPrefix(name, "/"), "/")
	for i, part := range parts {
		entries, err := os.ReadDir(p)
		if err != nil {
			return File{}, nil, err
		}
		at := slices.IndexFunc(entries, func(e fs.DirEntry) bool { return e.Name() == part })
		if at < 0 || strings.HasPrefix(part, ".") ||
			i < len(parts)-1 && !entries[at].IsDir() || i == len(parts)-1 && !entries[at].Type().IsRegular() {
			return File{}, nil, fs.ErrNotExist
		}
		p = filepath.Join(p, part)
	}
	body, err := readLimited(p)
	if err != nil {
		return File{}, nil, err
	}
	sum := sha256.Sum256(body)
	return File{Hash: hex.EncodeToString(sum[:]), Size: int64(len(body)), ContentType: contentType(name)}, body, nil
}

// namesFunction answers for a function, since there is none to call.
func namesFunction(w http.ResponseWriter, _ *http.Request, name string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusBadGateway)
	name = html.EscapeString(name)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<meta charset="utf-8">
<title>Function %[1]s</title>
<h1>No function runs here.</h1>
<p>On the published site, the function %[1]s answers this address.</p>
</html>
`, name)
}
