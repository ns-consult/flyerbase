package storage

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // GCS-style md5Hash for integrity, not security
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

// firebaseMetaLimit is how much of the JSON metadata part is read. The SDK's
// metadata is small, and each upload holds it in memory; a larger part is refused.
const firebaseMetaLimit = 64 << 10

// firebaseFraming is how much of a body may be neither the file nor the
// metadata: boundaries, the parts' headers and what comes before them.
const firebaseFraming = 64 << 10

// firebaseUpload takes POST /v0/b/{bucket}/o?name=… with
// X-Goog-Upload-Protocol: multipart (uploadBytes and uploadString) or
// resumable (uploadBytesResumable), and continuations at the returned upload URL.
func (a *API) firebaseUpload(w http.ResponseWriter, r *http.Request, sdkBucket, bucket string) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		failFirebase(w, http.StatusBadRequest, "The query can't be read.")
		return
	}
	if q.Has("upload_id") {
		a.firebaseResumableContinue(w, r, sdkBucket, bucket, q)
		return
	}
	if strings.EqualFold(r.Header.Get("X-Goog-Upload-Protocol"), "resumable") {
		a.firebaseResumableStart(w, r, sdkBucket, bucket)
		return
	}
	name, err := firebaseUploadName(r)
	if err != nil {
		failFirebase(w, http.StatusBadRequest, "The file's name isn't valid.")
		return
	}
	if _, err := a.check(bucket, name); err != nil {
		firebaseError(w, err)
		return
	}
	if !strings.EqualFold(r.Header.Get("X-Goog-Upload-Protocol"), "multipart") {
		failFirebase(w, http.StatusBadRequest, "This upload needs X-Goog-Upload-Protocol: multipart or resumable.")
		return
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "multipart/related") || params["boundary"] == "" {
		failFirebase(w, http.StatusBadRequest, "The body must be multipart/related with a boundary.")
		return
	}

	// The caller comes first, so that a bad token costs no reading.
	p, err := a.Auth.Principal(asBearer(r))
	if err != nil {
		firebaseError(w, err)
		return
	}
	limit := a.maxSize() + firebaseMetaLimit + firebaseFraming
	if r.ContentLength > limit {
		firebaseError(w, fmt.Errorf("%w: a body of %d bytes", ErrTooLarge, r.ContentLength))
		return
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	meta, partType, file, size, sum, err := a.readFirebaseMultipart(r, params["boundary"])
	if file != nil {
		defer func() {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}()
	}
	if err != nil {
		firebaseUploadError(w, err)
		return
	}
	if meta.Name != "" && meta.Name != name {
		failFirebase(w, http.StatusBadRequest, "The metadata names another file than name in the address.")
		return
	}

	ctype := meta.ContentType
	if ctype == "" {
		ctype = partType
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}

	_, err = a.uploadSeekable(r.Context(), p, bucket, name, file, size, ctype, sum)
	if err != nil {
		firebaseError(w, err)
		return
	}
	store, ok := a.Blobs.(Registry)
	if !ok {
		firebaseError(w, errors.New("this store has no metadata"))
		return
	}
	info, err := store.Stat(r.Context(), key(bucket, name))
	if err != nil {
		firebaseError(w, fmt.Errorf("store: %w", err))
		return
	}
	if info.ContentType == "" {
		info.ContentType = ctype
	}
	token, err := a.linkToken(bucket, name, info)
	if err != nil {
		firebaseError(w, err)
		return
	}
	reply(w, http.StatusOK, firebaseMetadata(sdkBucket, name, info, token))
}

// firebaseUploadName is the one name query parameter. Extra copies, an empty
// value, or a query that can't be read are refused.
func firebaseUploadName(r *http.Request) (string, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", err
	}
	names := q["name"]
	if len(names) != 1 || names[0] == "" {
		return "", fmt.Errorf("%w: name", ErrBadInput)
	}
	return names[0], nil
}

