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
	if err := WriteFile(ctx, from, app, &out); err != nil {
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
