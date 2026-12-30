package storage

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // test
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const noListingSchema = `
entity Team;
entity User in [Team] = {
  roles: Set<String>,
  emailVerified: Bool,
};
entity Agent = {
  roles: Set<String>,
  scopes: Set<String>,
  hops: Long,
  revision: String,
  onBehalfOf?: String,
};
entity Workload = {
  roles: Set<String>,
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
  hops?: Long,
  onBehalfOf?: String,
  listing?: Bool,
};
action readObject, writeObject, deleteObject appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [StorageObject],
  context: RequestContext,
};
`

type noListingObj struct {
	data  []byte
	ctype string
	gen   string
}

type noListingBlobs struct {
	mu   sync.Mutex
	objs map[string]noListingObj
}

func (b *noListingBlobs) seed(key, ctype string, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.objs == nil {
		b.objs = map[string]noListingObj{}
	}
	b.objs[key] = noListingObj{data: append([]byte(nil), data...), ctype: ctype, gen: "gen-seed"}
}

func (b *noListingBlobs) seedUnregistered(key, ctype string, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.objs == nil {
		b.objs = map[string]noListingObj{}
	}
	b.objs[key] = noListingObj{data: append([]byte(nil), data...), ctype: ctype}
}

func (b *noListingBlobs) has(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.objs[key]
	return ok
}

func (b *noListingBlobs) Put(_ context.Context, key string, body io.Reader, _ int64, ctype string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.objs == nil {
		b.objs = map[string]noListingObj{}
	}
	b.objs[key] = noListingObj{data: data, ctype: ctype}
	return nil
}

func (b *noListingBlobs) PutGeneration(ctx context.Context, key string, body io.Reader, size int64, ctype, gen string) error {
	if err := b.Put(ctx, key, body, size, ctype); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	o := b.objs[key]
	o.gen = gen
	b.objs[key] = o
	return nil
}

func (b *noListingBlobs) Head(_ context.Context, key string) (int64, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.objs[key]
	if !ok {
		return 0, "", ErrNotFound
	}
	return int64(len(o.data)), o.ctype, nil
}

func (b *noListingBlobs) Stat(_ context.Context, key string) (Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.objs[key]
	if !ok {
		return Info{}, ErrNotFound
	}
	sum := md5.Sum(o.data) //nolint:gosec // test
	return Info{
		Size:        int64(len(o.data)),
		ContentType: o.ctype,
		MD5Hash:     base64.StdEncoding.EncodeToString(sum[:]),
		Generation:  o.gen,
	}, nil
}

func (b *noListingBlobs) Mark(_ context.Context, key, ctype, gen string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	o, ok := b.objs[key]
	if !ok {
		return ErrNotFound
	}
	o.ctype, o.gen = ctype, gen
	b.objs[key] = o
	return nil
}

func (b *noListingBlobs) ListPage(_ context.Context, prefix, after string, limit int) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var keys []string
	for k := range b.objs {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys[:min(limit, len(keys))], nil
}

func (b *noListingBlobs) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objs, key)
	return nil
}

func (b *noListingBlobs) Copy(_ context.Context, srcKey, dstKey, ctype, gen string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	src, ok := b.objs[srcKey]
	if !ok {
		return ErrNotFound
	}
	b.objs[dstKey] = noListingObj{
		data:  append([]byte(nil), src.data...),
		ctype: ctype,
		gen:   gen,
	}
	return nil
}

func (b *noListingBlobs) SignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://blobs.example/" + key + "?sig=ok", nil
}

func (b *noListingBlobs) SignGetWithDisposition(_ context.Context, key string, _ time.Duration, disp string) (string, error) {
	return "https://blobs.example/" + key + "?sig=ok&disposition=" + url.QueryEscape(disp), nil
}

type noListingEnv struct {
	api    *API
	srv    *httptest.Server
	blobs  *noListingBlobs
	client *http.Client
}

func noListingSetupWithRules(t *testing.T, schema, policies string) noListingEnv {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "01-rules.cedar"), []byte(policies), 0o600); err != nil {
		t.Fatal(err)
	}
	return noListingSetupDir(t, dir)
}

func noListingSetupDir(t *testing.T, rulesDir string) noListingEnv {
	t.Helper()
	_, js := testenv.NATS(t)
	rs, err := rules.LoadDir(rulesDir)
	if err != nil {
		t.Fatal(err)
	}
	rsrv := httptest.NewServer(rules.Handler(rules.New(rs)))
	t.Cleanup(rsrv.Close)

	blobs := &noListingBlobs{}
	api := &API{
		Blobs:   blobs,
		Rules:   &rules.Client{BaseURL: rsrv.URL},
		JS:      js,
		Project: "demo",
		Env:     "dev",
		Auth:    caller.Authenticator{TrustPayloadHeader: true},
		Source:  "//flyerbase/projects/demo/envs/dev/storage",
		MaxSize: 8 << 20,
	}
	if err := api.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, "FB_DEMO_DEV_STORAGE", nil) })

	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return noListingEnv{api: api, srv: srv, blobs: blobs, client: client}
}