type firebaseUploadMeta struct {
	Name        string
	ContentType string
}

// readFirebaseMultipart reads the two parts of the SDK's body. The file is
// written to a temporary file so that a large one is never held whole.
func (a *API) readFirebaseMultipart(r *http.Request, boundary string) (firebaseUploadMeta, string, *os.File, int64, string, error) {
	var meta firebaseUploadMeta
	if r.Body == nil {
		return meta, "", nil, 0, "", fmt.Errorf("%w: empty body", ErrBadInput)
	}
	mr := newFirebaseMultipart(r.Body, boundary)
	part1, err := mr.nextPart()
	if err != nil {
		return meta, "", nil, 0, "", fmt.Errorf("%w: metadata part: %w", ErrBadInput, err)
	}
	raw, err := io.ReadAll(io.LimitReader(part1, firebaseMetaLimit+1))
	if err != nil {
		return meta, "", nil, 0, "", fmt.Errorf("%w: metadata part: %w", ErrBadInput, err)
	}
	if int64(len(raw)) > firebaseMetaLimit {
		// Not closed, which would read all the rest of it.
		return meta, "", nil, 0, "", fmt.Errorf("%w: metadata is too large", ErrBadInput)
	}
	_ = part1.Close()
	meta, err = parseFirebaseUploadMeta(raw)
	if err != nil {
		return meta, "", nil, 0, "", err
	}

	part2, err := mr.nextPart()
	if err != nil {
		return meta, "", nil, 0, "", fmt.Errorf("%w: file part: %w", ErrBadInput, err)
	}
	partType := part2.Header.Get("Content-Type")
	file, size, sum, err := a.spoolFirebaseFile(part2)
	_ = part2.Close()
	if err != nil {
		return meta, partType, file, size, sum, err
	}
	_, err = mr.nextPart()
	if err == nil {
		return meta, partType, file, size, sum, fmt.Errorf("%w: the body has more than two parts", ErrBadInput)
	}
	if !errors.Is(err, io.EOF) {
		return meta, partType, file, size, sum, fmt.Errorf("%w: body: %w", ErrBadInput, err)
	}
	return meta, partType, file, size, sum, nil
}

// spoolFirebaseFile writes the file part to a temporary file, hashing it, and
// refuses one that is over -max-size without reading the rest into memory.
func (a *API) spoolFirebaseFile(part io.Reader) (*os.File, int64, string, error) {
	tmp, err := os.CreateTemp("", "flyerbase-upload-*")
	if err != nil {
		return nil, 0, "", err
	}
	h := md5.New() //nolint:gosec // see import
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(part, a.maxSize()+1))
	if err != nil {
		return tmp, n, "", fmt.Errorf("%w: file part: %w", ErrBadInput, err)
	}
	if n > a.maxSize() {
		return tmp, n, "", fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, n, a.maxSize())
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return tmp, n, "", err
	}
	return tmp, n, base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}

