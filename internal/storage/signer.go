package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// signer makes and reads the signed addresses of a store that serves its files itself.
type signer struct {
	// BaseURL is what signed addresses begin with, e.g. http://127.0.0.1:8090.
	BaseURL func(ctx context.Context) string

	secret []byte
}

// The parameters of a signed address.
const (
	signedExpires     = "expires"
	signedDisposition = "disposition"
	signedSignature   = "signature"
)

func (s *signer) sign(key, expires, disposition string) string {
	m := hmac.New(sha256.New, s.secret)
	_ = json.NewEncoder(m).Encode([]string{key, expires, disposition})
	return hex.EncodeToString(m.Sum(nil))
}

// SignGet implements Blobs.
func (s *signer) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return s.SignGetWithDisposition(ctx, key, ttl, "")
}

// SignGetWithDisposition implements DispositionSigner.
func (s *signer) SignGetWithDisposition(ctx context.Context, key string, ttl time.Duration, contentDisposition string) (string, error) {
	if s.BaseURL == nil {
		return "", errors.New("this store has no address")
	}
	expires := strconv.FormatInt(time.Now().Add(ttl).Unix(), 10)
	q := url.Values{signedExpires: {expires}, signedSignature: {s.sign(key, expires, contentDisposition)}}
	if contentDisposition != "" {
		q.Set(signedDisposition, contentDisposition)
	}
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return s.BaseURL(ctx) + SignedPath + strings.Join(segs, "/") + "?" + q.Encode(), nil
}

// signed returns the key and the Content-Disposition of a signed address, and
// false if it isn't one or its time is over.
func (s *signer) signed(u *url.URL) (key, disposition string, ok bool) {
	key, ok = strings.CutPrefix(u.Path, SignedPath)
	q, err := url.ParseQuery(u.RawQuery)
	if !ok || err != nil {
		return "", "", false
	}
	want := 2
	if q.Has(signedDisposition) {
		want, disposition = 3, q.Get(signedDisposition)
		if disposition == "" {
			return "", "", false
		}
	}
	if len(q) != want {
		return "", "", false
	}
	for _, vs := range q {
		if len(vs) != 1 {
			return "", "", false
		}
	}
	expires := q.Get(signedExpires)
	if !hmac.Equal([]byte(q.Get(signedSignature)), []byte(s.sign(key, expires, disposition))) {
		return "", "", false
	}
	until, err := strconv.ParseInt(expires, 10, 64)
	return key, disposition, err == nil && time.Now().Before(time.Unix(until, 0))
}
