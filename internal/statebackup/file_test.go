package statebackup

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestFile(t *testing.T) {
	ctx := context.Background()
	_, from := testenv.NATS(t)
	for name, subjects := range map[string]string{"FB_P_E_AUTH": "fb.p.e.auth.>", "FB_P_E_DB_DEFAULT": "fb.p.e.db.default.>",
		"FB_P_E_DLQ": "fb.p.e.dlq.>", "FB_P_OTHER_AUTH": "fb.p.other.auth.>"} {
		stream(t, from, jetstream.StreamConfig{Name: name, Subjects: []string{subjects}})
		for range 3 {
			publish(t, from, strings.Replace(subjects, ">", "x", 1), []byte(name))
		}
	}
	sites, err := hosting.NewNATSBlobs(ctx, from, "p", "e", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := sites.Put(ctx, "www/a", strings.NewReader("<h1>hello</h1>"), 14, "text/html"); err != nil {
		t.Fatal(err)
	}

	app := App{Project: "p", Env: "e", Name: "Ours", Rules: map[string]string{"a.cedar": "permit"}, Types: map[string]string{"items": "Item"}, SigningKey: []byte("key")}
	var out bytes.Buffer
	if err := WriteFile(ctx, &out, Part{from, app}); err != nil {
		t.Fatal(err)
	}
	f, err := OpenFile(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		t.Fatal(err)
	}
	app.Format, app.Time = 1, f.App.Time
	if !reflect.DeepEqual(f.App, app) || app.Time.IsZero() {
		t.Errorf("the app is %+v, want %+v", f.App, app)
	}
	if want := []string{"FB_P_E_DB_DEFAULT", "FB_P_E_AUTH"}; !slices.Equal(f.end.Streams[:2], want) || len(f.end.Streams) != 3 {
		t.Errorf("streams are %v, want %v and the site's", f.end.Streams, want)
	}

	_, to := testenv.NATS(t)
	for range 2 { // again, as after one that was cut short
		if err := f.Restore(ctx, to, RestoreOptions{Replicas: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range f.end.Streams {
		if !same(contents(t, from, name), contents(t, to, name)) {
			t.Errorf("%s differs", name)
		}
	}
	there, err := hosting.NewNATSBlobs(ctx, to, "p", "e", 1)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := there.Get(ctx, "www/a"); err != nil || string(b) != "<h1>hello</h1>" {
		t.Errorf("the page is %q, %v", b, err)
	}
	if _, err := to.Stream(ctx, "FB_P_OTHER_AUTH"); err == nil {
		t.Error("another environment's stream is in the file")
	}

	// Cut anywhere, it isn't a file.
	for _, n := range []int{0, 100, out.Len() / 2, out.Len() - 3000} {
		if _, err := OpenFile(bytes.NewReader(out.Bytes()[:n]), int64(n)); err == nil {
			t.Errorf("%d of %d bytes were taken for a file", n, out.Len())
		}
	}

	// A file can't write what isn't its environment's.
	var foreign bytes.Buffer
	w := tar.NewWriter(&foreign)
	for r := tar.NewReader(bytes.NewReader(out.Bytes())); ; {
		h, err := r.Next()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(r)
		if h.Name == "app.json" {
			b = bytes.Replace(b, []byte(`"env":"e"`), []byte(`"env":"z"`), 1)
		}
		_ = w.WriteHeader(h)
		_, _ = w.Write(b)
	}
	_ = w.Close()
	f, err = OpenFile(bytes.NewReader(foreign.Bytes()), int64(foreign.Len()))
	if err != nil {
		t.Fatal(err)
	}
	_, other := testenv.NATS(t)
	if err := f.Restore(ctx, other, RestoreOptions{}); err == nil || !strings.Contains(err.Error(), "not a stream of p/z") {
		t.Errorf("the other environment's streams were restored: %v", err)
	}
}

// Others of the project and its code travel in the same file.
func TestFileWithMore(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	_, boardJS := testenv.NATS(t)
	stream(t, js, jetstream.StreamConfig{Name: "FB_P_E_AUTH", Subjects: []string{"fb.p.e.auth.>"}})
	stream(t, boardJS, jetstream.StreamConfig{Name: "FB_P_BOARD_AUTH", Subjects: []string{"fb.p.board.auth.>"}})
	publish(t, boardJS, "fb.p.board.auth.x", []byte("an item"))
	app, board := Part{js, App{Project: "p", Env: "e"}}, Part{boardJS, App{Project: "p", Env: "board", SigningKey: []byte("k")}}

	var out bytes.Buffer
	w := tar.NewWriter(&out)
	if err := w.WriteHeader(&tar.Header{Name: FileCode, Mode: 0o600, Size: 4}); err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("code"))
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	front := out.Len()
	if err := WriteFile(ctx, &out, app, board); err != nil {
		t.Fatal(err)
	}
	f, err := OpenFile(bytes.NewReader(out.Bytes()), int64(out.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := io.ReadAll(f.Code()); string(code) != "code" {
		t.Errorf("the code is %q", code)
	}
	if f.App.Env != "e" || len(f.With) != 1 || f.With[0].App.Env != "board" || string(f.With[0].App.SigningKey) != "k" {
		t.Fatalf("the file has %+v and %+v", f.App, f.With)
	}
	_, to := testenv.NATS(t)
	if err := f.With[0].Restore(ctx, to, RestoreOptions{Replicas: 1}); err != nil {
		t.Fatal(err)
	}
	if !same(contents(t, boardJS, "FB_P_BOARD_AUTH"), contents(t, to, "FB_P_BOARD_AUTH")) {
		t.Error("the board differs")
	}
	if _, err := to.Stream(ctx, "FB_P_E_AUTH"); err == nil {
		t.Error("the app's stream came with the board")
	}

	if f, err := OpenFile(bytes.NewReader(out.Bytes()[front:]), int64(out.Len()-front)); err != nil || f.Code() != nil {
		t.Errorf("without code: %v", err)
	}
	if _, err := OpenFile(bytes.NewReader(out.Bytes()[:out.Len()-3000]), int64(out.Len()-3000)); err == nil {
		t.Error("a file that lacks its end was taken")
	}
	if err := WriteFile(ctx, io.Discard, app, Part{boardJS, App{Project: "q", Env: "board"}}); err == nil {
		t.Error("another project's board is in the file")
	}
	var moved bytes.Buffer
	w = tar.NewWriter(&moved)
	for r := tar.NewReader(bytes.NewReader(out.Bytes())); ; {
		h, err := r.Next()
		if err != nil {
			break
		}
		h.Name = strings.Replace(h.Name, "with/board/", "with/other/", 1)
		_ = w.WriteHeader(h)
		_, _ = io.Copy(w, r)
	}
	_ = w.Close()
	if _, err := OpenFile(bytes.NewReader(moved.Bytes()), int64(moved.Len())); err == nil || !strings.Contains(err.Error(), "p/board doesn't belong") {
		t.Errorf("an environment under another's name was taken: %v", err)
	}
}
