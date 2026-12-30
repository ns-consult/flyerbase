package storage

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// firebasePrefix is where Firebase's own SDK looks for files.
const firebasePrefix = "/v0/b/"

// errChanged says that an object isn't the one that was asked about any more.
var errChanged = errors.New("the file changed meanwhile")

// Opener is a store that can read a part of an object.
type Opener interface {
	// Open reads length bytes from start of the object that info is of, or
	// returns errChanged if there is another one by now.
	Open(ctx context.Context, key string, info Info, start, length int64) (io.ReadCloser, error)
}

// ParseFirebaseBuckets reads the -firebase-buckets flag: pairs such as
// shop.appspot.com=uploads with commas between them.
func ParseFirebaseBuckets(list string) (map[string]string, error) {
	out := map[string]string{}
	for pair := range strings.SplitSeq(list, ",") {
		if pair = strings.TrimSpace(pair); pair == "" {
			continue
		}
		sdk, bucket, ok := strings.Cut(pair, "=")
		if !ok || sdk == "" || strings.ContainsAny(sdk, "/: ") {
			return nil, fmt.Errorf("%q isn't a pair such as shop.appspot.com=uploads", pair)
		}
		if _, err := subject.Object("p", "e", bucket, "x"); err != nil {
			return nil, fmt.Errorf("%q: %q can't be the name of a bucket", pair, bucket)
		}
		if _, twice := out[sdk]; twice {
			return nil, fmt.Errorf("%q is there twice", sdk)
		}
		out[sdk] = bucket
	}
	return out, nil
}

// firebaseFile is a file's metadata as Firebase's SDK reads it.
type firebaseFile struct {
	Name           string `json:"name"`
	Bucket         string `json:"bucket"`
	Generation     string `json:"generation"`
	Metageneration string `json:"metageneration"`
	ContentType    string `json:"contentType"`
	TimeCreated    string `json:"timeCreated,omitempty"`
	Updated        string `json:"updated,omitempty"`
	Size           string `json:"size"`
	MD5Hash        string `json:"md5Hash,omitempty"`
	DownloadTokens string `json:"downloadTokens"`
}

// firebase answers Firebase's own SDK:
//
//	GET /v0/b/{SDK bucket}/o/{name}             the file's metadata
//	GET /v0/b/{SDK bucket}/o/{name}?alt=media   the file, or the part of it that Range asks for
//
// With &token= and the downloadTokens of the metadata, the second is for anybody.
//
//	GET /v0/b/{SDK bucket}/o?prefix=a/&delimiter=/   the folders and the files right in a/
//	POST /v0/b/{SDK bucket}/o?name=…                 uploads a file (multipart)
//	DELETE /v0/b/{SDK bucket}/o/{name}               deletes the file
//
// The name is one part of the path, with %2F for its slashes.
func (a *API) firebase(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	media := r.URL.Query().Get("alt") == "media"
	if media {
		// A file that is opened here must not run as a page of this host.
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	path := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), firebasePrefix), "/")
	sdkBucket, err := url.PathUnescape(path[0])
	bucket, ok := a.FirebaseBuckets[sdkBucket]
	if err != nil || !ok || len(path) < 2 || len(path) > 3 || path[1] != "o" {
		failFirebase(w, http.StatusNotFound, "Not found. The bucket isn't one of -firebase-buckets, or the file's name isn't one part of the path, with %2F for its slashes.")
		return
	}
	reads := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch {
	case len(path) == 2 && reads:
		a.firebaseList(w, r, sdkBucket, bucket)
		return
	case len(path) == 2 && r.Method == http.MethodPost:
		a.firebaseUpload(w, r, sdkBucket, bucket)
		return
	case len(path) == 3 && r.Method == http.MethodDelete:
		a.firebaseDelete(w, r, bucket, path[2])
		return
	case len(path) == 2 || !reads:
		failFirebase(w, http.StatusBadRequest, "This is not supported yet. Files can be read, listed, uploaded and deleted here, and their metadata can't be changed.")
		return
	}
	name, err := url.PathUnescape(path[2])
	if err != nil {
		failFirebase(w, http.StatusBadRequest, "The file's name isn't valid.")
		return
	}
	if media {
		a.firebaseMedia(w, r, bucket, name)
		return
	}
	info, err := a.mayRead(r, bucket, name)
	if err != nil {
		firebaseError(w, err)
		return
	}
	token, err := a.linkToken(bucket, name, info)
	if err != nil {
		firebaseError(w, err)
		return
	}
	reply(w, http.StatusOK, firebaseMetadata(sdkBucket, name, info, token))
}

