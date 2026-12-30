package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
)

type fbSDKUploadReviewReaderFunc func([]byte) (int, error)

func (f fbSDKUploadReviewReaderFunc) Read(p []byte) (int, error) { return f(p) }

// fbSDKUploadNoMD5Store wraps fbSDKUploadStore to return an empty MD5Hash from
// Stat, matching S3/GCS objects whose ETag is not an MD5 (for example SSE-KMS).
type fbSDKUploadNoMD5Store struct {
	*fbSDKUploadStore
}

func (s *fbSDKUploadNoMD5Store) Stat(ctx context.Context, k string) (Info, error) {
	info, err := s.fbSDKUploadStore.Stat(ctx, k)
	if err != nil {
		return info, err
	}
	info.MD5Hash = ""
	return info, nil
}

// TestUploadFilesWithFirebaseSDKMultipartMemoryCap verifies that oversized
// multipart upload bodies cannot force the service to buffer the whole body in
// memory, whether before the opening boundary, in a part header line, or in
// spaces after a boundary lookalike.
func TestUploadFilesWithFirebaseSDKMultipartMemoryCap(t *testing.T) {
	e := newFBSDKUploadEnv(t, 64<<10, true)
	id := fbSDKUploadID()

	// Confirm the upload endpoint works for a valid small file under -max-size.
	okName := "users/alice/small-ok-" + id + ".txt"
	okBody := []byte("small ok " + id)
	okUp := e.parseJSON(t, e.upload(e.alias, okName, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "text/plain", okBody), http.StatusOK)
	e.checkDownloadToken(t, e.alias, okName, fmt.Sprint(okUp["downloadTokens"]), "text/plain", okBody)

	checkBounded := func(t *testing.T, targetName, boundary string, body io.Reader, peakDelta *uint64, maxDelta uint64) {
		t.Helper()
		beforeCount, beforeEvents := e.store.count(), e.js.len()
		rec := e.do(http.MethodPost, "/v0/b/"+fbSDKUploadEscape(e.alias)+"/o?name="+fbSDKUploadEscape(targetName),
			"Firebase "+e.alice, body, map[string]string{
				"X-Goog-Upload-Protocol": "multipart",
				"Content-Type":           "multipart/related; boundary=" + boundary,
			})
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("got HTTP %d %q, want 400 or 413", rec.Code, rec.Body.String())
		}
		e.wantFirebaseError(t, rec, rec.Code)
		if e.store.count() != beforeCount || e.js.len() != beforeEvents {
			t.Errorf("oversized body modified store (%d->%d) or events (%d->%d)",
				beforeCount, e.store.count(), beforeEvents, e.js.len())
		}
		if *peakDelta > maxDelta {
			t.Errorf("handler held too much memory (%d MiB, limit %d MiB)", *peakDelta>>20, maxDelta>>20)
		}
	}

	t.Run("oversized body without newlines before opening boundary", func(t *testing.T) {
		const total = 48 << 20
		baseline := fbSDKUploadLiveHeap()
		var (
			sent      int64
			peakDelta uint64
			sampled24 bool
			sampled40 bool
		)
		sample := func() {
			if live := fbSDKUploadLiveHeap(); live > baseline && live-baseline > peakDelta {
				peakDelta = live - baseline
			}
		}
		r := fbSDKUploadReviewReaderFunc(func(p []byte) (int, error) {
			rem := int64(total) - sent
			if rem <= 0 {
				return 0, io.EOF
			}
			n := min(len(p), int(rem))
			for i := range n {
				p[i] = 'A'
			}
			sent += int64(n)
			if !sampled24 && sent >= 24<<20 {
				sampled24 = true
				sample()
			}
			if !sampled40 && sent >= 40<<20 {
				sampled40 = true
				sample()
			}
			return n, nil
		})
		checkBounded(t, "large/no-nl-"+id+".bin", "bnd-"+id, r, &peakDelta, 16<<20)
	})

	t.Run("oversized part header line without newline", func(t *testing.T) {
		bnd := "hdr-" + id
		prefix := []byte("--" + bnd + "\r\nX-Pad: ")
		const total = 48 << 20
		baseline := fbSDKUploadLiveHeap()
		var (
			pos       int
			sent      int64
			peakDelta uint64
			sampled24 bool
			sampled40 bool
		)
		sample := func() {
			if live := fbSDKUploadLiveHeap(); live > baseline && live-baseline > peakDelta {
				peakDelta = live - baseline
			}
		}
		r := fbSDKUploadReviewReaderFunc(func(p []byte) (int, error) {
			if pos < len(prefix) {
				n := copy(p, prefix[pos:])
				pos += n
				return n, nil
			}
			rem := int64(total) - sent
			if rem <= 0 {
				return 0, io.EOF
			}
			n := min(len(p), int(rem))
			for i := range n {
				p[i] = 'H'
			}
			sent += int64(n)
			if !sampled24 && sent >= 24<<20 {
				sampled24 = true
				sample()
			}
			if !sampled40 && sent >= 40<<20 {
				sampled40 = true
				sample()
			}
			return n, nil
		})
		checkBounded(t, "large/big-hdr-"+id+".bin", bnd, r, &peakDelta, 16<<20)
	})

	t.Run("oversized spaces after boundary lookalike in file part", func(t *testing.T) {
		bnd := "sp-" + id
		prefix := []byte("--" + bnd + "\r\nContent-Type: application/json\r\n\r\n{}\r\n--" + bnd + "\r\nContent-Type: application/octet-stream\r\n\r\nhello\r\n--" + bnd)
		suffix := []byte("x\r\n--" + bnd + "--\r\n")
		const spaceCount = 24 << 20
		baseline := fbSDKUploadLiveHeap()
		var (
			phase     int
			pos       int
			sent      int64
			peakDelta uint64
			sampled16 bool
			sampled22 bool
		)
		sample := func() {
			if live := fbSDKUploadLiveHeap(); live > baseline && live-baseline > peakDelta {
				peakDelta = live - baseline
			}
		}
		r := fbSDKUploadReviewReaderFunc(func(p []byte) (int, error) {
			switch phase {
			case 0:
				n := copy(p, prefix[pos:])
				pos += n
				if pos == len(prefix) {
					phase, pos = 1, 0
				}
				return n, nil
			case 1:
				rem := int64(spaceCount) - sent
				if rem <= 0 {
					phase, pos = 2, 0
					return 0, nil
				}
				n := min(len(p), int(rem))
				for i := range n {
					p[i] = ' '
				}
				sent += int64(n)
				if !sampled16 && sent >= 16<<20 {
					sampled16 = true
					sample()
				}
				if !sampled22 && sent >= 22<<20 {
					sampled22 = true
					sample()
				}
				return n, nil
			case 2:
				n := copy(p, suffix[pos:])
				pos += n
				if pos == len(suffix) {
					phase = 3
				}
				return n, nil
			default:
				return 0, io.EOF
			}
		})
		checkBounded(t, "large/sp-"+id+".bin", bnd, r, &peakDelta, 8<<20)
	})
}