func noListingClaimsOf(c caller.Claims) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func noListingEscapePath(name string) string {
	parts := strings.Split(name, "/")
	for i, seg := range parts {
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

func (e noListingEnv) doClaims(t *testing.T, method string, claims *caller.Claims, pathAndQuery string, headers map[string]string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.srv.URL+pathAndQuery, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	if claims != nil {
		req.Header.Set(caller.PayloadHeader, noListingClaimsOf(*claims))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, raw
}

func (e noListingEnv) do(t *testing.T, method, who, pathAndQuery string, headers map[string]string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	var claims *caller.Claims
	if who != "" {
		c := caller.Claims{Sub: who}
		claims = &c
	}
	return e.doClaims(t, method, claims, pathAndQuery, headers, body)
}

func (e noListingEnv) listBucketClaims(t *testing.T, bucket string, claims *caller.Claims, folder string, pageSize int, pageToken string) (int, Listing, []byte) {
	t.Helper()
	q := url.Values{}
	if folder != "" {
		q.Set("folder", folder)
	}
	if pageSize > 0 {
		q.Set("pageSize", fmt.Sprintf("%d", pageSize))
	}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	u := "/v1/buckets/" + bucket + "/objects"
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	st, _, raw := e.doClaims(t, http.MethodGet, claims, u, nil, nil)
	var out Listing
	if st == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode listing %q: %v", string(raw), err)
		}
	}
	return st, out, raw
}

func (e noListingEnv) listBucket(t *testing.T, bucket, who, folder string, pageSize int, pageToken string) (int, Listing, []byte) {
	t.Helper()
	var claims *caller.Claims
	if who != "" {
		c := caller.Claims{Sub: who}
		claims = &c
	}
	return e.listBucketClaims(t, bucket, claims, folder, pageSize, pageToken)
}

func (e noListingEnv) list(t *testing.T, who, folder string, pageSize int, pageToken string) (int, Listing, []byte) {
	t.Helper()
	return e.listBucket(t, "uploads", who, folder, pageSize, pageToken)
}

func noListingTag() string {
	return fmt.Sprintf("r%d", rand.IntN(900000)+100000)
}

func TestNoListingDownloadOnly(t *testing.T) {
	tag := noListingTag()
	bucket := "bkt-" + tag
	shared := "shared-" + tag
	forbidList := "forbid-" + tag
	mixed := "mixed-" + tag
	both := "both-" + tag
	rootFile := "top-" + tag + ".bin"
	user := "alice-" + tag

	policies := fmt.Sprintf(`
permit (principal, action == Action::"readObject", resource in Folder::%q)
when { context has listing && !context.listing };

permit (principal, action == Action::"readObject", resource == StorageObject::%q)
when { context has listing && !context.listing };

permit (principal, action == Action::"readObject", resource in Folder::%q);
forbid (principal, action == Action::"readObject", resource in Folder::%q)
when { context has listing && context.listing };

permit (principal, action == Action::"readObject", resource in Folder::%q)
when { context has listing && !context.listing };
permit (principal, action == Action::"readObject", resource == StorageObject::%q);
permit (principal, action == Action::"readObject", resource in Folder::%q);

permit (principal, action == Action::"readObject", resource in Folder::%q);

permit (principal is User, action == Action::"readObject", resource in Folder::"users")
when { resource has owner && resource.owner == principal && resource.contentType like "image/*" && context has listing && !context.listing };
`,
		shared,
		rootFile,
		forbidList, forbidList,
		mixed, mixed+"/b_visible.txt", mixed+"/d_visible",
		both,
	)

	env := noListingSetupWithRules(t, noListingSchema, policies)

	oddFile := shared + "/photo 1+2%20.jpg"
	deepFile := shared + "/sub/deep/pic.png"
	env.blobs.seed(bucket+"/"+rootFile, "application/octet-stream", nil)
	env.blobs.seed(bucket+"/"+oddFile, "image/jpeg", []byte("jpeg-bytes-here"))
	env.blobs.seed(bucket+"/"+deepFile, "image/png", []byte("png-bytes"))
	env.blobs.seed(bucket+"/"+forbidList+"/secret.txt", "text/plain", []byte("secret-content"))
	env.blobs.seed(bucket+"/"+both+"/public.txt", "text/plain", []byte("public-content"))
	env.blobs.seed(bucket+"/users/"+user+"/avatar.png", "image/png", []byte("avatar"))
	env.blobs.seed(bucket+"/users/"+user+"/notes.txt", "text/plain", []byte("notes"))

	// Seed more than listChecks (16) hidden files alongside visible entries in mixed/.
	for i := range 20 {
		env.blobs.seed(fmt.Sprintf("%s/%s/a_hidden_%02d.txt", bucket, mixed, i), "text/plain", []byte("hidden"))
	}
	env.blobs.seed(bucket+"/"+mixed+"/b_visible.txt", "text/plain", []byte("visible"))
	env.blobs.seed(bucket+"/"+mixed+"/c_hidden/deep.txt", "text/plain", []byte("hidden-sub"))
	env.blobs.seed(bucket+"/"+mixed+"/d_visible/sub.txt", "text/plain", []byte("visible-sub"))
	env.blobs.seed(bucket+"/"+mixed+"/e_hidden.txt", "text/plain", []byte("hidden-end"))

	objURL := "/v1/buckets/" + bucket + "/objects/"

	// Both an unauthenticated guest and an authenticated user can download shared files via every download path.
	for _, who := range []string{"", user} {
		esc := noListingEscapePath(oddFile)

		// 1. Plain redirect download and HEAD (including root-level 0-byte file).
		st, hdr, raw := env.do(t, http.MethodGet, who, objURL+esc, nil, nil)
		if st != http.StatusTemporaryRedirect || hdr.Get("Location") == "" {
			t.Fatalf("who=%q plain GET %s: status %d loc=%q body=%s", who, oddFile, st, hdr.Get("Location"), raw)
		}
		st, hdr, raw = env.do(t, http.MethodHead, who, objURL+esc, nil, nil)
		if st != http.StatusTemporaryRedirect || hdr.Get("Location") == "" {
			t.Fatalf("who=%q HEAD %s: status %d loc=%q body=%s", who, oddFile, st, hdr.Get("Location"), raw)
		}
		st, hdr, raw = env.do(t, http.MethodGet, who, objURL+rootFile, nil, nil)
		if st != http.StatusTemporaryRedirect || hdr.Get("Location") == "" {
			t.Fatalf("who=%q root 0-byte GET %s: status %d loc=%q body=%s", who, rootFile, st, hdr.Get("Location"), raw)
		}
		st, hdr, raw = env.do(t, http.MethodHead, who, objURL+rootFile, nil, nil)
		if st != http.StatusTemporaryRedirect || hdr.Get("Location") == "" {
			t.Fatalf("who=%q root 0-byte HEAD %s: status %d loc=%q body=%s", who, rootFile, st, hdr.Get("Location"), raw)
		}

		// 2. Signed address with alt=url.
		st, _, raw = env.do(t, http.MethodGet, who, objURL+esc+"?alt=url", nil, nil)
		if st != http.StatusOK {
			t.Fatalf("who=%q alt=url %s: status %d body=%s", who, oddFile, st, raw)
		}
		var urlResp map[string]string
		if err := json.Unmarshal(raw, &urlResp); err != nil || urlResp["url"] == "" || urlResp["expiresAt"] == "" {
			t.Fatalf("who=%q alt=url decode: %s", who, raw)
		}

		// 3. Download disposition (bare ?download, redirect, and alt=url with custom name).
		st, hdr, raw = env.do(t, http.MethodGet, who, objURL+esc+"?download", nil, nil)
		if st != http.StatusTemporaryRedirect || !strings.Contains(hdr.Get("Location"), "disposition=") {
			t.Fatalf("who=%q bare download: status %d loc=%q body=%s", who, st, hdr.Get("Location"), raw)
		}
		st, _, raw = env.do(t, http.MethodGet, who, objURL+esc+"?alt=url&download=saved.jpg", nil, nil)
		if st != http.StatusOK || !strings.Contains(string(raw), "saved.jpg") {
			t.Fatalf("who=%q alt=url&download=saved.jpg: status %d body=%s", who, st, raw)
		}

		// 4. Partial-file Range request.
		st, hdr, raw = env.do(t, http.MethodGet, who, objURL+esc, map[string]string{"Range": "bytes=0-3"}, nil)
		if (st != http.StatusTemporaryRedirect || hdr.Get("Location") == "") && st != http.StatusPartialContent {
			t.Fatalf("who=%q Range GET %s: status %d loc=%q body=%s", who, oddFile, st, hdr.Get("Location"), raw)
		}

		// 5. Missing file in download-only folder returns 404 (not 403) across GET, HEAD, and ?download.
		for _, mc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, objURL + shared + "/missing.jpg"},
			{http.MethodHead, objURL + shared + "/missing.jpg"},
			{http.MethodGet, objURL + shared + "/missing.jpg?download"},
			{http.MethodGet, objURL + shared + "/missing.jpg?download=save.jpg"},
			{http.MethodGet, objURL + shared + "/missing.jpg?alt=url&download=save.jpg"},
		} {
			st, _, raw = env.do(t, mc.method, who, mc.path, nil, nil)
			if st != http.StatusNotFound {
				t.Fatalf("who=%q missing %s %s in download-only folder: status %d, want 404: %s", who, mc.method, mc.path, st, raw)
			}
		}

		// 6. Download-only file via forbid-on-listing rule is downloadable.
		st, _, raw = env.do(t, http.MethodGet, who, objURL+forbidList+"/secret.txt", nil, nil)
		if st != http.StatusTemporaryRedirect {
			t.Fatalf("who=%q forbid-list GET: status %d, want 307: %s", who, st, raw)
		}

		// 7. Listing the download-only folder gives the exact same empty page as a missing folder.
		st, gotShared, rawShared := env.listBucket(t, bucket, who, shared, 0, "")
		if st != http.StatusOK {
			t.Fatalf("who=%q list %s: status %d body=%s", who, shared, st, rawShared)
		}
		if len(gotShared.Files) != 0 || len(gotShared.Folders) != 0 || gotShared.NextPageToken != "" {
			t.Fatalf("who=%q list %s leaked entries or token: %+v", who, shared, gotShared)
		}
		stMissing, _, rawMissing := env.listBucket(t, bucket, who, "nonexistent-"+tag, 0, "")
		if stMissing != http.StatusOK || string(rawShared) != string(rawMissing) {
			t.Fatalf("who=%q download-only folder listing differs from missing folder: got=%s missing=%s", who, rawShared, rawMissing)
		}

		// 8. Nested subfolder under download-only folder is also hidden.
		st, gotSub, raw := env.listBucket(t, bucket, who, shared+"/sub", 0, "")
		if st != http.StatusOK || len(gotSub.Files) != 0 || len(gotSub.Folders) != 0 || gotSub.NextPageToken != "" {
			t.Fatalf("who=%q list %s/sub: status %d got=%+v raw=%s", who, shared, st, gotSub, raw)
		}

		// 9. Bucket root omits rootFile, shared, forbidList, and users; keeps both and mixed.
		st, rootList, raw := env.listBucket(t, bucket, who, "", 0, "")
		if st != http.StatusOK {
			t.Fatalf("who=%q list root: status %d body=%s", who, st, raw)
		}
		if len(rootList.Files) != 0 {
			t.Fatalf("who=%q root files %v must not include download-only root file %q", who, rootList.Files, rootFile)
		}
		for _, hidden := range []string{shared, forbidList, "users"} {
			if slices.Contains(rootList.Folders, hidden) {
				t.Fatalf("who=%q root folders %v must not include download-only folder %q", who, rootList.Folders, hidden)
			}
		}
		for _, vis := range []string{both, mixed} {
			if !slices.Contains(rootList.Folders, vis) {
				t.Fatalf("who=%q root folders %v missing visible folder %q", who, rootList.Folders, vis)
			}
		}

		// 10. Pagination over mixed folder skips all 20+ hidden files and hidden subfolder cleanly.
		st, p1, raw := env.listBucket(t, bucket, who, mixed, 1, "")
		if st != http.StatusOK {
			t.Fatalf("who=%q list %s page 1: status %d body=%s", who, mixed, st, raw)
		}
		if len(p1.Files) != 1 || p1.Files[0].Name != mixed+"/b_visible.txt" || len(p1.Folders) != 0 || p1.NextPageToken == "" {
			t.Fatalf("who=%q list %s page 1: got %+v", who, mixed, p1)
		}
		st, p2, raw := env.listBucket(t, bucket, who, mixed, 1, p1.NextPageToken)
		if st != http.StatusOK {
			t.Fatalf("who=%q list %s page 2: status %d body=%s", who, mixed, st, raw)
		}
		if len(p2.Files) != 0 || !slices.Equal(p2.Folders, []string{mixed + "/d_visible"}) || p2.NextPageToken != "" {
			t.Fatalf("who=%q list %s page 2: got %+v", who, mixed, p2)
		}
		st, allMixed, raw := env.listBucket(t, bucket, who, mixed, 2, "")
		if st != http.StatusOK || len(allMixed.Files) != 1 || allMixed.Files[0].Name != mixed+"/b_visible.txt" ||
			!slices.Equal(allMixed.Folders, []string{mixed + "/d_visible"}) || allMixed.NextPageToken != "" {
			t.Fatalf("who=%q list %s pageSize=2: status %d got=%+v raw=%s", who, mixed, st, allMixed, raw)
		}

		// 11. Hidden files in mixed/ are still downloadable.
		st, _, raw = env.do(t, http.MethodGet, who, objURL+mixed+"/c_hidden/deep.txt", nil, nil)
		if st != http.StatusTemporaryRedirect {
			t.Fatalf("who=%q download hidden mixed file: status %d, want 307: %s", who, st, raw)
		}
	}

	// A Workload principal also gets context.listing on download and listing.
	workload := &caller.Claims{Sub: "worker-" + tag, Kind: "workload"}
	st, hdr, raw := env.doClaims(t, http.MethodGet, workload, objURL+noListingEscapePath(oddFile), nil, nil)
	if st != http.StatusTemporaryRedirect || hdr.Get("Location") == "" {
		t.Fatalf("workload GET %s: status %d loc=%q body=%s", oddFile, st, hdr.Get("Location"), raw)
	}
	st, hdr, raw = env.doClaims(t, http.MethodHead, workload, objURL+noListingEscapePath(oddFile), nil, nil)
	if st != http.StatusTemporaryRedirect || hdr.Get("Location") == "" {
		t.Fatalf("workload HEAD %s: status %d loc=%q body=%s", oddFile, st, hdr.Get("Location"), raw)
	}
	st, wlList, raw := env.listBucketClaims(t, bucket, workload, shared, 0, "")
	if st != http.StatusOK || len(wlList.Files) != 0 || len(wlList.Folders) != 0 {
		t.Fatalf("workload list download-only folder %s: status %d got=%+v raw=%s", shared, st, wlList, raw)
	}

	// Owner + contentType checks still work alongside context.listing.
	st, _, raw = env.do(t, http.MethodGet, user, objURL+"users/"+user+"/avatar.png", nil, nil)
	if st != http.StatusTemporaryRedirect {
		t.Fatalf("owner image download: status %d, want 307: %s", st, raw)
	}
	st, _, raw = env.do(t, http.MethodGet, user, objURL+"users/"+user+"/notes.txt", nil, nil)
	if st != http.StatusForbidden {
		t.Fatalf("owner non-image download: status %d, want 403: %s", st, raw)
	}
	st, userList, raw := env.listBucket(t, bucket, user, "users/"+user, 0, "")
	if st != http.StatusOK || len(userList.Files) != 0 || len(userList.Folders) != 0 {
		t.Fatalf("owner download-only listing: status %d got=%+v raw=%s", st, userList, raw)
	}
}

