package storage

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // GCS-style md5Hash for integrity, not security
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

const (
	// resumablePrefix holds in-progress resumable upload sessions and chunks
	// outside every logical bucket (valid bucket names begin with [a-z0-9]).
	resumablePrefix = "_resumable/"
	resumableExpiry = 24 * time.Hour

	resumableStatusActive    = "active"
	resumableStatusFinal     = "final"
	resumableStatusCancelled = "cancelled" //nolint:misspell // Google upload protocol spelling

	uploadCommandHeader      = "X-Goog-Upload-Command"
	uploadOffsetHeader       = "X-Goog-Upload-Offset"
	uploadStatusHeader       = "X-Goog-Upload-Status"
	uploadURLHeader          = "X-Goog-Upload-URL"
	uploadSizeReceivedHeader = "X-Goog-Upload-Size-Received"
	uploadHeaderLengthHeader = "X-Goog-Upload-Header-Content-Length"
	uploadHeaderTypeHeader   = "X-Goog-Upload-Header-Content-Type"
)

type uploadCommand int

const (
	cmdInvalid uploadCommand = iota
	cmdStart
	cmdQuery
	cmdCancel
	cmdUpload
	cmdFinalize
	cmdUploadFinalize
)

type resumableOwner struct {
	AuthType   event.AuthType `json:"authType"`
	ID         string         `json:"id"`
	OnBehalfOf string         `json:"onBehalfOf,omitempty"`
	Shared     bool           `json:"shared,omitempty"`
}

func ownerOf(p caller.Principal) resumableOwner {
	return resumableOwner{
		AuthType:   p.AuthType,
		ID:         p.ID,
		OnBehalfOf: p.OnBehalfOf,
		Shared:     p.Shared != nil,
	}
}

type resumableChunk struct {
	Key    string `json:"key"`
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"`
}

type resumableSession struct {
	ID          string           `json:"id"`
	Bucket      string           `json:"bucket"`
	SDKBucket   string           `json:"sdkBucket"`
	Name        string           `json:"name"`
	Size        int64            `json:"size"`
	ContentType string           `json:"contentType"`
	Owner       resumableOwner   `json:"owner"`
	CreatedAt   time.Time        `json:"createdAt"`
	Status      string           `json:"status"`
	Received    int64            `json:"received"`
	Chunks      []resumableChunk `json:"chunks,omitempty"`
	Final       *firebaseFile    `json:"final,omitempty"`
	FinalOffset int64            `json:"finalOffset,omitempty"`
	FinalSize   int64            `json:"finalSize,omitempty"`
	FinalMD5    string           `json:"finalMD5,omitempty"`
}

func parseUploadCommand(raw string) uploadCommand {
	var parts []string
	for part := range strings.SplitSeq(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p != "" {
			parts = append(parts, p)
		}
	}
	switch len(parts) {
	case 1:
		switch parts[0] {
		case "start":
			return cmdStart
		case "query":
			return cmdQuery
		case "cancel":
			return cmdCancel
		case "upload":
			return cmdUpload
		case "finalize":
			return cmdFinalize
		}
	case 2:
		if (parts[0] == "upload" && parts[1] == "finalize") || (parts[0] == "finalize" && parts[1] == "upload") {
			return cmdUploadFinalize
		}
	}
	return cmdInvalid
}

func parseUploadInt(h http.Header, name string) (int64, error) {
	vs := h.Values(name)
	if len(vs) != 1 {
		return 0, ErrBadInput
	}
	s := strings.TrimSpace(vs[0])
	if s == "" || !digits(s) {
		return 0, ErrBadInput
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if errors.Is(err, strconv.ErrRange) {
		return 0, ErrTooLarge
	}
	if err != nil {
		return 0, ErrBadInput
	}
	return n, nil
}

// newResumableID encodes the creation Unix second in fixed-width hex before
// 128 bits of randomness so session keys sort by creation time.
func newResumableID(now time.Time) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	sec := max(now.UTC().Unix(), 0)
	return fmt.Sprintf("%016x-%x", sec, b), nil
}