// firebaseMetadata is a file as GET and a successful upload answer it.
func firebaseMetadata(sdkBucket, name string, info Info, token string) firebaseFile {
	out := firebaseFile{
		Name: name, Bucket: sdkBucket, ContentType: info.ContentType, MD5Hash: info.MD5Hash, Size: strconv.FormatInt(info.Size, 10),
		Generation: info.Generation, Metageneration: "1", // metadata alone never changes
		DownloadTokens: token,
	}
	if out.Generation == "" { // copied into the store and not registered
		out.Generation = strconv.FormatInt(info.Modified.UnixMicro(), 10)
	}
	if !info.Modified.IsZero() {
		out.Updated = info.Modified.UTC().Format("2006-01-02T15:04:05.000Z")
		out.TimeCreated = out.Updated
	}
	return out
}

// asBearer is r with a token that came as Authorization: Firebase TOKEN, as the SDK
// sends it, in the way that all other calls have it.
func asBearer(r *http.Request) *http.Request {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Firebase") {
		return r
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

// linkToken is the token of a link to the file that info is of. All instances work out
// the same one from their common key, so none is kept, and it is over as soon as
// something else has the name.
func (a *API) linkToken(bucket, name string, info Info) (string, error) {
	from := a.PageKey
	if len(from) == 0 {
		from = processPageKey()
	}
	k, err := hkdf.Key(sha256.New, from, nil, "flyerbase storage download link", 32)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, k)
	_, _ = fmt.Fprintf(mac, "%q %q %q %q %q %d", bucket, name, info.Generation, info.ETag, info.MD5Hash, info.Written.UnixNano())
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// linked is what the store holds about a file that the request has the token of. ok is
// false for any other token, which counts as none.
func (a *API) linked(r *http.Request, bucket, name string) (info Info, ok bool) {
	token := r.URL.Query().Get("token")
	store, isRegistry := a.Blobs.(Registry)
	if token == "" || !isRegistry {
		return Info{}, false
	}
	if _, err := a.check(bucket, name); err != nil {
		return Info{}, false
	}
	info, err := store.Stat(r.Context(), key(bucket, name))
	if err != nil {
		return Info{}, false
	}
	want, err := a.linkToken(bucket, name, info)
	return info, err == nil && hmac.Equal([]byte(token), []byte(want))
}

// mayOpen is what the store holds about a file whose bytes the caller may have: by the
// token of a link, or else by the rules.
func (a *API) mayOpen(r *http.Request, bucket, name string) (Info, error) {
	if info, ok := a.linked(r, bucket, name); ok {
		return info, nil
	}
	return a.mayRead(r, bucket, name)
}

// mayRead is what the store holds about a file that the caller may read.
func (a *API) mayRead(r *http.Request, bucket, name string) (Info, error) {
	ctx := r.Context()
	p, err := a.Auth.Principal(asBearer(r))
	if err != nil {
		return Info{}, err
	}
	if _, err := a.check(bucket, name); err != nil {
		return Info{}, err
	}
	store, ok := a.Blobs.(Registry)
	if !ok {
		return Info{}, errors.New("this store has no metadata")
	}
	info, err := store.Stat(ctx, key(bucket, name))
	if errors.Is(err, ErrNotFound) {
		// Answer as a denial would for callers who may not read it.
		if _, derr := a.authorizeRead(ctx, p, bucket, false, name, 0, "application/octet-stream", false); derr != nil {
			return Info{}, derr
		}
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, fmt.Errorf("store: %w", err)
	}
	_, err = a.authorizeRead(ctx, p, bucket, false, name, info.Size, info.ContentType, true)
	return info, err
}

func (a *API) firebaseMedia(w http.ResponseWriter, r *http.Request, bucket, name string) {
	info, err := a.mayOpen(r, bucket, name)
	if err != nil {
		firebaseError(w, err)
		return
	}
	store, ok := a.Blobs.(Opener)
	if !ok {
		firebaseError(w, errors.New("this store can't read a part of a file"))
		return
	}
	var (
		body          io.ReadCloser
		start, length int64
		part          bool
	)
	for try := 0; ; try++ {
		if start, length, part, ok = byteRange(r.Header, info.Size); !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
			failFirebase(w, http.StatusRequestedRangeNotSatisfiable, "The file has no bytes in this range.")
			return
		}
		if r.Method == http.MethodHead {
			break
		}
		var err error
		if body, err = store.Open(r.Context(), key(bucket, name), info, start, length); err == nil {
			defer func() { _ = body.Close() }()
			break
		}
		// It was decided about the file that was there. Another one is another question.
		if (errors.Is(err, errChanged) || errors.Is(err, ErrNotFound)) && try < 3 {
			if info, err = a.mayOpen(r, bucket, name); err == nil {
				continue
			}
		}
		firebaseError(w, err)
		return
	}
	ctype := info.ContentType
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	status := http.StatusOK
	if part {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, info.Size))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
	if body != nil {
		if _, err := io.CopyN(w, body, length); err != nil && r.Context().Err() == nil {
			slog.WarnContext(r.Context(), "a download broke off", "err", err)
		}
	}
}