func TestNoListingListOnly(t *testing.T) {
	tag := noListingTag()
	bucket := "cat-" + tag
	catalog := "catalog-" + tag
	rootItem := "index-" + tag + ".txt"
	user := "bob-" + tag

	policies := fmt.Sprintf(`
permit (principal, action == Action::"readObject", resource in Folder::%q)
when { context has listing && context.listing };
permit (principal, action == Action::"readObject", resource == StorageObject::%q)
when { context has listing && context.listing };
`, catalog, rootItem)

	env := noListingSetupWithRules(t, noListingSchema, policies)

	itemName := catalog + "/price list+2026%20.txt"
	itemBytes := []byte("catalog-item-payload-12345")
	nestedName := catalog + "/nested/manual.pdf"
	nestedBytes := []byte("%PDF-1.7-manual")

	env.blobs.seed(bucket+"/"+rootItem, "text/plain", nil)
	env.blobs.seed(bucket+"/"+itemName, "text/plain", itemBytes)
	env.blobs.seed(bucket+"/"+nestedName, "application/pdf", nestedBytes)

	objURL := "/v1/buckets/" + bucket + "/objects/"

	callers := []struct {
		label  string
		claims *caller.Claims
	}{
		{"guest", nil},
		{"user", &caller.Claims{Sub: user}},
		{"workload", &caller.Claims{Sub: "worker-" + tag, Kind: "workload"}},
	}
	for _, c := range callers {
		// Bucket root shows catalog folder and root 0-byte file.
		st, root, raw := env.listBucketClaims(t, bucket, c.claims, "", 0, "")
		if st != http.StatusOK || !slices.Equal(root.Folders, []string{catalog}) ||
			len(root.Files) != 1 || root.Files[0].Name != rootItem || root.Files[0].Size != 0 {
			t.Fatalf("caller=%s list root: status %d got=%+v raw=%s", c.label, st, root, raw)
		}

		// Listing catalog shows file with exact name, size, contentType, and nested folder.
		st, got, raw := env.listBucketClaims(t, bucket, c.claims, catalog, 0, "")
		if st != http.StatusOK {
			t.Fatalf("caller=%s list %s: status %d body=%s", c.label, catalog, st, raw)
		}
		if len(got.Files) != 1 ||
			got.Files[0].Name != itemName ||
			got.Files[0].Size != int64(len(itemBytes)) ||
			got.Files[0].ContentType != "text/plain" ||
			!slices.Equal(got.Folders, []string{catalog + "/nested"}) ||
			got.NextPageToken != "" {
			t.Fatalf("caller=%s list %s: got %+v", c.label, catalog, got)
		}

		// Listing nested folder shows manual.pdf.
		st, sub, raw := env.listBucketClaims(t, bucket, c.claims, catalog+"/nested", 0, "")
		if st != http.StatusOK || len(sub.Files) != 1 ||
			sub.Files[0].Name != nestedName ||
			sub.Files[0].Size != int64(len(nestedBytes)) ||
			sub.Files[0].ContentType != "application/pdf" {
			t.Fatalf("caller=%s list %s/nested: status %d got=%+v raw=%s", c.label, catalog, st, sub, raw)
		}

		// Every way of opening the listed files (GET and HEAD, existing and missing) returns 403 without Location.
		esc := noListingEscapePath(itemName)
		cases := []struct {
			desc    string
			method  string
			path    string
			headers map[string]string
		}{
			{"root redirect", http.MethodGet, objURL + rootItem, nil},
			{"root HEAD", http.MethodHead, objURL + rootItem, nil},
			{"redirect", http.MethodGet, objURL + esc, nil},
			{"HEAD", http.MethodHead, objURL + esc, nil},
			{"alt=url", http.MethodGet, objURL + esc + "?alt=url", nil},
			{"download bare", http.MethodGet, objURL + esc + "?download", nil},
			{"download=named", http.MethodGet, objURL + esc + "?download=report.txt", nil},
			{"alt=url&download=1", http.MethodGet, objURL + esc + "?alt=url&download=1", nil},
			{"range", http.MethodGet, objURL + esc, map[string]string{"Range": "bytes=0-3"}},
			{"nested redirect", http.MethodGet, objURL + noListingEscapePath(nestedName), nil},
			{"nested HEAD", http.MethodHead, objURL + noListingEscapePath(nestedName), nil},
			{"missing redirect", http.MethodGet, objURL + catalog + "/missing.txt", nil},
			{"missing HEAD", http.MethodHead, objURL + catalog + "/missing.txt", nil},
			{"missing alt=url", http.MethodGet, objURL + catalog + "/missing.txt?alt=url", nil},
			{"missing download bare", http.MethodGet, objURL + catalog + "/missing.txt?download", nil},
			{"missing download=named", http.MethodGet, objURL + catalog + "/missing.txt?download=save.txt", nil},
			{"missing alt=url&download", http.MethodGet, objURL + catalog + "/missing.txt?alt=url&download=save.txt", nil},
			{"missing range", http.MethodGet, objURL + catalog + "/missing.txt", map[string]string{"Range": "bytes=0-3"}},
		}
		for _, tc := range cases {
			st, hdr, raw := env.doClaims(t, tc.method, c.claims, tc.path, tc.headers, nil)
			if st != http.StatusForbidden || hdr.Get("Location") != "" {
				t.Fatalf("caller=%s list-only %s (%s): status %d loc=%q, want 403 and no Location: %s", c.label, tc.method, tc.desc, st, hdr.Get("Location"), raw)
			}
		}
	}
}