func parseResumableID(id string) (time.Time, bool) {
	tsHex, randHex, ok := strings.Cut(id, "-")
	if !ok || len(tsHex) != 16 || len(randHex) != 32 {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(tsHex, 16, 64)
	if err != nil || sec < 0 {
		return time.Time{}, false
	}
	if _, err := hex.DecodeString(randHex); err != nil {
		return time.Time{}, false
	}
	return time.Unix(sec, 0).UTC(), true
}

func resumableSessionKey(bucket, id string) string {
	return resumablePrefix + bucket + "/" + id + "/session"
}

func resumableChunkPrefix(bucket, id string) string {
	return resumablePrefix + bucket + "/" + id + "/c/"
}

func newResumableChunkKey(bucket, id string, seq int) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%06d-%x", resumableChunkPrefix(bucket, id), seq, b), nil
}

func resumableUploadURL(r *http.Request, sdkBucket, id string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if fwd := r.Header.Get("X-Forwarded-Proto"); fwd != "" {
		first, _, _ := strings.Cut(fwd, ",")
		switch strings.ToLower(strings.TrimSpace(first)) {
		case "https":
			scheme = "https"
		case "http":
			scheme = "http"
		}
	}
	host := r.Host
	if host == "" {
		host = r.URL.Host
	}
	return scheme + "://" + host + firebasePrefix + url.PathEscape(sdkBucket) + "/o?uploadType=resumable&upload_id=" + id
}

// firebaseResumableStart handles POST /v0/b/{bucket}/o?name=... with
// X-Goog-Upload-Protocol: resumable and X-Goog-Upload-Command: start.
func (a *API) firebaseResumableStart(w http.ResponseWriter, r *http.Request, sdkBucket, bucket string) {
	name, err := firebaseUploadName(r)
	if err != nil {
		failFirebase(w, http.StatusBadRequest, "The file's name isn't valid.")
		return
	}
	if _, err := a.check(bucket, name); err != nil {
		firebaseError(w, err)
		return
	}
	if parseUploadCommand(r.Header.Get(uploadCommandHeader)) != cmdStart {
		failFirebase(w, http.StatusBadRequest, "Starting a resumable upload requires X-Goog-Upload-Command: start.")
		return
	}
	p, err := a.Auth.Principal(asBearer(r))
	if err != nil {
		firebaseError(w, err)
		return
	}
	size, err := parseUploadInt(r.Header, uploadHeaderLengthHeader)
	if errors.Is(err, ErrTooLarge) {
		firebaseError(w, err)
		return
	}
	if err != nil {
		failFirebase(w, http.StatusBadRequest, "X-Goog-Upload-Header-Content-Length must be a non-negative integer.")
		return
	}
	if size > a.maxSize() {
		firebaseError(w, fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, size, a.maxSize()))
		return
	}

	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || !strings.EqualFold(mediaType, "application/json") {
			failFirebase(w, http.StatusBadRequest, "The start request metadata must be application/json.")
			return
		}
	}
	var meta firebaseUploadMeta
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, firebaseMetaLimit+1))
		if err != nil {
			failFirebase(w, http.StatusBadRequest, "The metadata body could not be read.")
			return
		}
		if int64(len(raw)) > firebaseMetaLimit {
			failFirebase(w, http.StatusBadRequest, "metadata is too large")
			return
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			meta, err = parseFirebaseUploadMeta(raw)
			if err != nil {
				firebaseUploadError(w, err)
				return
			}
		}
	}
	if meta.Name != "" && meta.Name != name {
		failFirebase(w, http.StatusBadRequest, "The metadata names another file than name in the address.")
		return
	}
	ctype := meta.ContentType
	if ctype == "" {
		ctype = strings.TrimSpace(r.Header.Get(uploadHeaderTypeHeader))
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}

	if _, ok := a.Blobs.(Registry); !ok {
		firebaseError(w, errors.New("this store has no metadata"))
		return
	}
	if _, ok := a.Blobs.(Opener); !ok {
		firebaseError(w, errors.New("this store cannot read objects"))
		return
	}
	if _, ok := a.Blobs.(Deleter); !ok {
		firebaseError(w, errors.New("this store cannot delete objects"))
		return
	}

	if _, _, err := a.authorizeNew(r.Context(), p, bucket, name, size, ctype); err != nil {
		firebaseError(w, err)
		return
	}

	a.sweepAbandonedResumable(r.Context(), bucket)

	now := a.now(r.Context()).UTC()
	id, err := newResumableID(now)
	if err != nil {
		firebaseError(w, err)
		return
	}
	sess := &resumableSession{
		ID:          id,
		Bucket:      bucket,
		SDKBucket:   sdkBucket,
		Name:        name,
		Size:        size,
		ContentType: ctype,
		Owner:       ownerOf(p),
		CreatedAt:   now,
		Status:      resumableStatusActive,
	}
	if err := a.saveResumableSession(r.Context(), sess); err != nil {
		firebaseError(w, fmt.Errorf("store: %w", err))
		return
	}
	w.Header().Set(uploadURLHeader, resumableUploadURL(r, sdkBucket, id))
	w.Header().Set(uploadStatusHeader, resumableStatusActive)
	w.WriteHeader(http.StatusOK)
}