// byteRange reads a Range header of one range. All others stand for the whole file,
// and so does any range of an empty file: getBytes with a limit sends one. ok is false
// if the file has no byte in the range.
func byteRange(h http.Header, size int64) (start, length int64, part, ok bool) {
	unit, spec, found := strings.Cut(h.Get("Range"), "=")
	first, last, dash := strings.Cut(strings.TrimSpace(spec), "-")
	// No answer has an ETag that If-Range could name.
	if !found || !dash || !strings.EqualFold(unit, "bytes") || size == 0 || h.Get("If-Range") != "" || !digits(first) || !digits(last) || first+last == "" {
		return 0, size, false, true
	}
	// A number that is too large comes back as the largest one.
	from, _ := strconv.ParseInt(first, 10, 64)
	to, _ := strconv.ParseInt(last, 10, 64)
	switch {
	case first == "":
		if to == 0 {
			return 0, 0, false, false
		}
		from, to = max(size-to, 0), size-1
	case last == "":
		to = size - 1
	case to < from:
		return 0, size, false, true
	}
	if from >= size {
		return 0, 0, false, false
	}
	return from, min(to, size-1) - from + 1, true, true
}

func digits(s string) bool { return strings.Trim(s, "0123456789") == "" }

// firebaseError answers with err. The messages are fixed, since those of err can name
// the bucket behind the SDK's.
func firebaseError(w http.ResponseWriter, err error) {
	status := Status(err)
	msg := "Internal error."
	switch status {
	case http.StatusBadRequest:
		msg = "The file's name or the token's claims aren't valid."
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		msg = "The token isn't valid."
	case http.StatusForbidden:
		msg = "Permission denied by the rules."
	case http.StatusNotFound:
		msg = "Not found. There is no file with this name."
	case http.StatusRequestEntityTooLarge:
		msg = "The file is larger than this service takes."
	case http.StatusServiceUnavailable:
		msg = "The rules can't decide right now. Try again."
	default:
		slog.Error("storage request failed", "err", err)
	}
	failFirebase(w, status, msg)
}

func failFirebase(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]any{"error": map[string]any{"code": status, "message": msg}})
}
