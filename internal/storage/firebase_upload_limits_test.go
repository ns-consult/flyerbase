package storage

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

// endless gives head once and then the same byte again and again, up to size
// bytes in all, and counts what was read of it.
type endless struct {
	head []byte
	fill byte
	size int64
	read int64
}

func (r *endless) Read(p []byte) (int, error) {
	if r.read >= r.size {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && r.read < r.size {
		p[n] = r.fill
		if r.read < int64(len(r.head)) {
			p[n] = r.head[r.read]
		}
		n++
		r.read++
	}
	return n, nil
}

func (e *fbSDKUploadEnv) send(name, authz string, body io.Reader) (int, string) {
	rec := e.do(http.MethodPost, "/v0/b/"+e.alias+"/o?name="+fbSDKUploadEscape(name), authz, body, map[string]string{
		"X-Goog-Upload-Protocol": "multipart",
		"Content-Type":           "multipart/related; boundary=XX",
	})
	return rec.Code, rec.Body.String()
}

// Whatever a body has in place of a file, little of it is read, and none kept.
func TestFirebaseUploadReadsOnlySoMuchBeforeAPart(t *testing.T) {
	const enough = 64 << 10
	meta := "--XX\r\nContent-Type: application/json\r\n\r\n{}\r\n"
	for name, c := range map[string]struct {
		authz, head string
		fill        byte
		code        int
		most        int64
	}{
		"a bad token":                     {authz: "Firebase nonsense", head: meta, fill: 'a', code: 401},
		"a long line before the parts":    {fill: 'a', code: 400, most: enough},
		"many lines before the parts":     {fill: '\n', code: 400, most: enough},
		"a long line in the first header": {head: "--XX\r\nX: ", fill: 'a', code: 400, most: enough},
		"a long line in the second":       {head: meta + "--XX\r\nX: ", fill: 'a', code: 400, most: enough},
		"many headers":                    {head: "--XX\r\n" + strings.Repeat("a: b\r\n", 100_000), fill: 'a', code: 400, most: enough},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFBSDKUploadEnv(t, 8<<20, true)
			body := &endless{head: []byte(c.head), fill: c.fill, size: 6 << 20}
			authz := c.authz
			if authz == "" {
				authz = "Firebase " + e.alice
			}
			code, answer := e.send("large/b", authz, body)
			if code != c.code {
				t.Errorf("got %d %s, want %d", code, answer, c.code)
			}
			if body.read > c.most {
				t.Errorf("%d bytes were read, want at most %d", body.read, c.most)
			}
			if e.store.count() != 0 || e.js.len() != 0 {
				t.Error("something was stored or announced")
			}
		})
	}
}

// The whole body has a limit, however it is made up and whether its length is known.
func TestFirebaseUploadLimitsTheWholeBody(t *testing.T) {
	const size = 1 << 20
	const most = size + firebaseMetaLimit + firebaseFraming
	file := "--XX\r\nContent-Type: application/json\r\n\r\n{}\r\n--XX\r\nContent-Type: a/b\r\n\r\n"

	e := newFBSDKUploadEnv(t, size, true)
	body := &endless{head: []byte("--XX\r\n\r\n"), fill: 'a', size: 64 << 20}
	if code, answer := e.send("large/b", "Firebase "+e.alice, body); code != 400 {
		t.Errorf("large metadata: got %d %s, want 400", code, answer)
	}
	if body.read > 192<<10 {
		t.Errorf("large metadata: %d bytes were read, want 192 KB at most, since each upload holds them in memory", body.read)
	}

	// Without a length, a file that is too large is read only up to the limit.
	body = &endless{head: []byte(file), fill: 'a', size: 64 << 20}
	if code, answer := e.send("large/b", "Firebase "+e.alice, body); code != 413 {
		t.Errorf("a large file: got %d %s, want 413", code, answer)
	}
	if body.read > most+enoughToSee {
		t.Errorf("a large file: %d bytes were read, want about %d at most", body.read, most)
	}

	// With its length known, a body that is too large is refused unread.
	known := bytes.NewReader(append([]byte(file), make([]byte, most)...))
	before := known.Len()
	if code, answer := e.send("large/b", "Firebase "+e.alice, known); code != 413 {
		t.Errorf("a known length: got %d %s, want 413", code, answer)
	}
	if known.Len() != before {
		t.Errorf("a known length: %d bytes were read", before-known.Len())
	}
	if e.store.count() != 0 || e.js.len() != 0 {
		t.Error("something was stored or announced")
	}

	// A file and metadata that are as large as they may be fit in.
	big := `{"contentType":"a/b"` + strings.Repeat(" ", firebaseMetaLimit-21) + "}"
	rec := e.upload(e.alias, "large/full", "Firebase "+e.alice, big, "", make([]byte, size))
	e.parseJSON(t, rec, http.StatusOK)
	if rec := e.upload(e.alias, "large/more", "Firebase "+e.alice, big+" ", "", []byte("a")); rec.Code != 400 {
		t.Errorf("metadata one byte larger: got %d, want 400", rec.Code)
	}
}

// enoughToSee is what may be read past a limit before somebody notices.
const enoughToSee = 64 << 10

// Lines before the first boundary and headers of usual lengths still work, and
// a boundary with very many blanks behind it is part of the file.
func TestFirebaseUploadTakesUsualHeadsAndKeepsLongBlanks(t *testing.T) {
	e := newFBSDKUploadEnv(t, 8<<20, true)
	long := strings.Repeat("h", 8000)
	for name, file := range map[string]string{
		"blanks":                "a\r\n--XX" + strings.Repeat(" ", 2*firebaseHeadLimit) + "\r\nb",
		"blanks to the end":     "a\r\n--XX" + strings.Repeat("\t", 3<<20),
		"blanks behind a close": "a\r\n--XX--" + strings.Repeat(" ", 2*firebaseHeadLimit) + "\r\nb",
		"short":                 "hi",
	} {
		body := "before\r\n" + long + "\r\n--XX  \r\nX-Long: " + long + "\r\n\r\n{}\r\n--XX\r\nContent-Type: a/b\r\nX-Long: " + long + "\r\n\r\n" + file + "\r\n--XX--"
		code, answer := e.send("large/"+name, "Firebase "+e.alice, strings.NewReader(body))
		if code != 200 {
			t.Errorf("%s: got %d %s", name, code, answer)
			continue
		}
		rec := e.do(http.MethodGet, "/v0/b/"+e.alias+"/o/"+fbSDKUploadEscape("large/"+name)+"?alt=media", "Firebase "+e.alice, nil, nil)
		if rec.Body.String() != file {
			t.Errorf("%s: %d bytes came back with %d, want %d", name, rec.Body.Len(), rec.Code, len(file))
		}
	}
}