// firebaseResumableContinue handles query, cancel, upload, and finalize commands
// sent to the URL returned by firebaseResumableStart.
func (a *API) firebaseResumableContinue(w http.ResponseWriter, r *http.Request, sdkBucket, bucket string, q url.Values) {
	ids := q["upload_id"]
	if len(ids) != 1 {
		failFirebase(w, http.StatusBadRequest, "upload_id is invalid.")
		return
	}
	id := ids[0]
	if _, ok := parseResumableID(id); !ok {
		failFirebase(w, http.StatusBadRequest, "upload_id is invalid.")
		return
	}
	cmd := parseUploadCommand(r.Header.Get(uploadCommandHeader))
	if cmd == cmdInvalid || cmd == cmdStart {
		failFirebase(w, http.StatusBadRequest, "X-Goog-Upload-Command is missing or unsupported.")
		return
	}
	p, err := a.Auth.Principal(asBearer(r))
	if err != nil {
		firebaseError(w, err)
		return
	}
	sess, err := a.loadResumableSession(r.Context(), bucket, id)
	if errors.Is(err, ErrNotFound) {
		failFirebase(w, http.StatusNotFound, "This upload was not found or has ended.")
		return
	}
	if err != nil {
		firebaseError(w, fmt.Errorf("store: %w", err))
		return
	}
	if sess.Bucket != bucket || sess.SDKBucket != sdkBucket {
		failFirebase(w, http.StatusNotFound, "This upload was not found or has ended.")
		return
	}
	if ownerOf(p) != sess.Owner {
		failFirebase(w, http.StatusForbidden, "Permission denied.")
		return
	}
	now := a.now(r.Context()).UTC()
	if !now.Before(sess.CreatedAt.Add(resumableExpiry)) {
		a.deleteResumableSession(r.Context(), bucket, id, sess.Chunks)
		failFirebase(w, http.StatusNotFound, "This upload has expired.")
		return
	}

	switch cmd {
	case cmdQuery:
		w.Header().Set(uploadStatusHeader, sess.Status)
		w.Header().Set(uploadSizeReceivedHeader, strconv.FormatInt(sess.Received, 10))
		w.WriteHeader(http.StatusOK)
	case cmdCancel:
		if sess.Status == resumableStatusFinal {
			failFirebase(w, http.StatusBadRequest, "This upload has already finished.")
			return
		}
		a.deleteResumableSession(r.Context(), bucket, id, sess.Chunks)
		w.Header().Set(uploadStatusHeader, resumableStatusCancelled)
		w.WriteHeader(http.StatusOK)
	case cmdUpload:
		a.firebaseResumablePiece(w, r, p, sess, false, true)
	case cmdUploadFinalize:
		a.firebaseResumablePiece(w, r, p, sess, true, true)
	case cmdFinalize:
		a.firebaseResumablePiece(w, r, p, sess, true, false)
	}
}

