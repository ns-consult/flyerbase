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
	"recursive": {"get"},

	"url": {"list", "get", "put", "delete"}, "token-file": {"list", "get", "put", "delete"},
	"refresh-token-file": {"list", "get", "put", "delete"}, "auth-url": {"list", "get", "put", "delete"},
	"overwrite": {"get"}, "type": {"put"}, "new": {"put"},
}

// storageArgs refuses a command with arguments or flags that it doesn't take.
func storageArgs(pos, given []string, recursive bool) error {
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
	if recursive {
		_, err := folderToSave(args[1])
		return err
	}
	if slices.ContainsFunc(strings.Split(args[1], "/"), func(s string) bool { return s == "" || s == "." || s == ".." }) {
		return fmt.Errorf("%q isn't the name of a file", args[1])
	}
	return nil
}

var errStorageUsage = errors.New("missing or wrong arguments")

// storageAsked is a command that goes through the Storage API.
type storageAsked struct {
	refreshFile *string // nil without the flag
	authURL     string
	authGiven   bool // it is from the flag

	pos       []string // the command and its arguments
	url       string
	tokenFile *string // nil without the flag
	typ       *string // nil without the flag
	overwrite bool
	recursive bool
	onlyNew   bool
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
	var token string
	var signIn *dataSignIn
	switch {
	case a.refreshFile != nil && a.tokenFile != nil:
		return errors.New("-refresh-token-file and -token-file don't go together: give one of them")
	case a.refreshFile != nil:
		signIn, err = newDataSignIn(*a.refreshFile, a.authURL, a.authGiven)
	case a.authGiven:
		return errors.New("-auth-url goes with -refresh-token-file only")
	default:
		token, err = apiToken(a.tokenFile)
	}
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c := newStorageClient(base, token, a.pos[1])
	if signIn != nil {
		c.signIn = signIn
		if err := c.renew(ctx); err != nil {
			return errors.New(spelled(signIn.clean(err).Error(), "\n"))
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
		if a.recursive {
			dir := ""
			if len(a.pos) == 4 {
				if dir = a.pos[3]; dir == "" {
					return errors.New("the name of the directory is empty")
				}
			}
			var folder string
			if folder, err = folderToSave(a.pos[2]); err == nil {
				err = c.getAll(ctx, stdout, folder, dir, a.overwrite)
			}
			break
		}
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
		err = c.put(ctx, stdout, a.pos[2], a.pos[3], typ, a.onlyNew)
	case "delete":
		err = c.delete(ctx, stdout, a.pos[2])
	}
	if err == nil {
		return nil
	}
	// The API's words, or a proxy's, can have the token in them, and
	// characters that a terminal acts on.
	if signIn != nil {
		err = signIn.clean(err)
	}
	return errors.New(spelled(withoutToken(err, token).Error(), "\n"))
}

// storageWait is how long the API or the store may be silent.
const storageWait = time.Minute

// storageLastWord is how long an interrupted command still waits for the Auth
// API: its answer can have the only refresh token that is good from then on.
const storageLastWord = 2 * time.Second

// storageClient asks a Storage API for the files of one bucket.
type storageClient struct {
	base   *url.URL
	token  string
	bucket string
	http   *http.Client

	signIn *dataSignIn // where the token comes from, or nil
	got    dataToken   // the one that it gave last
	listed bool        // a page of a list was asked for
}

func newStorageClient(base *url.URL, token, bucket string) *storageClient {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = storageWait
	t.ExpectContinueTimeout = 5 * time.Second
	t.DisableCompression = true // a file is saved as it is stored
	t.MaxIdleConnsPerHost = storageAtOnce
	return &storageClient{base: base, token: token, bucket: bucket, http: &http.Client{
		Transport: t,
		// The token is for the address that it was given for, not for where
		// that one points to.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// withoutTokens is err without any token in its words: the one that it sends
// now, and with a refresh token file every one that it has seen, each also
// as it stands in a form or an address.
func (c *storageClient) withoutTokens(err error) error {
	if err == nil {
		return nil
	}
	words := err.Error()
	if c.signIn != nil {
		words = c.signIn.hide(words)
	}
	if words = withoutTokens(words, []string{c.token}); words == err.Error() {
		return err
	}
	return errors.New(words)
}

// renew gets the next token.
func (c *storageClient) renew(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	asking, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(storageLastWord, stop) })()
	t, err := c.signIn.next(asking)
	if err != nil {
		return err
	}
	c.got, c.token = t, t.text
	return ctx.Err()
}

// renewFor gets the next token for a page of a list.
func (c *storageClient) renewFor(req *http.Request) error {
	if err := c.renew(req.Context()); err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return nil
}

// inTime gets the next token for a page of a list if the last one has run out. The
// first page goes with the first token, however long that took to come.
func (c *storageClient) inTime(req *http.Request) error {
	first := !c.listed
	c.listed = true
	if first || !c.got.over() {
		return nil
	}
	return c.renewFor(req)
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
	if err == nil && c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, err
}

// answer sends req and reads the API's JSON into v, if the status is want.
// may is what a 403 says that you may not do with what.
func (c *storageClient) answer(req *http.Request, want int, may, what string, v any) error {
	list := c.signIn != nil && req.Method == http.MethodGet && !req.URL.Query().Has("alt")
	if list {
		if err := c.inTime(req); err != nil {
			return err
		}
	}
	res, err := c.send(req)
	if list && err == nil && res.StatusCode == http.StatusUnauthorized {
		_ = res.Body.Close()
		if err := c.renewFor(req); err != nil {
			return err
		}
		res, err = c.send(req)
	}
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
	case http.StatusPreconditionFailed:
		return fmt.Errorf("%s exists already: %w", what, refused)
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

func (c *storageClient) list(ctx context.Context, w io.Writer, folder string) error {
	what := folder
	if folder == "" {
		what = c.bucket
	}
	q := url.Values{"folder": {folder}, "pageSize": {"1000"}}
	for {
		page, err := c.page(ctx, q, what)
		if err != nil {
			return err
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

// storagePage is a part of what is in a folder.
type storagePage struct {
	Files         []storageFile `json:"files"`
	Folders       []string      `json:"folders"`
	NextPageToken string        `json:"nextPageToken"`
}

// page asks for one part of a list of what.
func (c *storageClient) page(ctx context.Context, q url.Values, what string) (page storagePage, err error) {
	req, err := c.request(ctx, http.MethodGet, "", q)
	if err != nil {
		return page, err
	}
	if err := c.answer(req, http.StatusOK, "read", what, &page); err != nil {
		return page, err
	}
	if page.Files == nil || page.Folders == nil || slices.Contains(page.Folders, "") ||
		slices.ContainsFunc(page.Files, func(f storageFile) bool { return f.Name == "" || f.Size == nil }) {
		return page, c.stranger()
	}
	return page, nil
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

func (c *storageClient) put(ctx context.Context, w io.Writer, name, file, typ string, onlyNew bool) error {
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
	if onlyNew {
		req.Header.Set("If-None-Match", "*")
	}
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
	from, err := c.signed(ctx, name)
	if err != nil {
		return err
	}

	part, partName, err := newPart(anyDir{}, filepath.Dir(file), file)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(partName) }() // unless it has taken its place
	n, err := c.download(ctx, part, from)
	if closed := part.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return fmt.Errorf("%s wasn't saved: %w", name, err)
	}
	if err := takePlace(anyDir{}, partName, file, file, overwrite); err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\t%d bytes\n", onOneLine(file), n)
	return err
}

// signed asks for the address that a file can be loaded from.
func (c *storageClient) signed(ctx context.Context, name string) (string, error) {
	req, err := c.request(ctx, http.MethodGet, name, url.Values{"alt": {"url"}})
	if err != nil {
		return "", err
	}
	var at struct {
		URL string `json:"url"`
	}
	if err := c.answer(req, http.StatusOK, "read", name, &at); err != nil {
		return "", err
	}
	if u, err := url.Parse(at.URL); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return "", c.stranger()
	}
	return at.URL, nil
}

// download writes what is at a signed address to w.
func (c *storageClient) download(ctx context.Context, w io.Writer, from string) (int64, error) {
	res, err := c.open(ctx, from, "")
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Body.Close() }()
	return save(w, res)
}

// open asks the store for what is at a signed address, unless its MD5 is is. Then
// the store can answer 304. It isn't the API, so the token doesn't go there.
func (c *storageClient) open(ctx context.Context, from, is string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return nil, errors.New("the Storage API gave an address that can't be one")
	}
	if is != "" {
		req.Header.Set("If-None-Match", `"`+is+`"`)
	}
	res, err := c.send(req)
	if err != nil {
		return nil, fmt.Errorf("can't reach the store: %w", err)
	}
	if res.StatusCode != http.StatusOK && (is == "" || res.StatusCode != http.StatusNotModified) {
		_ = res.Body.Close()
		return nil, fmt.Errorf("the store answered %d %s", res.StatusCode, http.StatusText(res.StatusCode))
	}
	return res, nil
}

// save writes what is in the store's answer to w.
func save(w io.Writer, res *http.Response) (int64, error) {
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
	if err != nil {
		return nil
	}
	if err := replaceable(info, file); err != nil || overwrite {
		return err
	}
	return errThere(file)
}

// replaceable is an error if what is there as file is neither a file nor a link.
func replaceable(info fs.FileInfo, file string) error {
	if !info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%s is there already and isn't a file, so nothing can take its place", file)
	}
	return nil
}

func errThere(file string) error {
	return fmt.Errorf("%s is there already. With -overwrite the new file takes its place", file)
}

// storageDir is where files are saved. An os.Root is one.
type storageDir interface {
	OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error)
	Link(old, name string) error
	Rename(old, name string) error
	Remove(name string) error
}

