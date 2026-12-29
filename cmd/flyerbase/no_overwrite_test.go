package main

import (
	"bytes"
	"crypto/md5" //nolint:gosec // S3 ETag in test store
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const noOverwriteCLISchema = `entity User = {
  roles: Set<String>,
  emailVerified: Bool,
};
entity Guest;
entity Folder in [Folder];
entity StorageObject in [Folder] = {
  path: String,
  owner?: User,
  size: Long,
  contentType: String,
};
type RequestContext = {
  now: datetime,
  replaces?: Bool,
};
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Guest],
  resource: [StorageObject],
  context: RequestContext,
};
`

type noOverwriteCLIStore struct {
	mu   sync.Mutex
	objs map[string]struct {
		data  []byte
		ctype string
		gen   string
		mod   time.Time
	}
}

func (s *noOverwriteCLIStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		prefix := q.Get("prefix")
		startAfter := q.Get("start-after")
		base := strings.TrimSuffix(k, "/") + "/"
		s.mu.Lock()
		var keys []string
		for full := range s.objs {
			if !strings.HasPrefix(full, base) {
				continue
			}
			rel := strings.TrimPrefix(full, base)
			if !strings.HasPrefix(rel, prefix) || (startAfter != "" && rel <= startAfter) {
				continue
			}
			keys = append(keys, rel)
		}
		slices.Sort(keys)
		type item struct {
			Key          string `xml:"Key"`
			Size         int    `xml:"Size"`
			ETag         string `xml:"ETag"`
			LastModified string `xml:"LastModified"`
		}
		var out []item
		for _, rel := range keys {
			o := s.objs[base+rel]
			out = append(out, item{
				Key:          rel,
				Size:         len(o.data),
				ETag:         fmt.Sprintf(`"%x"`, md5.Sum(o.data)), //nolint:gosec // S3 ETag
				LastModified: o.mod.UTC().Format(time.RFC3339),
			})
		}
		s.mu.Unlock()
		type resp struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []item   `xml:"Contents"`
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_ = xml.NewEncoder(w).Encode(resp{Contents: out})

	case http.MethodHead:
		s.mu.Lock()
		o, ok := s.objs[k]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
		w.Header().Set("Content-Type", o.ctype)
		if o.gen != "" {
			w.Header().Set("X-Amz-Meta-Fb-Generation", o.gen)
		}
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(o.data))) //nolint:gosec // S3 ETag
		w.Header().Set("Last-Modified", o.mod.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)

	case http.MethodPut:
		if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
			unesc, _ := url.PathUnescape(src)
			srcKey := "/" + strings.TrimPrefix(unesc, "/")
			s.mu.Lock()
			o, ok := s.objs[srcKey]
			if !ok {
				s.mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Header.Get("X-Amz-Metadata-Directive") == "REPLACE" {
				if ct := r.Header.Get("Content-Type"); ct != "" {
					o.ctype = ct
				}
				o.gen = r.Header.Get("X-Amz-Meta-Fb-Generation")
			}
			s.objs[k] = o
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `<CopyObjectResult><ETag>"%x"</ETag></CopyObjectResult>`, md5.Sum(o.data)) //nolint:gosec // S3 ETag
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.objs[k] = struct {
			data  []byte
			ctype string
			gen   string
			mod   time.Time
		}{data: body, ctype: r.Header.Get("Content-Type"), gen: r.Header.Get("X-Amz-Meta-Fb-Generation"), mod: time.Now().UTC()}
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func newNoOverwriteCLIRules(t *testing.T, policy string) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(noOverwriteCLISchema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "01.cedar"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(rules.Handler(rules.New(rs)))
	t.Cleanup(srv.Close)
	return srv
}

// TestNoOverwriteCLIImportRules checks `flyerbase storage import -rules`:
// unregistered objects copied into the store are checked with context.replaces=false,
// so a create-only rule permits registering them while an update-only rule refuses them.
func TestNoOverwriteCLIImportRules(t *testing.T) {
	_, js := testenv.NATS(t)
	store := &noOverwriteCLIStore{objs: map[string]struct {
		data  []byte
		ctype string
		gen   string
		mod   time.Time
	}{}}
	s3Srv := httptest.NewServer(store)
	t.Cleanup(s3Srv.Close)

	physical := "phys-" + strings.ToLower(filesWord("imp"))
	bucket := "bkt-" + strings.ToLower(filesWord("b"))
	blobs := storage.NewS3(storage.S3Config{
		Endpoint:  s3Srv.URL,
		Bucket:    physical,
		AccessKey: "test",
		SecretKey: "test",
	})

	f1 := "evidence/" + filesWord("a-") + ".pdf"
	f2 := "evidence/" + filesWord("b-") + ".pdf"
	f3 := "evidence/" + filesWord("c-") + ".pdf"
	now := time.Now().UTC()
	store.objs["/"+physical+"/"+bucket+"/"+f1] = struct {
		data  []byte
		ctype string
		gen   string
		mod   time.Time
	}{data: []byte("pdf-1"), ctype: "application/pdf", mod: now}
	store.objs["/"+physical+"/"+bucket+"/"+f2] = struct {
		data  []byte
		ctype string
		gen   string
		mod   time.Time
	}{data: []byte("pdf-2"), ctype: "application/pdf", mod: now}

	// 1. Create-only rule allows unregistered objects during `flyerbase storage import -rules`.
	createRules := newNoOverwriteCLIRules(t, `
permit (principal, action == Action::"writeObject", resource in Folder::"evidence")
when { context has replaces && !context.replaces };
`)
	var out bytes.Buffer
	if err := storageCmd([]string{"import", "-rules", createRules.URL, bucket, "evidence/"}, &out, blobs, js); err != nil {
		t.Fatalf("storage import -rules (create-only): %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "registered 2, known 0, failed 0") {
		t.Fatalf("import -rules stdout:\n%s", out.String())
	}

	// 2. Re-running sees both as known (already registered).
	out.Reset()
	if err := storageCmd([]string{"import", "-rules", createRules.URL, bucket, "evidence/"}, &out, blobs, js); err != nil {
		t.Fatalf("second import -rules: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "registered 0, known 2, failed 0") {
		t.Fatalf("second import -rules stdout:\n%s", out.String())
	}

	// 3. Update-only rule refuses a new unregistered object during `flyerbase storage import -rules`.
	store.objs["/"+physical+"/"+bucket+"/"+f3] = struct {
		data  []byte
		ctype string
		gen   string
		mod   time.Time
	}{data: []byte("pdf-3"), ctype: "application/pdf", mod: now}
	updateRules := newNoOverwriteCLIRules(t, `
permit (principal, action == Action::"writeObject", resource in Folder::"evidence")
when { context has replaces && context.replaces };
`)
	out.Reset()
	err := storageCmd([]string{"import", "-rules", updateRules.URL, bucket, "evidence/"}, &out, blobs, js)
	if err == nil {
		t.Fatalf("import -rules with update-only rule unexpectedly succeeded:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "registered 0, known 2, failed 1") {
		t.Errorf("update-only import -rules stdout:\n%s", out.String())
	}
}