func (a *API) firebaseResumablePiece(w http.ResponseWriter, r *http.Request, p caller.Principal, sess *resumableSession, finalize, hasUpload bool) {
	var offset int64
	if hasUpload || len(r.Header.Values(uploadOffsetHeader)) > 0 {
		var err error
		offset, err = parseUploadInt(r.Header, uploadOffsetHeader)
		if err != nil {
			failFirebase(w, http.StatusBadRequest, "X-Goog-Upload-Offset must be a non-negative integer.")
			return
		}
	} else {
		offset = sess.Received
	}

	body := r.Body
	if body == nil {
		body = http.NoBody
	}

	if sess.Status == resumableStatusFinal {
		a.firebaseResumableRetryFinal(w, r, sess, finalize, offset, body)
		return
	}
	if sess.Status != resumableStatusActive {
		failFirebase(w, http.StatusNotFound, "This upload has ended.")
		return
	}
	if offset != sess.Received {
		failFirebase(w, http.StatusBadRequest, "X-Goog-Upload-Offset does not match bytes received.")
		return
	}
	remaining := sess.Size - sess.Received
	if !hasUpload && remaining != 0 {
		failFirebase(w, http.StatusBadRequest, "The upload has not received all announced bytes yet.")
		return
	}
	if r.ContentLength >= 0 {
		if finalize && r.ContentLength != remaining {
			failFirebase(w, http.StatusBadRequest, "The final piece does not match the announced file size.")
			return
		}
		if !finalize && r.ContentLength > remaining {
			failFirebase(w, http.StatusBadRequest, "The piece exceeds the announced file size.")
			return
		}
	}

	tmp, n, pieceMD5, err := spoolResumablePiece(body, remaining)
	if tmp != nil {
		defer func() {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}()
	}
	if err != nil {
		failFirebase(w, http.StatusBadRequest, "The upload piece could not be read.")
		return
	}
	if r.ContentLength >= 0 && n != r.ContentLength {
		failFirebase(w, http.StatusBadRequest, "The upload piece was shorter than Content-Length.")
		return
	}
	if n > remaining {
		failFirebase(w, http.StatusBadRequest, "The piece exceeds the announced file size.")
		return
	}
	if finalize && n != remaining {
		failFirebase(w, http.StatusBadRequest, "The final piece does not match the announced file size.")
		return
	}

	if !finalize {
		if n > 0 {
			chunkKey, err := newResumableChunkKey(sess.Bucket, sess.ID, len(sess.Chunks))
			if err != nil {
				firebaseError(w, err)
				return
			}
			if err := a.Blobs.Put(r.Context(), chunkKey, tmp, n, "application/octet-stream"); err != nil {
				firebaseError(w, fmt.Errorf("store: %w", err))
				return
			}
			sess.Chunks = append(sess.Chunks, resumableChunk{Key: chunkKey, Offset: offset, Size: n})
			sess.Received += n
			if err := a.saveResumableSession(r.Context(), sess); err != nil {
				firebaseError(w, fmt.Errorf("store: %w", err))
				return
			}
		}
		w.Header().Set(uploadStatusHeader, resumableStatusActive)
		w.WriteHeader(http.StatusOK)
		return
	}

	assembled := tmp
	fullMD5 := pieceMD5
	if len(sess.Chunks) > 0 {
		var combined *os.File
		combined, fullMD5, err = a.assembleResumable(r.Context(), sess.Chunks, tmp, n, sess.Size)
		if combined != nil {
			defer func() {
				_ = combined.Close()
				_ = os.Remove(combined.Name())
			}()
		}
		if err != nil {
			firebaseError(w, fmt.Errorf("store: %w", err))
			return
		}
		assembled = combined
	}

	obj, err := a.uploadSeekable(r.Context(), p, sess.Bucket, sess.Name, assembled, sess.Size, sess.ContentType, fullMD5)
	if err != nil {
		firebaseError(w, err)
		return
	}
	reg, ok := a.Blobs.(Registry)
	if !ok {
		firebaseError(w, errors.New("this store has no metadata"))
		return
	}
	info, err := reg.Stat(r.Context(), key(sess.Bucket, sess.Name))
	if err != nil {
		firebaseError(w, fmt.Errorf("store: %w", err))
		return
	}
	if info.ContentType == "" {
		info.ContentType = sess.ContentType
	}
	if info.Generation == "" {
		info.Generation = obj.Generation
	}
	if info.MD5Hash == "" {
		info.MD5Hash = fullMD5
	}
	token, err := a.linkToken(sess.Bucket, sess.Name, info)
	if err != nil {
		firebaseError(w, err)
		return
	}
	meta := firebaseMetadata(sess.SDKBucket, sess.Name, info, token)

	oldChunks := sess.Chunks
	sess.Status = resumableStatusFinal
	sess.Received = sess.Size
	sess.Chunks = nil
	sess.Final = &meta
	sess.FinalOffset = offset
	sess.FinalSize = n
	sess.FinalMD5 = pieceMD5
	if err := a.saveResumableSession(r.Context(), sess); err != nil {
		slog.WarnContext(r.Context(), "failed to save finalized resumable session", "err", err)
	}
	a.deleteResumableChunks(r.Context(), sess.Bucket, sess.ID, oldChunks)

	w.Header().Set(uploadStatusHeader, resumableStatusFinal)
	reply(w, http.StatusOK, meta)
}