func TestNoListingCopyAndRename(t *testing.T) {
	tag := noListingTag()
	shared := "shared-" + tag
	catalog := "catalog-" + tag
	dest := "dest-" + tag
	user := "carol-" + tag
	agentID := "bot-" + tag

	policies := fmt.Sprintf(`
permit (principal == User::%q, action == Action::"readObject", resource in Folder::%q)
when { context has listing && !context.listing };
permit (principal == Agent::%q, action == Action::"readObject", resource in Folder::%q)
when { context has listing && !context.listing };

permit (principal == User::%q, action == Action::"readObject", resource in Folder::%q)
when { context has listing && context.listing };
permit (principal == Agent::%q, action == Action::"readObject", resource in Folder::%q)
when { context has listing && context.listing };

permit (principal == User::%q, action == Action::"writeObject", resource in Folder::%q);
permit (principal == Agent::%q, action == Action::"writeObject", resource in Folder::%q);
permit (principal == User::%q, action == Action::"deleteObject", resource in Folder::%q);
permit (principal == Agent::%q, action == Action::"deleteObject", resource in Folder::%q);
permit (principal == User::%q, action == Action::"deleteObject", resource in Folder::%q);
permit (principal == Agent::%q, action == Action::"deleteObject", resource in Folder::%q);
`, user, shared, agentID, shared, user, catalog, agentID, catalog, user, dest, agentID, dest, user, shared, agentID, shared, user, catalog, agentID, catalog)

	env := noListingSetupWithRules(t, noListingSchema, policies)

	sharedCopySrc := shared + "/pic.png"
	sharedMoveSrc := shared + "/move.png"
	sharedAgentMoveSrc := shared + "/agent-move.png"
	catalogSrc := catalog + "/item.txt"
	env.blobs.seed("uploads/"+sharedCopySrc, "image/png", []byte("png-copy-data"))
	env.blobs.seed("uploads/"+sharedMoveSrc, "image/png", []byte("png-move-data"))
	env.blobs.seed("uploads/"+sharedAgentMoveSrc, "image/png", []byte("png-agent-move-data"))
	env.blobs.seed("uploads/"+catalogSrc, "text/plain", []byte("catalog-data"))

	// Copy from download-only folder succeeds (old name is checked with context.listing=false).
	st, _, raw := env.do(t, http.MethodPost, user,
		"/v1/buckets/uploads/objects/"+dest+"/copied.png?copyFrom="+url.QueryEscape(sharedCopySrc), nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("copy from download-only folder: status %d, want 201: %s", st, raw)
	}
	if !env.blobs.has("uploads/"+sharedCopySrc) || !env.blobs.has("uploads/"+dest+"/copied.png") {
		t.Fatalf("copy from download-only folder did not keep src and create dst")
	}

	// Rename (move=true) from download-only folder succeeds.
	st, _, raw = env.do(t, http.MethodPost, user,
		"/v1/buckets/uploads/objects/"+dest+"/moved.png?copyFrom="+url.QueryEscape(sharedMoveSrc)+"&move=true", nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("rename from download-only folder: status %d, want 201: %s", st, raw)
	}
	if env.blobs.has("uploads/"+sharedMoveSrc) || !env.blobs.has("uploads/"+dest+"/moved.png") {
		t.Fatalf("rename from download-only folder did not move object")
	}

	// Copy from list-only folder is refused with 403, leaving source and destination untouched.
	st, _, raw = env.do(t, http.MethodPost, user,
		"/v1/buckets/uploads/objects/"+dest+"/no-copy.txt?copyFrom="+url.QueryEscape(catalogSrc), nil, nil)
	if st != http.StatusForbidden {
		t.Fatalf("copy from list-only folder: status %d, want 403: %s", st, raw)
	}
	if !env.blobs.has("uploads/"+catalogSrc) || env.blobs.has("uploads/"+dest+"/no-copy.txt") {
		t.Fatalf("refused copy modified store")
	}

	// Rename from list-only folder is refused with 403, leaving source and destination untouched.
	st, _, raw = env.do(t, http.MethodPost, user,
		"/v1/buckets/uploads/objects/"+dest+"/no-move.txt?copyFrom="+url.QueryEscape(catalogSrc)+"&move=true", nil, nil)
	if st != http.StatusForbidden {
		t.Fatalf("rename from list-only folder: status %d, want 403: %s", st, raw)
	}
	if !env.blobs.has("uploads/"+catalogSrc) || env.blobs.has("uploads/"+dest+"/no-move.txt") {
		t.Fatalf("refused rename modified store")
	}

	// Delegated agent acting for user copies and renames from download-only (201) and is refused from list-only (403).
	agent := &caller.Claims{
		Sub:         agentID,
		Kind:        "agent",
		AgentRev:    "1",
		ActOnBehalf: user,
		Hops:        1,
		Scope:       "storage",
	}
	st, _, raw = env.doClaims(t, http.MethodPost, agent,
		"/v1/buckets/uploads/objects/"+dest+"/agent-copied.png?copyFrom="+url.QueryEscape(sharedCopySrc), nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("delegated agent copy from download-only folder: status %d, want 201: %s", st, raw)
	}
	st, _, raw = env.doClaims(t, http.MethodPost, agent,
		"/v1/buckets/uploads/objects/"+dest+"/agent-moved.png?copyFrom="+url.QueryEscape(sharedAgentMoveSrc)+"&move=true", nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("delegated agent rename from download-only folder: status %d, want 201: %s", st, raw)
	}
	st, _, raw = env.doClaims(t, http.MethodPost, agent,
		"/v1/buckets/uploads/objects/"+dest+"/agent-no-copy.txt?copyFrom="+url.QueryEscape(catalogSrc), nil, nil)
	if st != http.StatusForbidden {
		t.Fatalf("delegated agent copy from list-only folder: status %d, want 403: %s", st, raw)
	}
	st, _, raw = env.doClaims(t, http.MethodPost, agent,
		"/v1/buckets/uploads/objects/"+dest+"/agent-no-move.txt?copyFrom="+url.QueryEscape(catalogSrc)+"&move=true", nil, nil)
	if st != http.StatusForbidden {
		t.Fatalf("delegated agent rename from list-only folder: status %d, want 403: %s", st, raw)
	}

	// Missing source in download-only folder returns 404 (not 403) for copy and rename.
	for _, moveQ := range []string{"", "&move=true"} {
		st, _, raw = env.do(t, http.MethodPost, user,
			"/v1/buckets/uploads/objects/"+dest+"/missing.png?copyFrom="+url.QueryEscape(shared+"/absent.png")+moveQ, nil, nil)
		if st != http.StatusNotFound {
			t.Fatalf("missing src copy/move (%q) in download-only folder: status %d, want 404: %s", moveQ, st, raw)
		}
	}

	// Missing source in list-only folder returns 403 (not 404) for copy and rename.
	for _, moveQ := range []string{"", "&move=true"} {
		st, _, raw = env.do(t, http.MethodPost, user,
			"/v1/buckets/uploads/objects/"+dest+"/missing.txt?copyFrom="+url.QueryEscape(catalog+"/absent.txt")+moveQ, nil, nil)
		if st != http.StatusForbidden {
			t.Fatalf("missing src copy/move (%q) in list-only folder: status %d, want 403: %s", moveQ, st, raw)
		}
	}
}