// anyDir takes every path on this computer.
type anyDir struct{}

func (anyDir) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(name, flag, perm)
}
func (anyDir) Link(old, name string) error   { return os.Link(old, name) }
func (anyDir) Rename(old, name string) error { return os.Rename(old, name) }
func (anyDir) Remove(name string) error      { return os.Remove(name) }

// newPart makes the file that a download goes to until it is whole. dir is
// the directory of the file, so that it can take that name in one step, and
// file its path for people.
func newPart(in storageDir, dir, file string) (part *os.File, name string, err error) {
	name = filepath.Join(dir, fmt.Sprintf(".flyerbase-%016x.part", rand.Uint64()))
	// Not os.CreateTemp, whose files only their owner may read.
	part, err = in.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if e := (*fs.PathError)(nil); errors.As(err, &e) {
		err = fmt.Errorf("can't save %s: %w", file, e.Err)
	}
	return part, name, err
}

// takePlace gives part the name file. Without overwrite, what has come there
// since freeFor looked stays. shown is file for people.
func takePlace(in storageDir, part, file, shown string, overwrite bool) error {
	if !overwrite {
		err := in.Link(part, file)
		if err == nil {
			return nil
		}
		if !errors.Is(err, fs.ErrExist) {
			// Some file systems have no links. Take the name with an empty file.
			var f *os.File
			if f, err = in.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666); err == nil {
				if err = f.Close(); err == nil {
					err = in.Rename(part, file)
				}
				if err != nil {
					_ = in.Remove(file)
				}
			}
		}
		if errors.Is(err, fs.ErrExist) {
			return errThere(shown)
		}
		return err
	}
	if err := in.Rename(part, file); err != nil {
		if e := (*os.LinkError)(nil); errors.As(err, &e) {
			err = e.Err
		}
		return fmt.Errorf("can't save %s: %w", shown, err)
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
