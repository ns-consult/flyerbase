package hosting

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/event"
)

const (
	// sending is how many files Remote uploads at a time.
	sending = 8
	// sendingBytes is how much of them. The gateway gives each request 30 seconds to
	// arrive, so on a slow line large files must not share it.
	sendingBytes = MaxFile
)

// Remote does over a DeployAPI what Env does by itself.
type Remote struct {
	deploytoken.Client
}

// refused are the refusals of the API that are errors of this package.
var refused = map[string]error{"invalid": ErrInvalid, "not_found": ErrNotFound, "conflict": ErrConflict, "live": ErrLive}

// call sends one request. again says that the API may get it twice.
func (r Remote) call(ctx context.Context, again bool, method, path string, body []byte, out any) error {
	return r.Call(ctx, again, method, path, body, out, refused)
}

func sitePath(site string, more ...string) string {
	p := "/v1/sites/" + url.PathEscape(site)
	for _, m := range more {
		p += "/" + url.PathEscape(m)
	}
	return p
}

func (m *move) pointer() *Pointer {
	if m == nil {
		return nil
	}
	m.Event = &event.Event{Time: m.Time, AuthID: m.By}
	return &m.Pointer
}

// post sends in as JSON.
func (r Remote) post(ctx context.Context, again bool, path string, in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return r.call(ctx, again, http.MethodPost, path, raw, out)
}

// Upload is Env.Upload over the API.
func (r Remote) Upload(ctx context.Context, site string, m *Manifest, local map[string]string) (string, int, error) {
	if err := ValidName("site", site); err != nil {
		return "", 0, err
	}
	if err := m.check(); err != nil { // before anything is sent
		return "", 0, err
	}
	files, sizes := map[string]string{}, map[string]int64{} // by hash, the path of a file with that content
	for p, f := range m.Files {
		files[f.Hash], sizes[f.Hash] = local[p], f.Size
	}
	sent := 0
	for {
		var got uploaded
		if err := r.post(ctx, true, sitePath(site, "releases"), m, &got); err != nil {
			return "", sent, err
		}
		if len(got.Missing) == 0 {
			if got.Release != m.ID() {
				return "", sent, fmt.Errorf("the API made release %q of what is %s here: it doesn't know all of the site's settings, so it needs a newer version", got.Release, m.ID())
			}
			return got.Release, sent, nil
		}
		if sent > 0 {
			return "", sent, fmt.Errorf("%d files are missing after the upload", len(got.Missing))
		}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(sending)
		room := semaphore.NewWeighted(sendingBytes)
		for _, hash := range got.Missing {
			name, ok := files[hash]
			if !ok {
				return "", 0, fmt.Errorf("the API asks for %q, which isn't in the release", hash)
			}
			g.Go(func() error {
				if err := room.Acquire(gctx, sizes[hash]); err != nil {
					return err
				}
				defer room.Release(sizes[hash])
				raw, err := readLimited(name)
				if err != nil {
					return err
				}
				if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != hash {
					return fmt.Errorf("%w: %s changed while deploying", ErrInvalid, name)
				}
				return r.call(gctx, true, http.MethodPut, sitePath(site, "files", hash), raw, &struct{}{})
			})
		}
		if err := g.Wait(); err != nil {
			return "", 0, err
		}
		sent = len(got.Missing)
	}
}

// Compare is Env.Compare over the API.
func (r Remote) Compare(ctx context.Context, site, channel string, m *Manifest) (*Changes, error) {
	return r.compare(ctx, site, channel, map[string]any{"manifest": m})
}

// CompareStored is Env.CompareStored over the API.
func (r Remote) CompareStored(ctx context.Context, site, channel, release string) (*Changes, error) {
	return r.compare(ctx, site, channel, map[string]any{"release": release})
}

func (r Remote) compare(ctx context.Context, site, channel string, in any) (*Changes, error) {
	if err := validNames(site, channel); err != nil {
		return nil, err
	}
	var out Changes
	if err := r.post(ctx, true, sitePath(site, "channels", channel, "compare"), in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func validNames(site, channel string) error {
	if err := ValidName("site", site); err != nil {
		return err
	}
	return ValidName("channel", channel)
}

func (r Remote) move(ctx context.Context, site, channel, what string, in any) (*Pointer, error) {
	if err := validNames(site, channel); err != nil {
		return nil, err
	}
	var out moved
	if err := r.post(ctx, false, sitePath(site, "channels", channel, what), in, &out); err != nil {
		return nil, err
	}
	return out.Move.pointer(), nil
}

// Release is Env.Release over the API, which knows by itself who moves the channel.
func (r Remote) Release(ctx context.Context, site, channel, release string, _ event.Origin) (*Pointer, error) {
	return r.move(ctx, site, channel, "release", map[string]string{"release": release})
}

// ReleaseUntil is Env.ReleaseUntil over the API.
func (r Remote) ReleaseUntil(ctx context.Context, site, channel, release string, expires time.Time, _ event.Origin) (*Pointer, error) {
	end := never
	if !expires.IsZero() {
		end = expires.Format(time.RFC3339)
	}
	return r.move(ctx, site, channel, "release", map[string]string{"release": release, "expires": end})
}

// Rollback is Env.Rollback over the API.
func (r Remote) Rollback(ctx context.Context, site, channel, release string, _ event.Origin) (*Pointer, error) {
	return r.move(ctx, site, channel, "rollback", map[string]string{"release": release})
}

// Remove is Env.Remove over the API.
func (r Remote) Remove(ctx context.Context, site, channel string, _ event.Origin) (*Removed, error) {
	if err := validNames(site, channel); err != nil {
		return nil, err
	}
	var out Removed
	if err := r.call(ctx, false, http.MethodDelete, sitePath(site, "channels", channel), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Channels is Env.Channels over the API, with those that the token is for.
func (r Remote) Channels(ctx context.Context, site string) ([]Pointer, error) {
	if err := ValidName("site", site); err != nil {
		return nil, err
	}
	return r.list(ctx, sitePath(site, "channels"))
}

// History is Env.History over the API.
func (r Remote) History(ctx context.Context, site, channel string) ([]Pointer, error) {
	if err := validNames(site, channel); err != nil {
		return nil, err
	}
	return r.list(ctx, sitePath(site, "channels", channel, "history"))
}

func (r Remote) list(ctx context.Context, path string) ([]Pointer, error) {
	var all []*move
	if err := r.call(ctx, true, http.MethodGet, path, nil, &all); err != nil {
		return nil, err
	}
	out := make([]Pointer, len(all))
	for i, m := range all {
		out[i] = *m.pointer()
	}
	return out, nil
}
