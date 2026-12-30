package hosting

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/storage"
)

// Limits of the deploy API.
const (
	// maxManifest is the largest list of files that a deploy may send.
	maxManifest = 16 << 20
	// maxFiles is how many files a release that comes this way may have.
	maxFiles = 50_000
	// maxPath is the longest URL path of a file, in bytes.
	maxPath = 1024
	// maxReceiving is how many files are taken in at a time, each on disk until its
	// content is checked. The others wait.
	maxReceiving = 16
	// maxUpload is how long one file may take to arrive.
	maxUpload = 5 * time.Minute
	// storeChecks is how many requests to the store look for files at a time.
	storeChecks = 32
)

// never is the end of a channel that has none, in a request.
const never = "never"

var hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// DeployAPI lets the holder of a deploy token (internal/deploytoken) do over HTTP
// what `flyerbase hosting` does with NATS and the object store: deploy, release, roll
// back, remove, compare and list, for the sites and channels that the token names.
// docs/hosting.md lists the requests.
type DeployAPI struct {
	Env Env
	// Verifier checks tokens for the audience of deploy tokens, and no other.
	Verifier *authn.Verifier
	// TempDir is where files are kept while their content is checked. Default the
	// system's.
	TempDir string

	once      sync.Once
	receiving chan struct{}
}

// move is a Pointer as the API gives it, with when it was made and by which
// credential.
type move struct {
	Pointer
	Time time.Time `json:"time"`
	By   string    `json:"by,omitempty"`
}

func moveOf(p *Pointer) *move {
	if p == nil {
		return nil
	}
	return &move{Pointer: *p, Time: p.Event.Time, By: p.Event.AuthID}
}

// deployCall is one request whose caller is known.
type deployCall struct {
	http.ResponseWriter
	*http.Request
	claims        *deploytoken.Claims
	site, channel string
}

// errNoGrant is the refusal of what a token doesn't allow.
var errNoGrant = errors.New("this credential doesn't allow that")

// errTooLarge is a request that is larger than allowed.
var errTooLarge = errors.New("too large")

// Handler serves the API under /v1/sites/.
func (a *DeployAPI) Handler() http.Handler {
	a.once.Do(func() { a.receiving = make(chan struct{}, maxReceiving) })
	mux := http.NewServeMux()
	site := func(pattern string, h func(deployCall) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { a.serve(w, r, h) })
	}
	site("PUT /v1/sites/{site}/files/{hash}", a.putFile)
	site("POST /v1/sites/{site}/releases", a.addRelease)
	site("GET /v1/sites/{site}/channels", a.channels)
	site("GET /v1/sites/{site}/channels/{channel}/history", a.history)
	site("POST /v1/sites/{site}/channels/{channel}/compare", a.compare)
	site("POST /v1/sites/{site}/channels/{channel}/release", a.release)
	site("POST /v1/sites/{site}/channels/{channel}/rollback", a.rollback)
	site("DELETE /v1/sites/{site}/channels/{channel}", a.remove)
	return mux
}

func (a *DeployAPI) serve(w http.ResponseWriter, r *http.Request, h func(deployCall) (any, error)) {
	w.Header().Set("Cache-Control", "no-store")
	c := deployCall{ResponseWriter: w, Request: r, site: r.PathValue("site"), channel: r.PathValue("channel")}
	tok, ok := authn.BearerToken(r)
	if !ok {
		answer(w, http.StatusUnauthorized, "unauthenticated", "a deploy token is needed")
		return
	}
	raw, err := a.Verifier.Verify(r.Context(), tok)
	if err != nil && !errors.Is(err, authn.ErrInvalid) {
		slog.Error("hosting: verify a deploy token", "err", err)
		answer(w, http.StatusServiceUnavailable, "unavailable", "the token can't be checked now")
		return
	}
	if err == nil {
		c.claims, err = deploytoken.Parse(raw)
	}
	if err != nil {
		answer(w, http.StatusUnauthorized, "unauthenticated", "this is no valid deploy token of this environment")
		return
	}
	// Whatever the request is, first whether the caller may have to do with this at
	// all, so that a refusal says nothing about what there is.
	allowed := c.claims.Site(c.site)
	if c.channel != "" {
		allowed = c.claims.Channel(c.site, c.channel)
	}
	var out any
	if err = errNoGrant; allowed {
		out, err = h(c)
	}
	if err == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	switch {
	case errors.Is(err, errNoGrant):
		answer(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, errTooLarge):
		answer(w, http.StatusRequestEntityTooLarge, "too_large", err.Error())
	case errors.Is(err, ErrLive):
		answer(w, http.StatusBadRequest, "live", err.Error())
	case errors.Is(err, ErrInvalid):
		answer(w, http.StatusBadRequest, "invalid", err.Error())
	case errors.Is(err, ErrNotFound):
		answer(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrConflict):
		answer(w, http.StatusConflict, "conflict", err.Error())
	case r.Context().Err() != nil:
	default:
		slog.Error("hosting: deploy API", "site", c.site, "channel", c.channel, "err", err)
		answer(w, http.StatusInternalServerError, "internal", "internal error")
	}
}

