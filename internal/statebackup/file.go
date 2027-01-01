package statebackup

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// A file holds a whole environment, to start it on another cluster. It is a tar
// archive: app.json, each stream as in the object storage, and end.json, without
// which it is only a piece of one. Others of the same project are in it under
// with/{environment}/, before the app's own end. Entries that a program puts before
// the first of ours stay what they are, and FileCode is one that we know.

const (
	fileFormat = 1
	fileApp    = "app.json"
	fileEnd    = "end.json"
	// maxFilePart is more than any part or manifest has.
	maxFilePart = 64 << 20
	fileWith    = "with/"
	// FileCode is the project's repository as a Git bundle.
	FileCode = "code.bundle"
)

// App is what an environment has beside its streams.
type App struct {
	Format  int       `json:"format"`
	Project string    `json:"project"`
	Env     string    `json:"env"`
	Name    string    `json:"name,omitempty"`
	Time    time.Time `json:"time"`
	// Rules and Types are the environment's spec.app.
	Rules map[string]string `json:"rules"`
	Types map[string]string `json:"types,omitempty"`
	// Indexes and Functions are too. A file from before they were kept has none.
	Indexes   string                         `json:"indexes,omitempty"`
	Functions *v1alpha1.EnvironmentFunctions `json:"functions,omitempty"`
	// Secrets are the names of those that its functions had. Their values stay.
	Secrets []string `json:"secrets,omitempty"`
	// SigningKey signs its tokens. Whoever has it can be anybody there.
	SigningKey []byte `json:"signingKey"`
}

type fileEnding struct {
	Streams []string `json:"streams"`
}

// tarStore is a Store that can only be written, from the start to the end.
type tarStore struct {
	w      *tar.Writer
	prefix string
}

func (t tarStore) Put(_ context.Context, key string, body io.Reader, size int64, _ string) error {
	if err := t.w.WriteHeader(&tar.Header{Name: t.prefix + key, Mode: 0o600, Size: size, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := io.Copy(t.w, body)
	return err
}

func (tarStore) Get(context.Context, string) ([]byte, error)    { return nil, errors.ErrUnsupported }
func (tarStore) List(context.Context, string) ([]string, error) { return nil, errors.ErrUnsupported }
func (tarStore) Delete(context.Context, string) error           { return errors.ErrUnsupported }

func (t tarStore) json(ctx context.Context, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return t.Put(ctx, key, bytes.NewReader(b), int64(len(b)), "")
}

// Part is an environment for a file.
type Part struct {
	JS  jetstream.JetStream
	App App
}

// WriteFile writes an app's environment to w while it runs, with others of its project.
// Each stream is as it was at one moment, and they follow each other: the commit logs come
// first, so that whoever wrote a document in the file is in it too.
func WriteFile(ctx context.Context, w io.Writer, app Part, with ...Part) error {
	t := tar.NewWriter(w)
	for _, p := range with {
		if p.App.Project != app.App.Project || p.App.Env == app.App.Env {
			return fmt.Errorf("%s/%s doesn't belong in the file of %s/%s", p.App.Project, p.App.Env, app.App.Project, app.App.Env)
		}
		if err := p.write(ctx, tarStore{t, fileWith + p.App.Env + "/"}); err != nil {
			return err
		}
	}
	// Its end is the last entry, so a file that has it is whole.
	if err := app.write(ctx, tarStore{w: t}); err != nil {
		return err
	}
	return t.Close()
}

func (p Part) write(ctx context.Context, store tarStore) error {
	app := p.App
	app.Format, app.Time = fileFormat, time.Now().UTC().Truncate(time.Second)
	if err := store.json(ctx, fileApp, app); err != nil {
		return err
	}
	e := Env{JS: p.JS, Project: app.Project, Env: app.Env, Store: store, whole: true}
	all, err := e.streams(ctx)
	if err != nil {
		return err
	}
	var end fileEnding
	for _, logs := range []bool{true, false} {
		for _, i := range all {
			if e.isLog(i.Config) != logs {
				continue
			}
			if _, err := e.copyStream(ctx, i); err != nil {
				return fmt.Errorf("%s: %w", i.Config.Name, err)
			}
			end.Streams = append(end.Streams, i.Config.Name)
		}
	}
	return store.json(ctx, fileEnd, end)
}

// File is a file that WriteFile wrote.
type File struct {
	App App
	// With are the others of its project.
	With []*File

	r     io.ReaderAt
	parts map[string][2]int64 // offset and size
	end   fileEnding
}

// OpenFile looks through a file, and refuses one that isn't whole.
func OpenFile(r io.ReaderAt, size int64) (*File, error) {
	f := &File{r: r, parts: map[string][2]int64{}}
	at := io.NewSectionReader(r, 0, size)
	for t := tar.NewReader(at); ; {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("not a whole file of an environment: %w", err)
		}
		// The reader stands at the entry's content now.
		offset, err := at.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, err
		}
		if _, twice := f.parts[h.Name]; twice || h.Typeflag != tar.TypeReg || h.Size > maxFilePart && h.Name != FileCode || offset+h.Size > size {
			return nil, fmt.Errorf("not a file of an environment: %q", h.Name)
		}
		f.parts[h.Name] = [2]int64{offset, h.Size}
	}
	if err := f.open(); err != nil {
		return nil, err
	}
	with := map[string]*File{}
	for name, at := range f.parts {
		rest, ok := strings.CutPrefix(name, fileWith)
		env, key, deeper := strings.Cut(rest, "/")
		if !ok || !deeper {
			continue
		}
		if with[env] == nil {
			with[env] = &File{r: r, parts: map[string][2]int64{}}
		}
		with[env].parts[key] = at
	}
	for _, env := range slices.Sorted(maps.Keys(with)) {
		w := with[env]
		if err := w.open(); err != nil {
			return nil, fmt.Errorf("%s: %w", env, err)
		}
		if w.App.Project != f.App.Project || w.App.Env != env || env == f.App.Env {
			return nil, fmt.Errorf("%s/%s doesn't belong in the file of %s/%s", w.App.Project, w.App.Env, f.App.Project, f.App.Env)
		}
		f.With = append(f.With, w)
	}
	return f, nil
}

