package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// storageFlagsOf has the flags of the commands that go through the Storage
// API. All others are import's.
var storageFlagsOf = map[string][]string{
	"url": {"list", "get", "put", "delete"}, "token-file": {"list", "get", "put", "delete"},
	"refresh-token-file": {"list", "get", "put", "delete"}, "auth-url": {"list", "get", "put", "delete"},
	"overwrite": {"get"}, "type": {"put"},
}

// storageArgs refuses a command with arguments or flags that it doesn't take.
func storageArgs(pos, given []string) error {
	if len(pos) == 0 {
		return errStorageUsage
	}
	command, args := pos[0], pos[1:]
	want, ok := map[string][2]int{"import": {1, 2}, "list": {1, 2}, "get": {2, 3}, "put": {3, 3}, "delete": {2, 2}}[command]
	if !ok || len(args) < want[0] || len(args) > want[1] {
		return errStorageUsage
	}
	for _, name := range given {
		commands := storageFlagsOf[name]
		if commands == nil {
			commands = []string{"import"}
		}
		if !slices.Contains(commands, command) {
			return fmt.Errorf("-%s is for %s, and %s doesn't take it", name, strings.Join(commands, ", "), command)
		}
	}
	if command == "import" {
		return nil
	}
	if b := args[0]; b == "" || b == "." || b == ".." || strings.Contains(b, "/") {
		return fmt.Errorf("%q isn't the name of a bucket", b)
	}
	if command == "list" {
		return nil
	}
	if slices.ContainsFunc(strings.Split(args[1], "/"), func(s string) bool { return s == "" || s == "." || s == ".." }) {
		return fmt.Errorf("%q isn't the name of a file", args[1])
	}
	return nil
}

var errStorageUsage = errors.New("missing or wrong arguments")

// storageAsked is a command that goes through the Storage API.
type storageAsked struct {
	pos       []string // the command and its arguments
	url       string
	signIn    *dataSignIn
	tokenFile *string // nil without the flag
	typ       *string // nil without the flag
	overwrite bool
}

// storageFiles runs one.
func storageFiles(a storageAsked, stdout io.Writer) error {
	if a.typ != nil && strings.TrimSpace(*a.typ) == "" {
		return errors.New("-type is empty: want one such as image/png")
	}
	base, err := apiAddress("Storage API", a.url)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c := newStorageClient(base, a.signIn, a.pos[1])
	if c.signIn != nil {
		c.token, err = c.signIn.next(ctx)
		if err != nil {
			return c.signIn.clean(err)
		}
	} else {
		c.token.text, err = apiToken(a.tokenFile)
		if err != nil {
			return err
		}
	}
	switch a.pos[0] {
	case "list":
		folder := ""
		if len(a.pos) == 3 {
			folder = a.pos[2]
		}
		err = c.list(ctx, stdout, folder)
	case "get":
		file := "."
		if len(a.pos) == 4 {
			file = a.pos[3]
		}
		err = c.get(ctx, stdout, a.pos[2], file, a.overwrite)
	case "put":
		typ := fileType(a.pos[2], a.pos[3])
		if a.typ != nil {
			typ = *a.typ
		}
		err = c.put(ctx, stdout, a.pos[2], a.pos[3], typ)
	case "delete":
		err = c.delete(ctx, stdout, a.pos[2])
	}
	if err == nil {
		return nil
	}
	// The API's words, or a proxy's, can have the token in them, and
	// characters that a terminal acts on.
	if c.signIn != nil {
		err = c.signIn.clean(err)
	} else {
		err = withoutToken(err, c.token.text)
	}
	return errors.New(spelled(err.Error(), "\n"))
}

// storageWait is how long the API or the store may be silent.
const storageWait = time.Minute

// storageClient asks a Storage API for the files of one bucket.
type storageClient struct {
	base   *url.URL
	token  dataToken
	signIn *dataSignIn
	bucket string
	http   *http.Client
}

