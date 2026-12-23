package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

const quickstart = "../../../examples/quickstart/rules"

func registryHost(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func TestPushPull(t *testing.T) {
	ctx := context.Background()
	host := registryHost(t)
	ref, rev, err := Push(ctx, quickstart, host+"/rules/quickstart:latest")
	if err != nil {
		t.Fatal(err)
	}
	want, err := rules.LoadDir(quickstart)
	if err != nil {
		t.Fatal(err)
	}
	if rev != want.Revision || !strings.Contains(ref, "@sha256:") {
		t.Fatalf("push: %s %s, want revision %s and a digest ref", ref, rev, want.Revision)
	}
	// The same files push to the same digest.
	ref2, _, err := Push(ctx, quickstart, host+"/rules/quickstart:again")
	if err != nil || ref2 != ref {
		t.Fatalf("second push: %s %v, want %s", ref2, err, ref)
	}

	dir := filepath.Join(t.TempDir(), "out")
	got, err := Pull(ctx, ref, dir)
	if err != nil || got != rev {
		t.Fatalf("pull: %s %v, want %s", got, err, rev)
	}
	for _, f := range []string{"schema.cedarschema", "notes.cedar"} {
		a, _ := os.ReadFile(filepath.Join(quickstart, f))
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil || !bytes.Equal(a, b) {
			t.Fatalf("%s differs after pull: %v", f, err)
		}
	}

	// By tag is refused: only a digest says which ruleset it is.
	if _, err := Pull(ctx, host+"/rules/quickstart:latest", t.TempDir()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("pull by tag: %v", err)
	}
	// Into a directory that already holds files is refused.
	if _, err := Pull(ctx, ref, dir); err == nil {
		t.Fatal("pull into a non-empty directory")
	}
}

// bundle builds an image by hand, to make bundles Push never would.
func bundle(t *testing.T, rev string, entries map[string]string) v1.Image {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for n, body := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	img, err := mutate.Append(mutate.ConfigMediaType(mutate.MediaType(empty.Image, types.OCIManifestSchema1), ConfigMediaType),
		mutate.Addendum{Layer: static.NewLayer(buf.Bytes(), LayerMediaType)})
	if err != nil {
		t.Fatal(err)
	}
	return mutate.Annotations(img, map[string]string{RevisionAnnotation: rev}).(v1.Image)
}

func TestUnpackRefuses(t *testing.T) {
	schema, _ := os.ReadFile(filepath.Join(quickstart, "schema.cedarschema"))
	policies, _ := os.ReadFile(filepath.Join(quickstart, "notes.cedar"))
	good := map[string]string{"schema.cedarschema": string(schema), "notes.cedar": string(policies)}
	rs, err := rules.LoadDir(quickstart)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Unpack(bundle(t, rs.Revision, good), t.TempDir()); err != nil || got != rs.Revision {
		t.Fatalf("hand-made good bundle: %s %v", got, err)
	}

	widened := map[string]string{"schema.cedarschema": string(schema),
		"notes.cedar": string(policies) + "\npermit (principal, action, resource);\n"}
	for name, img := range map[string]v1.Image{
		// Files changed after the revision was computed: a different ruleset.
		"tampered":    bundle(t, rs.Revision, widened),
		"no revision": bundle(t, "", good),
		"traversal":   bundle(t, rs.Revision, map[string]string{"../schema.cedarschema": string(schema), "notes.cedar": string(policies)}),
		"other file":  bundle(t, rs.Revision, map[string]string{"schema.cedarschema": string(schema), "notes.cedar": string(policies), "run.sh": "echo"}),
		"invalid":     bundle(t, "rs-x", map[string]string{"schema.cedarschema": string(schema), "notes.cedar": "permit (principal, action, resource) when { resource.nope };"}),
	} {
		dir := t.TempDir()
		if _, err := Unpack(img, dir); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "schema.cedarschema")); err == nil {
			t.Errorf("%s: wrote outside the directory", name)
		}
	}

	// An ordinary container image is not a bundle.
	host := registryHost(t)
	r, _ := name.ParseReference(host + "/app:v1")
	if err := remote.Write(r, empty.Image); err != nil {
		t.Fatal(err)
	}
	d, _ := empty.Image.Digest()
	if _, err := Pull(context.Background(), r.Context().Digest(d.String()).String(), t.TempDir()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("container image: %v", err)
	}
}