func (a *API) firebaseResumableRetryFinal(w http.ResponseWriter, r *http.Request, sess *resumableSession, finalize bool, offset int64, body io.Reader) {
	if !finalize || offset != sess.FinalOffset || sess.Final == nil {
		failFirebase(w, http.StatusBadRequest, "This upload has already finished.")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != sess.FinalSize {
		failFirebase(w, http.StatusBadRequest, "The final piece does not match the finished upload.")
		return
	}
	h := md5.New() //nolint:gosec // GCS-style md5Hash
	n, err := io.Copy(h, io.LimitReader(body, sess.FinalSize+1))
	if err != nil || n != sess.FinalSize || (r.ContentLength >= 0 && n != r.ContentLength) {
		failFirebase(w, http.StatusBadRequest, "The final piece does not match the finished upload.")
		return
	}
	if base64.StdEncoding.EncodeToString(h.Sum(nil)) != sess.FinalMD5 {
		failFirebase(w, http.StatusBadRequest, "The final piece does not match the finished upload.")
		return
	}
	w.Header().Set(uploadStatusHeader, resumableStatusFinal)
	reply(w, http.StatusOK, sess.Final)
}

func spoolResumablePiece(body io.Reader, limit int64) (*os.File, int64, string, error) {
	tmp, err := os.CreateTemp("", "flyerbase-resumable-piece-*")
	if err != nil {
		return nil, 0, "", err
	}
	h := md5.New() //nolint:gosec // GCS-style md5Hash
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(body, limit+1))
	if err != nil {
		return tmp, n, "", err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return tmp, n, "", err
	}
	return tmp, n, base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}

func (a *API) assembleResumable(ctx context.Context, chunks []resumableChunk, last *os.File, lastSize, wantTotal int64) (*os.File, string, error) {
	tmp, err := os.CreateTemp("", "flyerbase-resumable-final-*")
	if err != nil {
		return nil, "", err
	}
	h := md5.New() //nolint:gosec // GCS-style md5Hash
	dst := io.MultiWriter(tmp, h)
	var total int64
	for _, c := range chunks {
		if err := a.copyBlob(ctx, dst, c.Key, c.Size); err != nil {
			return tmp, "", err
		}
		total += c.Size
	}
	n, err := io.Copy(dst, last)
	if err != nil {
		return tmp, "", err
	}
	if n != lastSize {
		return tmp, "", fmt.Errorf("final piece copied %d bytes, want %d", n, lastSize)
	}
	total += n
	if total != wantTotal {
		return tmp, "", fmt.Errorf("assembled %d bytes, want %d", total, wantTotal)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return tmp, "", err
	}
	return tmp, base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}

func (a *API) saveResumableSession(ctx context.Context, sess *resumableSession) error {
	raw, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	return a.Blobs.Put(ctx, resumableSessionKey(sess.Bucket, sess.ID), bytes.NewReader(raw), int64(len(raw)), "application/json")
}

func (a *API) loadResumableSession(ctx context.Context, bucket, id string) (*resumableSession, error) {
	raw, err := a.readBlob(ctx, resumableSessionKey(bucket, id))
	if err != nil {
		return nil, err
	}
	var sess resumableSession
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, err
	}
	return &sess, nil
}

func (a *API) readBlob(ctx context.Context, k string) ([]byte, error) {
	reg, ok := a.Blobs.(Registry)
	if !ok {
		return nil, errors.New("this store has no metadata")
	}
	opener, ok := a.Blobs.(Opener)
	if !ok {
		return nil, errors.New("this store cannot read objects")
	}
	for try := range 3 {
		info, err := reg.Stat(ctx, k)
		if err != nil {
			return nil, err
		}
		rc, err := opener.Open(ctx, k, info, 0, info.Size)
		if errors.Is(err, errChanged) && try < 2 {
			continue
		}
		if err != nil {
			return nil, err
		}
		data, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			return nil, rerr
		}
		return data, nil
	}
	return nil, errChanged
}