func TestNoListingOtherActionsAndOldSchema(t *testing.T) {
	tag := noListingTag()
	user := "dave-" + tag

	// Part A: Schema with listing?: Bool; forbid writeObject and deleteObject if context has listing,
	// while requiring context has listing on readObject.
	policies := fmt.Sprintf(`
permit (principal == User::%q, action == Action::"readObject", resource in Folder::"box")
when { context has listing && !context.listing };
permit (principal == User::%q, action == Action::"readObject", resource in Folder::"dir")
when { context has listing && context.listing };

permit (principal == User::%q, action in [Action::"writeObject", Action::"deleteObject"], resource);
forbid (principal, action in [Action::"writeObject", Action::"deleteObject"], resource)
when { context has listing };
`, user, user, user)

	env := noListingSetupWithRules(t, noListingSchema, policies)

	// Upload (PUT): writeObject must not receive context.listing.
	st, _, raw := env.do(t, http.MethodPut, user, "/v1/buckets/uploads/objects/box/a.txt",
		map[string]string{"Content-Type": "text/plain"}, []byte("hello"))
	if st != http.StatusCreated {
		t.Fatalf("PUT upload rejected (must not pass context.listing to writeObject): status %d body=%s", st, raw)
	}

	// Register existing and missing: writeObject must not receive context.listing.
	env.blobs.seedUnregistered("uploads/box/raw.txt", "text/plain", []byte("raw"))
	st, _, raw = env.do(t, http.MethodPost, user, "/v1/buckets/uploads/objects/box/raw.txt", nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("POST register existing: status %d, want 201: %s", st, raw)
	}
	st, _, raw = env.do(t, http.MethodPost, user, "/v1/buckets/uploads/objects/box/nope.txt", nil, nil)
	if st != http.StatusNotFound {
		t.Fatalf("POST register missing: status %d, want 404 (not 403): %s", st, raw)
	}

	// Import walks a prefix and registers each file: writeObject must not receive context.listing.
	impPrefix := "imp-" + tag + "/"
	env.blobs.seedUnregistered("uploads/"+impPrefix+"one.txt", "text/plain", []byte("one"))
	env.blobs.seedUnregistered("uploads/"+impPrefix+"sub/two.txt", "text/plain", []byte("two"))
	impCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rep, err := env.api.Import(impCtx, caller.Principal{AuthType: event.AuthUser, ID: user}, "uploads", impPrefix, ImportOptions{})
	if err != nil {
		t.Fatalf("Import failed: %v", err)
	}
	if rep.Registered != 2 || rep.Failed != 0 {
		t.Fatalf("Import with forbid on writeObject context.listing: got %+v, want Registered=2 Failed=0", rep)
	}

	// Read (download-only) and list (list-only) confirm context.listing IS present on readObject.
	st, _, raw = env.do(t, http.MethodGet, user, "/v1/buckets/uploads/objects/box/a.txt", nil, nil)
	if st != http.StatusTemporaryRedirect {
		t.Fatalf("GET box/a.txt: status %d, want 307: %s", st, raw)
	}
	env.blobs.seed("uploads/dir/seen.txt", "text/plain", []byte("seen"))
	st, dirList, raw := env.list(t, user, "dir", 0, "")
	if st != http.StatusOK || len(dirList.Files) != 1 || dirList.Files[0].Name != "dir/seen.txt" {
		t.Fatalf("list dir: status %d got=%+v raw=%s", st, dirList, raw)
	}

	// Copy and rename: readObject gets listing=false, writeObject and deleteObject do NOT get listing.
	st, _, raw = env.do(t, http.MethodPost, user,
		"/v1/buckets/uploads/objects/box/b.txt?copyFrom="+url.QueryEscape("box/a.txt"), nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("copy with forbid on writeObject listing: status %d, want 201: %s", st, raw)
	}
	st, _, raw = env.do(t, http.MethodPost, user,
		"/v1/buckets/uploads/objects/box/c.txt?copyFrom="+url.QueryEscape("box/b.txt")+"&move=true", nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("rename with forbid on writeObject/deleteObject listing: status %d, want 201: %s", st, raw)
	}

	// Delete existing and missing: deleteObject must not receive context.listing.
	st, _, raw = env.do(t, http.MethodDelete, user, "/v1/buckets/uploads/objects/box/c.txt", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE existing: status %d, want 200: %s", st, raw)
	}
	st, _, raw = env.do(t, http.MethodDelete, user, "/v1/buckets/uploads/objects/box/absent.txt", nil, nil)
	if st != http.StatusNotFound {
		t.Fatalf("DELETE missing: status %d, want 404 (not 403): %s", st, raw)
	}

	// Part B: An existing ruleset whose schema does NOT declare `listing` still decides as before.
	oldEnv := noListingSetupDir(t, "../rules/testdata/ruleset")
	st, _, raw = oldEnv.do(t, http.MethodPut, "alice", "/v1/buckets/uploads/objects/users/alice/pic.png",
		map[string]string{"Content-Type": "image/png"}, []byte("png"))
	if st != http.StatusCreated {
		t.Fatalf("old schema PUT: status %d, want 201: %s", st, raw)
	}
	st, _, raw = oldEnv.do(t, http.MethodGet, "alice", "/v1/buckets/uploads/objects/users/alice/pic.png", nil, nil)
	if st != http.StatusTemporaryRedirect {
		t.Fatalf("old schema GET: status %d, want 307: %s", st, raw)
	}
	st, _, raw = oldEnv.do(t, http.MethodGet, "alice", "/v1/buckets/uploads/objects/users/alice/pic.png?alt=url", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("old schema GET alt=url: status %d, want 200: %s", st, raw)
	}
	st, oldList, raw := oldEnv.list(t, "alice", "users/alice", 0, "")
	if st != http.StatusOK || len(oldList.Files) != 1 || oldList.Files[0].Name != "users/alice/pic.png" {
		t.Fatalf("old schema list: status %d got=%+v raw=%s", st, oldList, raw)
	}
	st, _, raw = oldEnv.do(t, http.MethodPost, "alice",
		"/v1/buckets/uploads/objects/users/alice/pic2.png?copyFrom="+url.QueryEscape("users/alice/pic.png"), nil, nil)
	if st != http.StatusCreated {
		t.Fatalf("old schema copy: status %d, want 201: %s", st, raw)
	}
	st, _, raw = oldEnv.do(t, http.MethodDelete, "alice", "/v1/buckets/uploads/objects/users/alice/pic2.png", nil, nil)
	if st != http.StatusOK {
		t.Fatalf("old schema delete: status %d, want 200: %s", st, raw)
	}
}