func newStorageClient(base *url.URL, signIn *dataSignIn, bucket string) *storageClient {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = storageWait
	t.ExpectContinueTimeout = 5 * time.Second
	t.DisableCompression = true // a file is saved as it is stored
	return &storageClient{base: base, signIn: signIn, bucket: bucket, http: &http.Client{
		Transport: t,
		// The token is for the address that it was given for, not for where
		// that one points to.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// request is one to the API, about a file or with "" about the bucket.
func (c *storageClient) request(ctx context.Context, method, name string, q url.Values) (*http.Request, error) {
	at := []string{"v1", "buckets", url.PathEscape(c.bucket), "objects"}
	if name != "" {
		for _, s := range strings.Split(name, "/") {
			at = append(at, url.PathEscape(s))
		}
	}
	to := c.base.JoinPath(at...)
	all := to.Query()
	for k, v := range q {
		all[k] = v
	}
	to.RawQuery = all.Encode()
	req, err := http.NewRequestWithContext(ctx, method, to.String(), nil)
	if err == nil && c.token.text != "" {
		req.Header.Set("Authorization", "Bearer "+c.token.text)
	}
	return req, err
}

// answer sends req and reads the API's JSON into v, if the status is want.
// may is what a 403 says that you may not do with what.
func (c *storageClient) answer(req *http.Request, want int, may, what string, v any) error {
	res, err := c.send(req)
	if err != nil {
		return fmt.Errorf("can't reach the Storage API at %s: %w", c.base.Redacted(), err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == want || res.StatusCode == http.StatusOK {
		b, err := io.ReadAll(res.Body)
		if err != nil {
			return fmt.Errorf("the answer of the Storage API at %s broke off: %w", c.base.Redacted(), err)
		}
		if res.StatusCode != want || json.Unmarshal(b, v) != nil {
			return c.stranger()
		}
		return nil
	}
	if req.URL.Query().Has("alt") {
		res.Header.Del("Location") // can be a signed address
	}
	refused := refusal(res)
	switch res.StatusCode {
	case http.StatusForbidden:
		return fmt.Errorf("you may not %s %s: %w", may, what, refused)
	case http.StatusNotFound:
		return fmt.Errorf("%s does not exist: %w", what, refused)
	case http.StatusRequestEntityTooLarge:
		return fmt.Errorf("%s is too large: %w", what, refused)
	}
	return refused
}

// stranger is the error for an answer that isn't the API's.
func (c *storageClient) stranger() error {
	return fmt.Errorf("the answer from %s isn't one of the Storage API. Is that its address?", c.base.Redacted())
}

// send sends req. Its errors don't have the address, which can be signed.
func (c *storageClient) send(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	res, err := c.http.Do(req.WithContext(ctx))
	if err != nil {
		defer cancel(nil)
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		if e := (*url.Error)(nil); errors.As(err, &e) {
			err = e.Err
		}
		return nil, err
	}
	res.Body = &storageBody{ReadCloser: res.Body, ctx: ctx, cancel: cancel,
		silent: time.AfterFunc(storageWait, func() { cancel(fmt.Errorf("nothing more came for %s", storageWait)) })}
	return res, nil
}

// storageBody is what an answer has in it. Reading it ends with an error if
// nothing comes for storageWait, however long all of it takes.
type storageBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	silent *time.Timer
}

func (b *storageBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.silent.Reset(storageWait)
	if cause := context.Cause(b.ctx); err != nil && !errors.Is(err, io.EOF) && cause != nil {
		err = cause
	}
	return n, err
}

func (b *storageBody) Close() error {
	b.silent.Stop()
	b.cancel(nil)
	return b.ReadCloser.Close()
}

// storageFile is a file in an answer of the API.
type storageFile struct {
	Name        string `json:"name"`
	Size        *int64 `json:"size"`
	ContentType string `json:"contentType"`
}

// line is what list and put print of it.
func (f storageFile) line() string {
	return onOneLine(f.Name) + "\t" + strconv.FormatInt(*f.Size, 10) + "\t" + onOneLine(f.ContentType) + "\n"
}

// readPage retries only a rejected page. Keep its cursor unchanged and write
// nothing until the Storage API has returned the whole page.
func (c *storageClient) readPage(ctx context.Context, q url.Values, what string, page any) error {
	for retry := false; ; retry = true {
		if c.signIn != nil && (retry || c.token.over()) {
			token, err := c.signIn.next(ctx)
			if err != nil {
				return err
			}
			c.token = token
		}
		req, err := c.request(ctx, http.MethodGet, "", q)
		if err != nil {
			return err
		}
		err = c.answer(req, http.StatusOK, "read", what, page)
		var refused *dataRefused
		if c.signIn == nil || retry || !errors.As(err, &refused) || refused.status != http.StatusUnauthorized {
			return err
		}
	}
}

func (c *storageClient) list(ctx context.Context, w io.Writer, folder string) error {
	what := folder
	if folder == "" {
		what = c.bucket
	}
	q := url.Values{"folder": {folder}, "pageSize": {"1000"}}
	for {
		var page struct {
			Files         []storageFile `json:"files"`
			Folders       []string      `json:"folders"`
			NextPageToken string        `json:"nextPageToken"`
		}
		if err := c.readPage(ctx, q, what, &page); err != nil {
			return err
		}
		if page.Files == nil || page.Folders == nil || slices.Contains(page.Folders, "") ||
			slices.ContainsFunc(page.Files, func(f storageFile) bool { return f.Name == "" || f.Size == nil }) {
			return c.stranger()
		}
		var b strings.Builder
		for _, f := range page.Folders {
			b.WriteString(onOneLine(strings.TrimSuffix(f, "/")) + "/\n")
		}
		for _, f := range page.Files {
			b.WriteString(f.line())
		}
		if _, err := io.WriteString(w, b.String()); err != nil {
			return err
		}
		// Only a page without a token is the last one, however few files a
		// page has.
		switch page.NextPageToken {
		case "":
			return nil
		case q.Get("pageToken"):
			return c.stranger()
		}
		q.Set("pageToken", page.NextPageToken)
	}
}

func (c *storageClient) delete(ctx context.Context, w io.Writer, name string) error {
	req, err := c.request(ctx, http.MethodDelete, name, nil)
	if err != nil {
		return err
	}
	var was storageFile
	if err := c.answer(req, http.StatusOK, "delete", name, &was); err != nil {
		return err
	}
	if was.Name != name {
		return c.stranger()
	}
	_, err = fmt.Fprintf(w, "%s\tdeleted\n", onOneLine(name))
	return err
}

func (c *storageClient) put(ctx context.Context, w io.Writer, name, file, typ string) error {
	// Before it is opened, which would wait at a named pipe.
	info, err := os.Stat(file)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s isn't a file that can be uploaded", file)
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	req, err := c.request(ctx, http.MethodPut, name, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", typ)
	req.Body, req.ContentLength = http.NoBody, info.Size()
	if info.Size() > 0 { // else the API would hear of no size
		req.Body = io.NopCloser(f)
		// The API says whether it takes the file before it gets it. It hangs
		// up on one that is too large, and its answer could get lost.
		req.Header.Set("Expect", "100-continue")
	}
	var is storageFile
	if err := c.answer(req, http.StatusCreated, "write", name, &is); err != nil {
		return err
	}
	if is.Name != name || is.Size == nil {
		return c.stranger()
	}
	_, err = io.WriteString(w, is.line())
	return err
}

// get saves the file name as file, or in it if that is a directory.
func (c *storageClient) get(ctx context.Context, w io.Writer, name, file string, overwrite bool) error {
	if info, err := os.Stat(file); err == nil && info.IsDir() {
		last := path.Base(name)
		if filepath.Base(last) != last || !filepath.IsLocal(last) {
			return fmt.Errorf("%q can't be the name of a file on this computer: say what to save it as", last)
		}
		file = filepath.Join(file, last)
	}
	if err := freeFor(file, overwrite); err != nil {
		return err
	}
	req, err := c.request(ctx, http.MethodGet, name, url.Values{"alt": {"url"}})
	if err != nil {
		return err
	}
	var at struct {
		URL string `json:"url"`
	}
	if err := c.answer(req, http.StatusOK, "read", name, &at); err != nil {
		return err
	}
	if u, err := url.Parse(at.URL); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return c.stranger()
	}

	part, err := newPart(file)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(part.Name()) }() // unless it has taken its place
	n, err := c.download(ctx, part, at.URL)
	if closed := part.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return fmt.Errorf("%s wasn't saved: %w", name, err)
	}
	if err := takePlace(part.Name(), file, overwrite); err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\t%d bytes\n", onOneLine(file), n)
	return err
}

// download writes what is at a signed address to w. It isn't the API's, so the
// token doesn't go there.
func (c *storageClient) download(ctx context.Context, w io.Writer, from string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return 0, errors.New("the Storage API gave an address that can't be one")
	}
	res, err := c.send(req)
	if err != nil {
		return 0, fmt.Errorf("can't reach the store: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("the store answered %d %s", res.StatusCode, http.StatusText(res.StatusCode))
	}
	n, err := io.Copy(w, res.Body)
	if err != nil {
		return n, fmt.Errorf("the download broke off after %d bytes: %w", n, err)
	}
	return n, nil
}

// freeFor is an error if a download can't be saved as file, for what is there.
// Of a link that is the link itself, whatever it points to, since the new file
// takes the place of that.
func freeFor(file string, overwrite bool) error {
	info, err := os.Lstat(file)
	switch {
	case err != nil:
		return nil
	case !info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0:
		return fmt.Errorf("%s is there already and isn't a file, so nothing can take its place", file)
	case !overwrite:
		return errThere(file)
	}
	return nil
}

func errThere(file string) error {
	return fmt.Errorf("%s is there already. With -overwrite the new file takes its place", file)
}

// newPart makes the file that a download goes to until it is whole. It is in
// the directory of file, so that it can take that name in one step.
func newPart(file string) (*os.File, error) {
	name := filepath.Join(filepath.Dir(file), fmt.Sprintf(".flyerbase-%016x.part", rand.Uint64()))
	// Not os.CreateTemp, whose files only their owner may read.
	part, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if e := (*fs.PathError)(nil); errors.As(err, &e) {
		err = fmt.Errorf("can't save %s: %w", file, e.Err)
	}
	return part, err
}

// takePlace gives part the name file. Without overwrite, what has come there
// since freeFor looked stays.
func takePlace(part, file string, overwrite bool) error {
	if !overwrite {
		err := os.Link(part, file)
		if err == nil {
			return nil
		}
		if !errors.Is(err, fs.ErrExist) {
			// Some file systems have no links. Take the name with an empty file.
			var f *os.File
			if f, err = os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666); err == nil {
				if err = f.Close(); err == nil {
					err = os.Rename(part, file)
				}
				if err != nil {
					_ = os.Remove(file)
				}
			}
		}
		if errors.Is(err, fs.ErrExist) {
			return errThere(file)
		}
		return err
	}
	if err := os.Rename(part, file); err != nil {
		if e := (*os.LinkError)(nil); errors.As(err, &e) {
			err = e.Err
		}
		return fmt.Errorf("can't save %s: %w", file, err)
	}
	return nil
}

// fileTypes are those that every computer should know. Others come from its own list.
var fileTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml",
	".pdf": "application/pdf", ".html": "text/html", ".css": "text/css", ".js": "text/javascript", ".json": "application/json",
	".txt": "text/plain", ".csv": "text/csv", ".md": "text/markdown", ".mp3": "audio/mpeg", ".mp4": "video/mp4", ".zip": "application/zip",
}

// fileType is the type that the ending of the first of these names stands for
// that has a known one.
func fileType(names ...string) string {
	for _, name := range names {
		ending := strings.ToLower(filepath.Ext(name))
		if typ := fileTypes[ending]; typ != "" {
			return typ
		}
		if typ := mime.TypeByExtension(ending); typ != "" {
			return typ
		}
	}
	return "application/octet-stream"
}