func (f *File) open() error {
	if err := f.json(fileEnd, &f.end); err != nil {
		return fmt.Errorf("not a whole file of an environment: %w", err)
	}
	if err := f.json(fileApp, &f.App); err != nil {
		return err
	}
	if f.App.Format != fileFormat {
		return fmt.Errorf("the file has format %d, and this version knows %d", f.App.Format, fileFormat)
	}
	return nil
}

// Code is the project's repository as a Git bundle, or nil.
func (f *File) Code() io.Reader {
	at, ok := f.parts[FileCode]
	if !ok {
		return nil
	}
	return io.NewSectionReader(f.r, at[0], at[1])
}

func (f *File) json(key string, into any) error {
	b, err := f.Get(context.Background(), key)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

// Get makes a File a Store to restore from.
func (f *File) Get(_ context.Context, key string) ([]byte, error) {
	at, ok := f.parts[key]
	if !ok {
		return nil, fmt.Errorf("%s is missing", key)
	}
	b := make([]byte, at[1])
	_, err := f.r.ReadAt(b, at[0])
	if errors.Is(err, io.EOF) && at[1] == 0 {
		err = nil
	}
	return b, err
}

// List gives the keys that begin with prefix.
func (f *File) List(_ context.Context, prefix string) ([]string, error) {
	var out []string
	for k := range f.parts {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

// Put is refused.
func (*File) Put(context.Context, string, io.Reader, int64, string) error {
	return errors.ErrUnsupported
}

// Delete is refused.
func (*File) Delete(context.Context, string) error { return errors.ErrUnsupported }

// Restore writes the file's streams into the NATS account of js.
func (f *File) Restore(ctx context.Context, js jetstream.JetStream, o RestoreOptions) error {
	e := Env{JS: js, Project: f.App.Project, Env: f.App.Env, Store: f, whole: true}
	all, err := e.Latest(ctx, time.Time{})
	if err != nil {
		return err
	}
	have := map[string]*Manifest{}
	for _, m := range all {
		have[m.Stream] = m
	}
	for _, name := range f.end.Streams {
		m := have[name]
		if m == nil {
			return fmt.Errorf("%s is missing in the file", name)
		}
		// The stream's name in the file is the one that is made.
		var c jetstream.StreamConfig
		if err := json.Unmarshal(m.Config, &c); err != nil || c.Name != name || !e.covered(c) {
			return fmt.Errorf("%s: not a stream of %s/%s", name, f.App.Project, f.App.Env)
		}
		if err := e.Restore(ctx, m, o); err != nil {
			return err
		}
	}
	return nil
}