var (
	noListingCedarFenceRE = regexp.MustCompile("(?s)```cedar\\s*\\n(.*?)\\n```")
	noListingFolderRE     = regexp.MustCompile(`Folder::"([^"]+)"`)
	noListingPosRE        = regexp.MustCompile(`(^|[^!])context\.listing`)
	noListingEqFalseRE    = regexp.MustCompile(`context\.listing\s*(?:==\s*false|!=\s*true)`)
	noListingGetWordRE    = regexp.MustCompile("(?i)(?:`(?:allow\\s+)?get(?:[:;][^`]*)?`|\\ballow\\s+get\\b|\\|\\s*`?(?:allow\\s+)?get`?\\s*\\|)")
	noListingListWordRE   = regexp.MustCompile("(?i)(?:`(?:allow\\s+)?list(?:[:;][^`]*)?`|\\ballow\\s+list\\b|\\|\\s*`?(?:allow\\s+)?list`?\\s*\\|)")
	noListingClauseSepRE  = regexp.MustCompile(`[\n;,]+|\.\s+|\.$|\band\b`)
)

func TestNoListingDocs(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "storage.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	lower := strings.ToLower(doc)

	// Must document context.listing and how download-only (!context.listing) is written.
	if !strings.Contains(doc, "context.listing") {
		t.Fatalf("docs/storage.md does not document context.listing")
	}
	if !strings.Contains(doc, "!context.listing") && !noListingEqFalseRE.MatchString(doc) {
		t.Fatalf("docs/storage.md does not show download-only rule with !context.listing")
	}

	// Must show how Firebase's read, get, and list map to context.listing without inverting get and list.
	for _, word := range []string{"read", "get", "list"} {
		if !strings.Contains(lower, word) {
			t.Fatalf("docs/storage.md missing %q in Firebase read/get/list explanation", word)
		}
	}

	// Validate fenced Cedar example blocks mentioning context.listing against the real rules engine.
	cedarMatches := noListingCedarFenceRE.FindAllStringSubmatch(doc, -1)
	checkedCedar := 0
	for _, m := range cedarMatches {
		block := m[1]
		if !strings.Contains(block, "context.listing") || !strings.Contains(block, "readObject") {
			continue
		}
		checkedCedar++
		folder := "shared"
		if fm := noListingFolderRE.FindStringSubmatch(block); len(fm) == 2 {
			folder = fm[1]
		}
		docEnv := noListingSetupWithRules(t, noListingSchema, block)
		docEnv.blobs.seed("uploads/"+folder+"/sample.jpg", "image/jpeg", []byte("img"))
		dlSt, _, _ := docEnv.do(t, http.MethodGet, "alice", "/v1/buckets/uploads/objects/"+folder+"/sample.jpg", nil, nil)
		_, listed, _ := docEnv.list(t, "alice", folder, 0, "")
		if strings.Contains(block, "!context.listing") || noListingEqFalseRE.MatchString(block) {
			if dlSt != http.StatusTemporaryRedirect || len(listed.Files) != 0 {
				t.Fatalf("download-only cedar example in docs/storage.md gave GET=%d listed=%d, want 307 and 0:\n%s", dlSt, len(listed.Files), block)
			}
		}
	}
	if checkedCedar == 0 {
		t.Fatalf("docs/storage.md has no cedar example block showing readObject with context.listing")
	}

	// Check prose/tables (outside fenced code blocks) in paragraphs mentioning context.listing
	// so Firebase get and list are mapped the right way round.
	prose := noListingCedarFenceRE.ReplaceAllString(doc, "\n\n")
	getOK, listOK := false, false
	for _, para := range strings.Split(prose, "\n\n") {
		if !strings.Contains(para, "context.listing") {
			continue
		}
		var units []string
		if strings.Contains(para, "\n|") || strings.HasPrefix(strings.TrimSpace(para), "|") {
			units = strings.Split(para, "\n")
		} else {
			// Unwrap soft-wrapped markdown prose lines while keeping list items separate.
			var cur []string
			for _, line := range strings.Split(para, "\n") {
				tr := strings.TrimSpace(line)
				if tr == "" {
					continue
				}
				if strings.HasPrefix(tr, "- ") || strings.HasPrefix(tr, "* ") {
					if len(cur) > 0 {
						units = append(units, strings.Join(cur, " "))
						cur = nil
					}
					cur = append(cur, tr)
				} else {
					cur = append(cur, tr)
				}
			}
			if len(cur) > 0 {
				units = append(units, strings.Join(cur, " "))
			}
		}
		for _, unit := range units {
			for _, rawClause := range noListingClauseSepRE.Split(unit, -1) {
				cl := strings.ToLower(strings.TrimSpace(rawClause))
				if cl == "" || strings.Contains(cl, "-recursive") {
					continue
				}
				hasGet := noListingGetWordRE.MatchString(cl)
				hasList := noListingListWordRE.MatchString(cl)
				if hasGet == hasList {
					continue
				}
				var hasNeg, hasPos bool
				if strings.Contains(cl, "context.listing") {
					hasNeg = strings.Contains(cl, "!context.listing") || noListingEqFalseRE.MatchString(cl) || strings.Contains(cl, "false")
					hasPos = (noListingPosRE.MatchString(cl) && !noListingEqFalseRE.MatchString(cl) && !strings.Contains(cl, "false")) || strings.Contains(cl, "true")
				} else {
					hasNeg = strings.Contains(cl, "false")
					hasPos = strings.Contains(cl, "true")
				}
				if hasGet {
					if hasPos && !hasNeg {
						t.Fatalf("docs/storage.md maps Firebase get to positive context.listing (should be !context.listing or false): %q", rawClause)
					}
					if hasNeg && !hasPos {
						getOK = true
					}
				}
				if hasList {
					if hasNeg && !hasPos {
						t.Fatalf("docs/storage.md maps Firebase list to negated !context.listing (should be context.listing or true): %q", rawClause)
					}
					if hasPos && !hasNeg {
						listOK = true
					}
				}
			}
		}
	}
	if !getOK || !listOK {
		t.Fatalf("docs/storage.md must clearly map Firebase get to !context.listing (got %v) and list to context.listing (got %v)", getOK, listOK)
	}

	// Must explain that `flyerbase storage get -recursive` needs both listing and download.
	recIdx := strings.Index(doc, "### Saving a folder")
	if recIdx < 0 {
		t.Fatalf("docs/storage.md missing '### Saving a folder' section")
	}
	recEnd := strings.Index(doc[recIdx+1:], "\n## ")
	var recSection string
	if recEnd >= 0 {
		recSection = strings.ToLower(doc[recIdx : recIdx+1+recEnd])
	} else {
		recSection = strings.ToLower(doc[recIdx:])
	}
	hasRecNote := (strings.Contains(recSection, "list") && (strings.Contains(recSection, "both") || strings.Contains(recSection, "download") || strings.Contains(recSection, "context.listing")))
	if !hasRecNote {
		// Also accept a mention near `-recursive` anywhere in docs/storage.md.
		for off := 0; off < len(doc); {
			i := strings.Index(doc[off:], "-recursive")
			if i < 0 {
				break
			}
			pos := off + i
			w := strings.ToLower(doc[max(0, pos-200):min(len(doc), pos+400)])
			if strings.Contains(w, "list") && (strings.Contains(w, "both") || strings.Contains(w, "download") || strings.Contains(w, "context.listing")) {
				hasRecNote = true
				break
			}
			off = pos + len("-recursive")
		}
	}
	if !hasRecNote {
		t.Fatalf("docs/storage.md does not state that flyerbase storage get -recursive needs both listing and download")
	}
}

