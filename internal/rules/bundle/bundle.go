// Package bundle publishes a ruleset directory as an OCI artifact and
// fetches it back (issue #476). The artifact holds the ruleset's files in
// one tar layer, and its manifest names the ruleset revision, so a puller
// can check it got exactly the ruleset that was pushed: the revision is a
// hash of the files (rules.LoadDir), so files that don't hash to it are
// refused. Signing and verifying the artifact is the next step (#476).
package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// Media types of a ruleset bundle.
const (
	ConfigMediaType types.MediaType = "application/vnd.flyerbase.ruleset.config.v1+json"
	LayerMediaType  types.MediaType = "application/vnd.flyerbase.ruleset.v1.tar+gzip"
	// RevisionAnnotation on the manifest is the ruleset revision (rs-...).
	RevisionAnnotation = "dev.flyerbase.ruleset.revision"
)

// MaxSize bounds a bundle's files, compressed and uncompressed.
const MaxSize = 8 << 20

// Keychain finds registry credentials: the Docker config and credential
// helpers, then Google's (application default credentials, which on GKE
// is the workload identity) for gcr.io and pkg.dev registries.
var Keychain = authn.NewMultiKeychain(authn.DefaultKeychain, google.Keychain)

// ErrInvalid wraps every reason a bundle is refused.
var ErrInvalid = errors.New("invalid ruleset bundle")

// files lists the ruleset files of dir that go in a bundle: the schema,
// the policies and any JSON manifests next to them (paths.json).
func files(dir string) ([]string, error) {
	var out []string
	for _, pat := range []string{"*.cedarschema", "*.cedar", "*.json"} {
		m, err := filepath.Glob(filepath.Join(dir, pat))
		if err != nil {
			return nil, err
		}
		out = append(out, m...)
	}
	sort.Strings(out)
	return out, nil
}

// Pack validates the ruleset in dir and returns it as a bundle image, with
// its revision. The same files always give the same digest.
func Pack(dir string) (v1.Image, string, error) {
	rs, err := rules.LoadDir(dir)
	if err != nil {
		return nil, "", err
	}
	paths, err := files(dir)
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	tw := tar.NewWriter(gz)
	total := 0
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, "", err
		}
		if total += len(b); total > MaxSize {
			return nil, "", fmt.Errorf("%w: files larger than %d bytes", ErrInvalid, MaxSize)
		}
		if err := tw.WriteHeader(&tar.Header{Name: filepath.Base(p), Mode: 0o644, Size: int64(len(b)), Format: tar.FormatPAX}); err != nil {
			return nil, "", err
		}
		if _, err := tw.Write(b); err != nil {
			return nil, "", err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, "", err
	}
	if err := gz.Close(); err != nil {
		return nil, "", err
	}
	img, err := mutate.Append(mutate.ConfigMediaType(mutate.MediaType(empty.Image, types.OCIManifestSchema1), ConfigMediaType),
		mutate.Addendum{Layer: static.NewLayer(buf.Bytes(), LayerMediaType)})
	if err != nil {
		return nil, "", err
	}
	img, ok := mutate.Annotations(img, map[string]string{
		RevisionAnnotation:                 rs.Revision,
		"org.opencontainers.image.title":   "flyerbase ruleset " + rs.Revision,
		"org.opencontainers.image.source":  "https://github.com/ns-consult/flyerbase",
		"org.opencontainers.image.version": rs.Revision,
	}).(v1.Image)
	if !ok {
		return nil, "", errors.New("bundle: annotations dropped the image type")
	}
	return img, rs.Revision, nil
}

// Push packs dir and pushes it to ref (a tag or repository), and returns
// the digest-pinned reference to pull it by and the ruleset revision.
func Push(ctx context.Context, dir, ref string, opts ...remote.Option) (string, string, error) {
	img, rev, err := Pack(dir)
	if err != nil {
		return "", "", err
	}
	r, err := name.ParseReference(ref)
	if err != nil {
		return "", "", err
	}
	if err := remote.Write(r, img, append([]remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(Keychain)}, opts...)...); err != nil {
		return "", "", err
	}
	d, err := img.Digest()
	if err != nil {
		return "", "", err
	}
	return r.Context().Digest(d.String()).String(), rev, nil
}

// Pull fetches the bundle at ref, which must name a digest, writes its
// files into dir (which must be empty or not exist), checks that they
// load as a ruleset whose revision is the one the manifest names, and
// returns that revision.
func Pull(ctx context.Context, ref, dir string, opts ...remote.Option) (string, error) {
	d, err := name.NewDigest(ref)
	if err != nil {
		return "", fmt.Errorf("%w: pull by digest (repo@sha256:...), not by tag: %w", ErrInvalid, err)
	}
	img, err := remote.Image(d, append([]remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(Keychain)}, opts...)...)
	if err != nil {
		return "", err
	}
	return Unpack(img, dir)
}

// Unpack writes a bundle image's files into dir and checks them as Pull
// does.
func Unpack(img v1.Image, dir string) (string, error) {
	m, err := img.Manifest()
	if err != nil {
		return "", err
	}
	want := m.Annotations[RevisionAnnotation]
	if m.Config.MediaType != ConfigMediaType || want == "" {
		return "", fmt.Errorf("%w: not a ruleset bundle (config %s, revision %q)", ErrInvalid, m.Config.MediaType, want)
	}
	if len(m.Layers) != 1 || m.Layers[0].MediaType != LayerMediaType || m.Layers[0].Size > MaxSize {
		return "", fmt.Errorf("%w: want one %s layer of at most %d bytes", ErrInvalid, LayerMediaType, MaxSize)
	}
	layers, err := img.Layers()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if ents, _ := os.ReadDir(dir); len(ents) > 0 {
		return "", fmt.Errorf("bundle: %s is not empty", dir)
	}
	rc, err := layers[0].Compressed() // checks the layer digest as it reads
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	if err := untar(rc, dir); err != nil {
		return "", err
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if rs.Revision != want {
		return "", fmt.Errorf("%w: files are revision %s, manifest says %s", ErrInvalid, rs.Revision, want)
	}
	return rs.Revision, nil
}

func untar(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(io.LimitReader(r, MaxSize+1))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	tr := tar.NewReader(gz)
	total := int64(0)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		ext := filepath.Ext(h.Name)
		if h.Typeflag != tar.TypeReg || h.Name != filepath.Base(h.Name) || strings.HasPrefix(h.Name, ".") ||
			(ext != ".cedar" && ext != ".cedarschema" && ext != ".json") {
			return fmt.Errorf("%w: unexpected entry %q", ErrInvalid, h.Name)
		}
		if total += h.Size; total > MaxSize {
			return fmt.Errorf("%w: files larger than %d bytes", ErrInvalid, MaxSize)
		}
		f, err := os.OpenFile(filepath.Join(dir, h.Name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, io.LimitReader(tr, h.Size))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}