// TestUploadFilesWithFirebaseSDKTokenWithoutStoreMD5 verifies that when the
// store's Stat returns an empty MD5Hash (such as an S3/GCS object with a
// non-MD5 ETag), the upload response's downloadTokens still matches GET
// metadata and opens the uploaded file for a visitor.
func TestUploadFilesWithFirebaseSDKTokenWithoutStoreMD5(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	e.api.Blobs = &fbSDKUploadNoMD5Store{e.store}
	e.handler = e.api.Handler()

	id := fbSDKUploadID()
	name := "users/alice/no-md5-" + id + ".txt"
	data := []byte("stored without md5 etag " + id)

	up := e.parseJSON(t, e.upload(e.alias, name, "Firebase "+e.alice, `{"contentType":"text/plain"}`, "text/plain", data), http.StatusOK)
	upToken, _ := up["downloadTokens"].(string)
	if upToken == "" {
		t.Fatalf("upload response missing downloadTokens: %v", up)
	}

	got := e.parseJSON(t, e.do(http.MethodGet, "/v0/b/"+fbSDKUploadEscape(e.alias)+"/o/"+fbSDKUploadEscape(name), "Firebase "+e.alice, nil, nil), http.StatusOK)
	getToken, _ := got["downloadTokens"].(string)
	if upToken != getToken {
		t.Errorf("upload downloadTokens %q != GET downloadTokens %q", upToken, getToken)
	}

	dl := e.do(http.MethodGet, "/v0/b/"+fbSDKUploadEscape(e.alias)+"/o/"+fbSDKUploadEscape(name)+"?alt=media&token="+fbSDKUploadEscape(upToken), "", nil, nil)
	if dl.Code != http.StatusOK || !bytes.Equal(dl.Body.Bytes(), data) {
		t.Errorf("download with upload downloadTokens got %d %q, want 200 %q", dl.Code, dl.Body.String(), data)
	}
}