func TestNoListingDemo(t *testing.T) {
	policies := `
permit (principal, action == Action::"readObject", resource in Folder::"shared")
when { context has listing && !context.listing };

permit (principal, action == Action::"readObject", resource in Folder::"catalog")
when { context has listing && context.listing };
`
	env := noListingSetupWithRules(t, noListingSchema, policies)
	env.blobs.seed("uploads/shared/photo.jpg", "image/jpeg", []byte("photo-bytes"))
	env.blobs.seed("uploads/catalog/price.pdf", "application/pdf", []byte("pdf-bytes"))

	dlShared, _, _ := env.do(t, http.MethodGet, "", "/v1/buckets/uploads/objects/shared/photo.jpg", nil, nil)
	_, listShared, _ := env.list(t, "", "shared", 0, "")
	_, listRoot, _ := env.list(t, "", "", 0, "")
	_, listCatalog, _ := env.list(t, "", "catalog", 0, "")
	dlCatalog, _, _ := env.do(t, http.MethodGet, "", "/v1/buckets/uploads/objects/catalog/price.pdf", nil, nil)

	// Print deterministic output before checking so base runs show the "before" state.
	fmt.Printf("Download-only folder (shared/):\n")
	fmt.Printf("  GET /v1/buckets/uploads/objects/shared/photo.jpg -> %d\n", dlShared)
	fmt.Printf("  GET /v1/buckets/uploads/objects?folder=shared    -> files=%d folders=%v\n", len(listShared.Files), listShared.Folders)
	fmt.Printf("  GET /v1/buckets/uploads/objects                  -> folders=%v\n", listRoot.Folders)
	fmt.Printf("Listing-only folder (catalog/):\n")
	fmt.Printf("  GET /v1/buckets/uploads/objects?folder=catalog   -> files=%d\n", len(listCatalog.Files))
	fmt.Printf("  GET /v1/buckets/uploads/objects/catalog/price.pdf -> %d\n", dlCatalog)

	if dlShared != http.StatusTemporaryRedirect {
		t.Fatalf("download-only GET shared/photo.jpg: got %d, want 307", dlShared)
	}
	if len(listShared.Files) != 0 || len(listShared.Folders) != 0 {
		t.Fatalf("download-only list shared: got %+v, want empty", listShared)
	}
	if slices.Contains(listRoot.Folders, "shared") || !slices.Contains(listRoot.Folders, "catalog") {
		t.Fatalf("root folders: got %v, want [catalog] without shared", listRoot.Folders)
	}
	if len(listCatalog.Files) != 1 || listCatalog.Files[0].Name != "catalog/price.pdf" {
		t.Fatalf("list-only list catalog: got %+v", listCatalog)
	}
	if dlCatalog != http.StatusForbidden {
		t.Fatalf("list-only GET catalog/price.pdf: got %d, want 403", dlCatalog)
	}
}
