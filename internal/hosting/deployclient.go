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
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/ns-consult/flyerbase/internal/event"
)

const (
	// sending is how many files Remote uploads at a time.
	sending = 8
	// sendingBytes is how much of them. The gateway gives each request 30 seconds to
	// arrive, so on a slow line large files must not share it.
	sendingBytes = MaxFile
	// attempts is how often Remote sends a request that can safely go out again.
	attempts = 6
)

// Remote does over a DeployAPI what Env does by itself.
type Remote struct {
	// URL is where the API is, without /v1.
	URL string
	// Token gives a deploy token that is still good for a while.
	Token func(context.Context) (string, error)
	// HTTP sends the requests. It must not follow redirects: the token is for URL.
	HTTP *http.Client
	// Wait is the first pause before a request goes out again. Default half a second.
	Wait time.Duration
}

// remoteError is a refusal by the API, which is also one of this package's errors.
type remoteError struct {
	msg string
	is  error
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Unwrap() error { return e.is }

// call sends one request. again says that the API may get it twice.
func (r Remote) call(ctx context.Context, again bool, method, path string, body []byte, out any) error {
	wait := r.Wait
	if wait == 0 {
		wait = time.Second / 2
	}
	for i := 1; ; i++ {
		status, raw, err := r.send(ctx, method, path, body)
		if err == nil && status == http.StatusOK {
			return json.Unmarshal(raw, out)
		}
		if err == nil {
			err = refusal(method+" "+r.URL+path, status, raw)
		}
		// 429 comes from the limits in front of the API, so nothing has happened.
		retry := status == http.StatusTooManyRequests
		if again {
			retry = retry || status == 0 || status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
		}
		var noToken *tokenError
		if !retry || i == attempts || ctx.Err() != nil || errors.As(err, &noToken) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait << (i - 1)):
		}
	}
}

// tokenError is a deploy token that couldn't be had.
type tokenError struct{ error }

func (e *tokenError) Unwrap() error { return e.error }

func (r Remote) send(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	token, err := r.Token(ctx)
	if err != nil {
		return 0, nil, &tokenError{err}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(r.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := r.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return 0, nil, err
	}
	return res.StatusCode, raw, nil
}

// refusal is the error for an answer other than 200.
func refusal(request string, status int, raw []byte) error {
	var e struct{ Error, Message string }
	if json.Unmarshal(raw, &e) != nil || e.Message == "" {
		return fmt.Errorf("%s: %d %s", request, status, http.StatusText(status))
	}
	is := map[string]error{"invalid": ErrInvalid, "not_found": ErrNotFound, "conflict": ErrConflict, "live": ErrLive}[e.Error]
	if is == nil {
		return fmt.Errorf("%s: %s", request, e.Message)
	}
	return &remoteError{e.Message, is}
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