func (a *API) copyBlob(ctx context.Context, dst io.Writer, k string, wantSize int64) error {
	reg, ok := a.Blobs.(Registry)
	if !ok {
		return errors.New("this store has no metadata")
	}
	opener, ok := a.Blobs.(Opener)
	if !ok {
		return errors.New("this store cannot read objects")
	}
	info, err := reg.Stat(ctx, k)
	if err != nil {
		return err
	}
	if info.Size != wantSize {
		return fmt.Errorf("chunk has %d bytes, want %d", info.Size, wantSize)
	}
	rc, err := opener.Open(ctx, k, info, 0, info.Size)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	n, err := io.Copy(dst, rc)
	if err != nil {
		return err
	}
	if n != wantSize {
		return fmt.Errorf("chunk copied %d bytes, want %d", n, wantSize)
	}
	return nil
}

func (a *API) deleteResumableChunks(ctx context.Context, bucket, id string, chunks []resumableChunk) {
	del, ok := a.Blobs.(Deleter)
	if !ok {
		return
	}
	deleted := make(map[string]bool, len(chunks))
	for _, c := range chunks {
		_ = del.Delete(ctx, c.Key)
		deleted[c.Key] = true
	}
	reg, ok := a.Blobs.(Registry)
	if !ok {
		return
	}
	prefix := resumableChunkPrefix(bucket, id)
	for after := ""; ; {
		keys, err := reg.ListPage(ctx, prefix, after, 1000)
		if err != nil || len(keys) == 0 {
			return
		}
		for _, k := range keys {
			if !deleted[k] {
				_ = del.Delete(ctx, k)
			}
		}
		if len(keys) < 1000 {
			return
		}
		after = keys[len(keys)-1]
	}
}

func (a *API) deleteResumableSession(ctx context.Context, bucket, id string, chunks []resumableChunk) {
	a.deleteResumableChunks(ctx, bucket, id, chunks)
	if del, ok := a.Blobs.(Deleter); ok {
		_ = del.Delete(ctx, resumableSessionKey(bucket, id))
	}
}

// sweepAbandonedResumable deletes every resumable upload in bucket that is at
// least 24 hours old. Because upload IDs sort by creation second, listing stops
// at the first upload younger than 24 hours.
func (a *API) sweepAbandonedResumable(ctx context.Context, bucket string) {
	reg, ok := a.Blobs.(Registry)
	if !ok {
		return
	}
	del, ok := a.Blobs.(Deleter)
	if !ok {
		return
	}
	now := a.now(ctx).UTC()
	prefix := resumablePrefix + bucket + "/"
	decisions := map[string]bool{}
	for after := ""; ; {
		keys, err := reg.ListPage(ctx, prefix, after, 1000)
		if err != nil || len(keys) == 0 {
			return
		}
		for _, k := range keys {
			rest := strings.TrimPrefix(k, prefix)
			id, _, _ := strings.Cut(rest, "/")
			createdSec, ok := parseResumableID(id)
			if !ok {
				continue
			}
			if now.Before(createdSec.Add(resumableExpiry)) {
				return
			}
			expired, decided := decisions[id]
			if !decided {
				expired = a.resumableExpired(ctx, bucket, id, createdSec, now)
				decisions[id] = expired
			}
			if expired {
				_ = del.Delete(ctx, k)
			}
		}
		if len(keys) < 1000 {
			return
		}
		after = keys[len(keys)-1]
	}
}

func (a *API) resumableExpired(ctx context.Context, bucket, id string, createdSec, now time.Time) bool {
	if !now.Before(createdSec.Add(resumableExpiry + time.Second)) {
		return true
	}
	sess, err := a.loadResumableSession(ctx, bucket, id)
	if errors.Is(err, ErrNotFound) {
		return true
	}
	if err != nil {
		return false
	}
	return !now.Before(sess.CreatedAt.Add(resumableExpiry))
}