func parseFirebaseUploadMeta(raw []byte) (firebaseUploadMeta, error) {
	var meta firebaseUploadMeta
	if len(bytes.TrimSpace(raw)) == 0 {
		return meta, fmt.Errorf("%w: metadata isn't JSON", ErrBadInput)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil {
		return meta, fmt.Errorf("%w: metadata isn't JSON", ErrBadInput)
	}
	if obj == nil {
		return meta, fmt.Errorf("%w: metadata isn't a JSON object", ErrBadInput)
	}
	if dec.More() {
		return meta, fmt.Errorf("%w: metadata isn't JSON", ErrBadInput)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return meta, fmt.Errorf("%w: metadata isn't JSON", ErrBadInput)
	}

	if rawName, ok := obj["name"]; ok && string(rawName) != "null" {
		if err := json.Unmarshal(rawName, &meta.Name); err != nil {
			return meta, fmt.Errorf("%w: name isn't a string", ErrBadInput)
		}
	}
	if rawType, ok := obj["contentType"]; ok && string(rawType) != "null" {
		if err := json.Unmarshal(rawType, &meta.ContentType); err != nil {
			return meta, fmt.Errorf("%w: contentType isn't a string", ErrBadInput)
		}
	}
	if err := refuseFirebaseMetaField(obj, "metadata"); err != nil {
		return meta, err
	}
	for _, field := range []string{"cacheControl", "contentDisposition", "contentEncoding", "contentLanguage"} {
		if err := refuseFirebaseStringField(obj, field); err != nil {
			return meta, err
		}
	}
	return meta, nil
}

func refuseFirebaseMetaField(obj map[string]json.RawMessage, field string) error {
	raw, ok := obj[field]
	if !ok || string(raw) == "null" {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || len(m) > 0 {
		return fmt.Errorf("%w: %s isn't kept yet", ErrBadInput, field)
	}
	return nil
}

func refuseFirebaseStringField(obj map[string]json.RawMessage, field string) error {
	raw, ok := obj[field]
	if !ok || string(raw) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || s != "" {
		return fmt.Errorf("%w: %s isn't kept yet", ErrBadInput, field)
	}
	return nil
}

// firebaseUploadError answers an upload error. A 400 keeps the reason, so that
// a refused metadata field is named.
func firebaseUploadError(w http.ResponseWriter, err error) {
	var over *http.MaxBytesError
	if errors.As(err, &over) {
		err = ErrTooLarge
	}
	if errors.Is(err, ErrBadInput) {
		msg := strings.TrimPrefix(err.Error(), ErrBadInput.Error()+": ")
		if msg == "" || msg == err.Error() {
			msg = "The upload isn't valid."
		}
		failFirebase(w, http.StatusBadRequest, msg)
		return
	}
	firebaseError(w, err)
}

// uploadSeekable stores a file whose size and MD5 are already known, without
// holding the bytes in memory. The body is read again if a free name is taken
// meanwhile.
func (a *API) uploadSeekable(ctx context.Context, p caller.Principal, bucket, name string, body io.ReadSeeker, size int64, contentType, md5Hash string) (_ Object, err error) {
	ctx, span := tracer.Start(ctx, "storage.upload")
	span.SetAttributes(attribute.String("flyerbase.bucket", bucket), attribute.String("flyerbase.object", name),
		attribute.Int64("flyerbase.size", size))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	natsSubj, err := a.check(bucket, name)
	if err != nil {
		return Object{}, err
	}
	if size > a.maxSize() {
		return Object{}, fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, size, a.maxSize())
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	dec, taken, err := a.authorizeNew(ctx, p, bucket, name, size, contentType)
	if err != nil {
		return Object{}, err
	}
	if taken && IsOnlyNew(ctx) {
		return Object{}, ErrTaken
	}

	ev, err := a.newObjectEvent(ctx, p, event.ObjectFinalized, bucket, name, dec.Revision)
	if err != nil {
		return Object{}, err
	}
	put := func(ctx context.Context) error {
		if _, err := body.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if reg, ok := a.Blobs.(Registry); ok {
			return reg.PutGeneration(ctx, key(bucket, name), body, size, contentType, ev.ID)
		}
		return a.Blobs.Put(ctx, key(bucket, name), body, size, contentType)
	}
	if dec, err = a.write(ctx, p, bucket, name, size, contentType, dec, taken, put); err != nil {
		return Object{}, err
	}
	ev.RulesetRevision = dec.Revision

	obj := Object{Bucket: bucket, Name: name, Size: size, ContentType: contentType,
		MD5Hash: md5Hash, Revision: dec.Revision}
	seq, err := a.publish(ctx, natsSubj, ev, event.ObjectData{Bucket: bucket, Name: name, Size: size,
		ContentType: contentType, MD5Hash: obj.MD5Hash, Generation: ev.ID})
	if err != nil {
		return Object{}, err
	}
	obj.EventID, obj.Sequence, obj.Generation = ev.ID, seq, ev.ID
	return obj, nil
}