func answer(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "message": msg})
}

// origin is who a move is by: the credential, and who used it.
func (a *DeployAPI) origin(c deployCall) event.Origin {
	return event.Origin{Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/hosting", a.Env.Project, a.Env.Env),
		AuthType: event.AuthOperator, AuthID: c.claims.Name, Operator: c.claims.By, Sensitivity: event.Internal}
}

// body reads a JSON request.
func (c deployCall) body(limit int64, into any) error {
	raw, err := io.ReadAll(http.MaxBytesReader(c.ResponseWriter, c.Body, limit))
	var tooLong *http.MaxBytesError
	if errors.As(err, &tooLong) {
		return fmt.Errorf("%w: the request has more than %d bytes", errTooLarge, limit)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

// putFile stores one file of a site under the hash of its content.
func (a *DeployAPI) putFile(c deployCall) (any, error) {
	hash, ctx := c.PathValue("hash"), c.Context()
	if !hashPattern.MatchString(hash) {
		return nil, fmt.Errorf("%w: %q is not a sha256 in lower case hex", ErrInvalid, hash)
	}
	if c.ContentLength > MaxFile {
		return nil, fmt.Errorf("%w: a file has at most %d bytes", errTooLarge, MaxFile)
	}
	select {
	case a.receiving <- struct{}{}:
		defer func() { <-a.receiving }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// A caller that stops sending gives its place back.
	_ = http.NewResponseController(c.ResponseWriter).SetReadDeadline(time.Now().Add(maxUpload))
	f, err := os.CreateTemp(a.TempDir, "deploy-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), http.MaxBytesReader(c.ResponseWriter, c.Body, MaxFile))
	var tooLong *http.MaxBytesError
	switch {
	case errors.As(err, &tooLong):
		return nil, fmt.Errorf("%w: a file has at most %d bytes", errTooLarge, MaxFile)
	case err != nil && ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, err
	case hex.EncodeToString(sum.Sum(nil)) != hash:
		return nil, fmt.Errorf("%w: the content has another hash than %s", ErrInvalid, hash)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	// The release says each file's type. This is only what the bucket shows.
	if err := a.Env.Blobs.Put(ctx, a.Env.BlobKey(c.site, hash), f, n, "application/octet-stream"); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// uploaded is the answer to a release: its id once all of its files are there, and
// until then the hashes of those that aren't.
type uploaded struct {
	Release string   `json:"release,omitempty"`
	Missing []string `json:"missing"`
}

// addRelease stores a release if all of its files are.
func (a *DeployAPI) addRelease(c deployCall) (any, error) {
	var m Manifest
	if err := c.body(maxManifest, &m); err != nil {
		return nil, err
	}
	if err := m.check(); err != nil {
		return nil, err
	}
	ctx := c.Context()
	missing, err := a.Env.missing(ctx, c.site, &m)
	if err != nil || len(missing) > 0 {
		return uploaded{Missing: missing}, err
	}
	id := m.ID()
	raw, err := json.Marshal(&m)
	if err != nil {
		return nil, err
	}
	key := a.Env.ManifestKey(c.site, id)
	// An id is short enough that somebody could make two releases with the same one.
	// The one that is there stays: somebody may have looked at it, or serve it.
	there, err := a.Env.Blobs.Get(ctx, key)
	if errors.Is(err, storage.ErrNotFound) {
		there = raw
		if err = a.Env.Blobs.Put(storage.OnlyNew(ctx), key, bytes.NewReader(raw), int64(len(raw)), "application/json"); errors.Is(err, storage.ErrTaken) {
			there, err = a.Env.Blobs.Get(ctx, key) // stored in between
		}
	}
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(there, raw) {
		return nil, fmt.Errorf("%w: another release has the id %s", ErrInvalid, id)
	}
	return uploaded{Release: id, Missing: []string{}}, nil
}

// missing are the hashes of a release's files that aren't stored, in order.
func (e Env) missing(ctx context.Context, site string, m *Manifest) ([]string, error) {
	sizes := map[string]int64{}
	for _, f := range m.Files {
		if n, ok := sizes[f.Hash]; ok && n != f.Size {
			return nil, fmt.Errorf("%w: two sizes for the content %s", ErrInvalid, f.Hash)
		}
		sizes[f.Hash] = f.Size
	}
	missing := []string{}
	var mu sync.Mutex
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(storeChecks)
	for hash, size := range sizes {
		g.Go(func() error {
			n, _, err := e.Blobs.Head(ctx, e.BlobKey(site, hash))
			switch {
			case errors.Is(err, storage.ErrNotFound):
				mu.Lock()
				missing = append(missing, hash)
				mu.Unlock()
				return nil
			case err != nil:
				return err
			case n != size:
				return fmt.Errorf("%w: the content %s has %d bytes, not %d", ErrInvalid, hash, n, size)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	slices.Sort(missing)
	return missing, nil
}

// check refuses a manifest that Scan would never make.
func (m *Manifest) check() error {
	if len(m.Files) == 0 || len(m.Files) > maxFiles {
		return fmt.Errorf("%w: a release has 1 to %d files, not %d", ErrInvalid, maxFiles, len(m.Files))
	}
	printable := func(s string) bool { return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl) }
	for p, f := range m.Files {
		switch {
		case !strings.HasPrefix(p, "/") || p == "/" || path.Clean(p) != p || len(p) > maxPath || !printable(p):
			return fmt.Errorf("%w: %q is not the path of a file", ErrInvalid, p)
		case !hashPattern.MatchString(f.Hash):
			return fmt.Errorf("%w: %s: %q is not a sha256 in lower case hex", ErrInvalid, p, f.Hash)
		case f.Size < 0 || f.Size > MaxFile:
			return fmt.Errorf("%w: %s: a file has at most %d bytes", ErrInvalid, p, MaxFile)
		case len(f.ContentType) > 200 || !printable(f.ContentType):
			return fmt.Errorf("%w: %s: content type %q", ErrInvalid, p, f.ContentType)
		}
	}
	_, err := m.Config.compile()
	return err
}

// channels lists the channels that the token allows to change.
func (a *DeployAPI) channels(c deployCall) (any, error) {
	all, err := a.Env.Channels(c.Context(), c.site)
	if err != nil {
		return nil, err
	}
	out := []*move{}
	for i := range all {
		if c.claims.Channel(c.site, all[i].Channel) {
			out = append(out, moveOf(&all[i]))
		}
	}
	return out, nil
}

func (a *DeployAPI) history(c deployCall) (any, error) {
	all, err := a.Env.History(c.Context(), c.site, c.channel)
	if err != nil {
		return nil, err
	}
	out := make([]*move, len(all))
	for i := range all {
		out[i] = moveOf(&all[i])
	}
	return out, nil
}

// compare says what a manifest, a stored release or a rollback would change.
func (a *DeployAPI) compare(c deployCall) (any, error) {
	var in struct {
		Manifest *Manifest `json:"manifest"`
		Release  string    `json:"release"`
	}
	if err := c.body(maxManifest, &in); err != nil {
		return nil, err
	}
	if in.Manifest == nil {
		return a.Env.CompareStored(c.Context(), c.site, c.channel, in.Release)
	}
	if err := in.Manifest.check(); err != nil {
		return nil, err
	}
	return a.Env.Compare(c.Context(), c.site, c.channel, in.Manifest)
}

// moved is the answer to a move: null if the channel served that already.
type moved struct {
	Move *move `json:"move"`
}

func (a *DeployAPI) release(c deployCall) (any, error) {
	var in struct {
		Release string `json:"release"`
		// Expires is the channel's new end, "never" for none. Left out, it keeps the
		// one that it has.
		Expires string `json:"expires"`
	}
	if err := c.body(64<<10, &in); err != nil {
		return nil, err
	}
	if !releasePattern.MatchString(in.Release) {
		return nil, fmt.Errorf("%w: release %q of %s", ErrNotFound, in.Release, c.site)
	}
	var p *Pointer
	var err error
	if in.Expires == "" {
		p, err = a.Env.Release(c.Context(), c.site, c.channel, in.Release, a.origin(c))
	} else {
		var end time.Time
		if in.Expires != never {
			if end, err = time.Parse(time.RFC3339, in.Expires); err != nil || end.Nanosecond() != 0 || !end.After(time.Now()) {
				return nil, fmt.Errorf("%w: expires %q is neither a whole second to come nor never", ErrInvalid, in.Expires)
			}
			end = end.UTC()
		}
		p, err = a.Env.ReleaseUntil(c.Context(), c.site, c.channel, in.Release, end, a.origin(c))
	}
	return a.log(c, p, err)
}

func (a *DeployAPI) rollback(c deployCall) (any, error) {
	var in struct {
		Release string `json:"release"`
	}
	if err := c.body(64<<10, &in); err != nil {
		return nil, err
	}
	if in.Release != "" && !releasePattern.MatchString(in.Release) {
		return nil, fmt.Errorf("%w: release %q of %s", ErrNotFound, in.Release, c.site)
	}
	p, err := a.Env.Rollback(c.Context(), c.site, c.channel, in.Release, a.origin(c))
	return a.log(c, p, err)
}

func (a *DeployAPI) log(c deployCall, p *Pointer, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if p != nil {
		slog.Info("hosting: moved", "site", c.site, "channel", c.channel, "release", p.Release, "credential", c.claims.Name, "by", c.claims.By)
	}
	return moved{moveOf(p)}, nil
}

func (a *DeployAPI) remove(c deployCall) (any, error) {
	r, err := a.Env.Remove(c.Context(), c.site, c.channel, a.origin(c))
	if err != nil {
		return nil, err
	}
	slog.Info("hosting: taken down", "site", c.site, "channel", c.channel, "credential", c.claims.Name, "by", c.claims.By)
	return r, nil
}
