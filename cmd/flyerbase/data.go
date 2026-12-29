package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nats-io/nats.go"

	"github.com/ns-consult/flyerbase/internal/query"
)

const dataUsage = `usage: flyerbase data get [flags] <path>
       flyerbase data list [flags] <collection>
       flyerbase data watch [flags] <collection or path>
       flyerbase data set [flags] <path> <fields>
       flyerbase data update [flags] <path> <fields>
       flyerbase data delete [flags] <path>
       flyerbase data load [flags] <file>
       flyerbase data history [flags] <path>

  get     print a document's fields as JSON, such as those of posts/p1
  list    print a collection's documents, one per line: the document's path, a
          tab and its fields as JSON
  watch   print what is there, one per line, and then a line for each change as
          it happens, until Ctrl-C: added, changed or removed, a tab, the path,
          a tab and the fields. It connects again by itself
  set     write a whole document: these fields and no others. If it isn't there,
          that creates it
  update  change these fields, each as a whole, and leave the others as they
          are. The document has to be there
  delete  delete a document. It has to be there
  load    write the documents of a file, one per line, as list -json prints them,
          or from the standard input, with - as the file. Many go in one
          request. A document that is there already is replaced. If something goes
          wrong, the error says from which line to go on
  history print what happened to a document, oldest first, one change per line:
          the version, the time, created, changed, deleted or erased, who it
          was, and the fields that are different since, with tabs between them.
          With -version, print the document as it was then

<fields> is a JSON object, such as '{"title": "Hello"}'. set and update print
which version the document is at then.

They ask the Data API as whoever the token belongs to, so the rules decide what
they print and change (docs/data-api.md#from-a-terminal). Only history doesn't: it
is for whoever runs the project, and reads the commit log itself, over NATS.

flags (history takes only -json of these, and load all but -json):
  -url URL          the Data API (default $FLYERBASE_DATA_URL, else
                    http://localhost:8080)
  -token-file FILE  the file with your token (default: the token in
                    $FLYERBASE_TOKEN; without one you aren't signed in)
  -refresh-token-file FILE   the file with your refresh token instead: the command
                    gets its tokens with it, watch and load each next one in
                    time, and writes a new refresh token to the file
  -auth-url URL     the Auth API that gives them (default $FLYERBASE_AUTH_URL)
  -json             print what the API answers: each document with its path,
                    data, version, times and types, or what became of a change.
                    With watch, "type" is what happened to the document

flags of set and update:
  -file FILE        take the fields from this file, or from the standard input
                    with -file -
  -type 'FIELD=TYPE'
                    the type of a value that plain JSON has none for, such as
                    'startsAt=timestamp': timestamp, bytes, reference, geopoint
                    or double. Give it again for another field

flags of set:
  -document FILE    write the document in this file, as get -json prints one: its
                    fields with their types, but not its version and times. Or
                    from the standard input, with -document -

flags of set, update and delete:
  -if-version N     change the document only if it is still at version N, or with
                    0 only if it isn't there

flags of load:
  -only-new         leave a document that is there already as it is, and count it
                    as skipped
  -from-line N      begin at this line, and don't look at those before it
  -dry-run          write nothing and ask nobody: name every line that isn't a
                    document, and print how many documents of each collection
                    are in the file
  -shards N         how many shards the database has (default 1)

flags of list, and of watch with a collection:
  -where 'FIELD OP VALUE'       only the documents that match, such as
                                'published == true' or 'tags in ["a", "b"]'.
                                VALUE is JSON. Give it again for another
                                filter: all have to match
  -order-by 'FIELD [asc|desc]'  sort by a field. Give it again to sort by
                                another one after it
  -limit N                      only the first N documents (watch: at most 1000,
                                which it also follows without this flag)

flags of history:
  -version N        print the whole document as it was after this change
  -nats URL         the NATS server (default $FLYERBASE_NATS_URL, else
                    nats://127.0.0.1:4222). $FLYERBASE_NATS_NKEY or
                    $FLYERBASE_NATS_NKEY_FILE signs in, where that is needed
  -project, -env, -database   whose log it is (default demo, dev, default)
  -shards N         how many shards the database has (default 1)`

// dataCmd runs the data CLI: it goes through the Data API, so it prints and
// changes what the rules let the token's owner see and change. Only history
// reads the commit log instead.
func dataCmd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("data", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, dataUsage) }
	addr := fs.String("url", envOr("FLYERBASE_DATA_URL", "http://localhost:8080"), "")
	tokenFile := fs.String("token-file", "", "")
	refreshFile := fs.String("refresh-token-file", "", "")
	authAddr := fs.String("auth-url", os.Getenv("FLYERBASE_AUTH_URL"), "")
	asJSON := fs.Bool("json", false, "")
	var q dataQuery
	fs.Func("where", "", func(s string) error {
		f, err := dataWhere(s)
		q.Where = append(q.Where, f)
		return err
	})
	fs.Func("order-by", "", func(s string) error {
		field, direction := dataField(s)
		if direction != "" && direction != "asc" && direction != "desc" {
			return fmt.Errorf("%q after the field is neither asc nor desc", direction)
		}
		q.OrderBy = append(q.OrderBy, query.Order{Field: field, Direction: direction})
		return nil
	})
	limit := 0
	fs.Func("limit", "", func(s string) (err error) {
		if limit, err = strconv.Atoi(s); err != nil || limit < 1 {
			return errors.New("want a number from 1")
		}
		return nil
	})
	ch := dataChange{}
	fs.StringVar(&ch.file, "file", "", "")
	fs.Func("document", "", func(s string) error {
		ch.document = &s
		return nil
	})
	fs.Func("type", "", func(s string) error {
		ch.typed = append(ch.typed, s)
		return nil
	})
	fs.Func("if-version", "", func(s string) error {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return errors.New("want the number of a version, or 0 for a document that isn't there")
		}
		ch.ifVersion = strconv.FormatUint(v, 10)
		return nil
	})
	load := dataLoad{from: 1}
	fs.BoolVar(&load.onlyNew, "only-new", false, "")
	fs.BoolVar(&load.dryRun, "dry-run", false, "")
	fs.Func("from-line", "", func(s string) (err error) {
		if load.from, err = strconv.Atoi(s); err != nil || load.from < 1 {
			return errors.New("want the number of a line, from 1")
		}
		return nil
	})
	past := dataHistory{}
	fs.StringVar(&past.nats, "nats", envOr("FLYERBASE_NATS_URL", nats.DefaultURL), "")
	fs.StringVar(&past.scope.Project, "project", "demo", "")
	fs.StringVar(&past.scope.Env, "env", "dev", "")
	fs.StringVar(&past.scope.Database, "database", "default", "")
	fs.IntVar(&past.shards, "shards", 1, "")
	fs.Func("version", "", func(s string) error {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return errors.New("want the number of a version, as the list has it")
		}
		past.version = &v
		return nil
	})
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if err := dataArgs(pos, given); errors.Is(err, errDataUsage) {
		fs.Usage()
		return err
	} else if err != nil {
		return err
	}
	if pos[0] == "history" { // it asks the log, so neither the API nor the token matters
		past.path = pos[1]
		return past.history(context.Background(), stdout, stderr, *asJSON)
	}
	if pos[0] == "load" {
		load.file, load.shards = pos[1], past.shards
		if err := dataLoadShards(load.shards); err != nil {
			return err
		}
		if load.dryRun { // nor do they here
			return load.check(stdout, stderr)
		}
	} else {
		load.file = pos[1]
	}
	base, err := apiAddress("Data API", *addr)
	if err != nil {
		return err
	}
	var token string
	var signIn *dataSignIn
	switch {
	case given["refresh-token-file"]:
		signIn, err = newDataSignIn(*refreshFile, *authAddr, given["auth-url"])
	case given["token-file"]:
		token, err = apiToken(tokenFile)
	default:
		token, err = apiToken(nil)
	}
	if err != nil {
		return err
	}

	c := dataClient{base: base, token: token, signIn: signIn, http: &http.Client{
		Timeout: time.Minute,
		// The token is for the address that it was given for, not for where
		// that one points to.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	switch pos[0] {
	case "watch":
		q.Limit = limit
		return c.watch(stdout, stderr, pos[1], q, *tokenFile, *asJSON)
	case "get":
		err = c.get(context.Background(), stdout, pos[1], *asJSON)
	case "set", "update", "delete":
		ch.command, ch.path = pos[0], pos[1]
		if len(pos) == 3 {
			ch.fields = []byte(pos[2])
		}
		err = c.change(context.Background(), stdout, ch, *asJSON)
	case "load":
		err = c.load(stdout, load)
	default:
		q.Collection = pos[1]
		var omitted []string
		if omitted, err = c.list(context.Background(), stdout, q, limit, *asJSON); err == nil && len(omitted) > 0 {
			_, _ = fmt.Fprintln(stderr, "flyerbase data: documents may be missing. These rules allow you to read them, but can't be turned into a filter for a list:", strings.Join(omitted, ", "))
		}
	}
	if signIn != nil {
		return signIn.clean(err)
	}
	return withoutToken(err, token)
}

// apiAddress reads the address of one of Flyerbase's APIs.
func apiAddress(api, addr string) (*url.URL, error) {
	base, err := url.Parse(addr)
	if err != nil || base.Scheme != "http" && base.Scheme != "https" || base.Host == "" {
		return nil, fmt.Errorf("the %s's address %q isn't one like http://localhost:8080", api, addr)
	}
	return base, nil
}

// apiToken is the token in file or, if that is nil, in the environment. It is
// empty for somebody who isn't signed in.
func apiToken(file *string) (string, error) {
	token, from := os.Getenv("FLYERBASE_TOKEN"), "$FLYERBASE_TOKEN"
	if file != nil {
		b, err := os.ReadFile(*file)
		if err != nil {
			return "", fmt.Errorf("no token: %w", err)
		}
		if token, from = string(b), *file; strings.TrimSpace(token) == "" {
			return "", fmt.Errorf("there is no token in %s", from)
		}
	}
	if token = strings.TrimSpace(token); strings.ContainsFunc(token, unicode.IsSpace) {
		return "", fmt.Errorf("%s holds something else than a token: there is space in it", from)
	}
	return token, nil
}

// withoutToken is err without the token: the API's words, or a proxy's, can
// have it in them.
func withoutToken(err error, token string) error {
	if err != nil && token != "" {
		if s := err.Error(); strings.Contains(s, token) {
			return errors.New(strings.ReplaceAll(s, token, "[your token]"))
		}
	}
	return err
}

var errDataUsage = errors.New("missing or wrong arguments")

// dataAPICommands are the commands that ask the Data API.
var dataAPICommands = []string{"get", "list", "watch", "set", "update", "delete", "load"}

// dataFlagsOf has the flags that aren't for every command.
var dataFlagsOf = []struct {
	flag     string
	commands []string
}{
	{"where", []string{"list", "watch"}}, {"order-by", []string{"list", "watch"}}, {"limit", []string{"list", "watch"}},
	{"document", []string{"set"}}, {"type", []string{"set", "update"}},
	{"file", []string{"set", "update"}}, {"if-version", []string{"set", "update", "delete"}},
	{"url", dataAPICommands}, {"token-file", dataAPICommands}, {"refresh-token-file", dataAPICommands}, {"auth-url", dataAPICommands},
	{"only-new", []string{"load"}}, {"from-line", []string{"load"}}, {"dry-run", []string{"load"}},
	{"json", []string{"get", "list", "watch", "set", "update", "delete", "history"}},
	{"nats", []string{"history"}}, {"project", []string{"history"}}, {"env", []string{"history"}}, {"database", []string{"history"}},
	{"shards", []string{"load", "history"}}, {"version", []string{"history"}},
}

// dataArgs refuses a command with arguments or flags that it doesn't take.
func dataArgs(pos []string, given map[string]bool) error {
	if len(pos) < 2 {
		return errDataUsage
	}
	command, args := pos[0], len(pos)-1
	switch command {
	case "set", "update":
		switch {
		case given["document"] && command != "set": // it doesn't take that: see below
		case given["document"] && (given["file"] || args > 1):
			return errors.New("set takes what it writes either after the path, from -file or from -document")
		case given["document"]:
		case given["file"] && args > 1:
			return fmt.Errorf("%s takes the fields either after the path or from -file", command)
		case !given["file"] && args == 1 && command == "set":
			return errors.New("set needs the fields too: '{\"title\": \"Hello\"}' after the path, or -file FILE. Or a whole document, with -document FILE")
		case !given["file"] && args == 1:
			return fmt.Errorf("%s needs the fields too: '{\"title\": \"Hello\"}' after the path, or -file FILE", command)
		case args > 2:
			return fmt.Errorf("%s takes a path and one JSON object. A shell needs that in single quotes: '{\"title\": \"Hello\"}'", command)
		}
	case "get", "list", "watch", "delete", "load", "history":
		if args > 1 {
			return errDataUsage
		}
	default:
		return errDataUsage
	}
	for _, f := range dataFlagsOf {
		if given[f.flag] && !slices.Contains(f.commands, command) {
			return fmt.Errorf("-%s is for %s, and %s doesn't take it", f.flag, strings.Join(f.commands, ", "), command)
		}
	}
	switch {
	case given["refresh-token-file"] && given["token-file"]:
		return errors.New("-refresh-token-file and -token-file don't go together: give one of them")
	case given["auth-url"] && !given["refresh-token-file"]:
		return errors.New("-auth-url goes with -refresh-token-file only")
	}
	return nil
}

// dataQuery is the body of POST /v1/query. The values of its filters go to the
// API as they were typed.
type dataQuery struct {
	Collection string        `json:"collection"`
	Where      []dataFilter  `json:"where,omitempty"`
	OrderBy    []query.Order `json:"orderBy,omitempty"`
	Limit      int           `json:"limit"`
	StartAfter string        `json:"startAfter,omitempty"`
	MinVersion uint64        `json:"minVersion,omitempty"`
}

type dataFilter struct {
	Field string          `json:"field"`
	Op    string          `json:"op"`
	Value json.RawMessage `json:"value"`
}

// dataField splits what begins with a field path after it. A space ends the
// path, unless it is in backticks, where a backslash goes with what follows it.
func dataField(s string) (field, rest string) {
	s = strings.TrimSpace(s)
	quoted := false
	for i := 0; i < len(s); i++ {
		switch {
		case quoted && s[i] == '\\':
			i++
		case s[i] == '`':
			quoted = !quoted
		case s[i] == ' ' && !quoted:
			return s[:i], strings.TrimSpace(s[i:])
		}
	}
	return s, ""
}

// dataWhere reads a filter, 'FIELD OP VALUE'.
func dataWhere(s string) (dataFilter, error) {
	field, rest := dataField(s)
	op, value, _ := strings.Cut(rest, " ")
	f := dataFilter{Field: field, Op: op, Value: json.RawMessage(strings.TrimSpace(value))}
	switch {
	case len(f.Value) == 0:
		return f, errors.New("want a field, an operator and a value, with spaces between them, as in 'published == true'")
	case !json.Valid(f.Value):
		return f, fmt.Errorf("the value %s isn't JSON. Text is in double quotes, as in 'title == \"Jazz night\"'", f.Value)
	}
	return f, nil
}

// check refuses what the API would refuse, without asking it.
func (q dataQuery) check() error {
	whole := query.Query{Collection: q.Collection, OrderBy: q.OrderBy}
	for _, f := range q.Where {
		var v any
		if err := json.Unmarshal(f.Value, &v); err != nil {
			return fmt.Errorf("the value %s: %w", f.Value, err)
		}
		whole.Where = append(whole.Where, query.Filter{Field: f.Field, Op: f.Op, Value: v})
	}
	_, err := whole.Normalize()
	return err
}

// dataClient asks a Data API.
type dataClient struct {
	base   *url.URL
	token  string
	signIn *dataSignIn // where the token comes from, if it isn't there from the start
	http   *http.Client
}

// dataRefused is an answer other than 200, with the API's own words if it has any.
type dataRefused struct {
	status  int
	words   string
	path    string // of the document that it is about, if the API says so
	version string // that the document is at, if the API says so
}

func (e *dataRefused) Error() string {
	s := strings.TrimSpace(fmt.Sprintf("the API answered %d %s", e.status, http.StatusText(e.status)))
	if e.words != "" {
		s += ": " + e.words
	}
	return s
}

// dataNotAsked is why the Data API wasn't asked at all.
type dataNotAsked struct{ error }

func (e dataNotAsked) Unwrap() error { return e.error }

// dataAsk is a request to the Data API.
type dataAsk struct {
	method    string
	path      []string // its segments, escaped
	strong    bool     // for a read: wait for every write until now
	ifVersion string   // for a write: only if the document is at this version
	body      []byte
}

// ask sends one request and returns what a 200 has in it.
func (c dataClient) ask(ctx context.Context, a dataAsk) ([]byte, error) {
	if c.signIn != nil {
		t, err := c.signIn.token(ctx)
		if err != nil {
			return nil, dataNotAsked{err}
		}
		c.token = t.text
	}
	to := c.base.JoinPath(a.path...)
	if a.strong {
		q := to.Query()
		q.Set("consistency", "strong")
		to.RawQuery = q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, a.method, to.String(), nil)
	if err != nil {
		return nil, err
	}
	if a.body != nil {
		req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(a.body)), int64(len(a.body))
		req.Header.Set("Content-Type", "application/json")
	}
	if a.ifVersion != "" {
		req.Header.Set("If-Match", a.ifVersion)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, c.unreachable(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, refusal(res)
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, fmt.Errorf("the answer of the Data API at %s broke off: %w", c.base.Redacted(), err)
	}
	return b, nil
}

// unreachable is the error for a request that got no answer.
func (c dataClient) unreachable(err error) error {
	if e := (*url.Error)(nil); errors.As(err, &e) {
		err = e.Err // without the request's whole address
	}
	return fmt.Errorf("can't reach the Data API at %s: %w", c.base.Redacted(), err)
}

// refusal is the error for an answer other than 200.
func refusal(res *http.Response) *dataRefused {
	var said struct {
		Error   string `json:"error"`
		Path    any    `json:"path"`
		Version any    `json:"version"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	_ = dataDecode(b, &said)
	if to := res.Header.Get("Location"); said.Error == "" && to != "" {
		said.Error = "it points to " + to
	}
	path, _ := said.Path.(string)
	return &dataRefused{status: res.StatusCode, words: said.Error, path: path, version: dataVersion(said.Version)}
}

// notRead says what a refusal means for what was asked for.
func notRead(err error, what string) error {
	if refused := (*dataRefused)(nil); errors.As(err, &refused) && refused.status == http.StatusForbidden {
		return fmt.Errorf("you may not read %s: %w", what, err)
	}
	return err
}

// dataPath reads the path of a document, and returns it as people write it and
// where the API has the document.
func dataPath(s string) (path string, at []string, err error) {
	path, segs, ok := documentPath(s)
	if !ok {
		return "", nil, fmt.Errorf("%q isn't the path of a document", path)
	}
	if len(segs)%2 != 0 {
		return "", nil, fmt.Errorf("%s is a collection, not a document. To see its documents: flyerbase data list %[1]s", onOneLine(path))
	}
	at = []string{"v1", "documents"}
	for _, s := range segs {
		at = append(at, url.PathEscape(s))
	}
	return path, at, nil
}

// documentPath is a path as people write it, and its segments. It is one of a
// document if their number is even.
func documentPath(s string) (path string, segs []string, ok bool) {
	path = strings.Trim(s, "/")
	segs = strings.Split(path, "/")
	return path, segs, !slices.ContainsFunc(segs, func(s string) bool { return s == "" || s == "." || s == ".." })
}

func (c dataClient) get(ctx context.Context, w io.Writer, path string, whole bool) error {
	path, at, err := dataPath(path)
	if err != nil {
		return err
	}
	b, err := c.ask(ctx, dataAsk{method: http.MethodGet, path: at})
	if refused := (*dataRefused)(nil); errors.As(err, &refused) && refused.status == http.StatusNotFound {
		return fmt.Errorf("%s does not exist: %w", path, err)
	}
	if err != nil {
		return notRead(err, path)
	}
	var d dataDoc
	if err := dataDecode(b, &d); err != nil || !d.valid() {
		return fmt.Errorf("the answer from %s isn't a document. Is that the Data API's address?", c.base.Redacted())
	}
	if whole {
		return dataPrint(w, d, "")
	}
	return dataPrint(w, d["data"], "  ")
}

// list prints a collection's documents page by page, and returns the rules
// that the API left out of them.
func (c dataClient) list(ctx context.Context, w io.Writer, q dataQuery, limit int, whole bool) (omitted []string, err error) {
	q.Collection = strings.Trim(q.Collection, "/")
	if strings.Count(q.Collection, "/")%2 != 0 {
		return nil, fmt.Errorf("%s is a document, not a collection. To see it: flyerbase data get %[1]s", q.Collection)
	}
	if err := q.check(); err != nil {
		return nil, err
	}
	for printed := 0; ; {
		// The rules can cap how many documents somebody lists at once, so a
		// page is no larger than the API's own.
		q.Limit = query.DefaultLimit
		if limit > 0 {
			q.Limit = min(q.Limit, limit-printed)
		}
		body, err := json.Marshal(q)
		if err != nil {
			return nil, err
		}
		b, err := c.ask(ctx, dataAsk{method: http.MethodPost, path: []string{"v1", "query"}, body: body})
		if err != nil {
			return nil, notRead(err, q.Collection)
		}
		var page struct {
			Documents    []dataDoc `json:"documents"`
			ReadAt       uint64    `json:"readAt"`
			NextCursor   string    `json:"nextCursor"`
			OmittedRules []string  `json:"omittedRules"`
		}
		if err := dataDecode(b, &page); err != nil || page.Documents == nil || slices.ContainsFunc(page.Documents, func(d dataDoc) bool { return !d.valid() }) {
			return nil, fmt.Errorf("the answer from %s isn't a list of documents. Is that the Data API's address?", c.base.Redacted())
		}
		if limit > 0 { // no more than that, whatever the answer has
			page.Documents = page.Documents[:min(len(page.Documents), limit-printed)]
		}
		var out bytes.Buffer
		for _, d := range page.Documents {
			if whole {
				err = dataPrint(&out, d, "")
			} else {
				_, _ = out.WriteString(onOneLine(d["path"].(string)) + "\t")
				err = dataPrint(&out, d["data"], "")
			}
			if err != nil {
				return nil, err
			}
		}
		if _, err := w.Write(out.Bytes()); err != nil {
			return nil, err
		}
		printed += len(page.Documents)
		// A page that the rules thinned out isn't the last one. The next can
		// come from another replica, which has to be as far as this one was.
		if page.NextCursor == "" || limit > 0 && printed >= limit {
			return page.OmittedRules, nil
		}
		q.StartAfter, q.MinVersion = page.NextCursor, max(q.MinVersion, page.ReadAt)
	}
}

// dataDoc is a document with all that the API says of it.
type dataDoc map[string]any

func (d dataDoc) valid() bool {
	path, _ := d["path"].(string)
	_, fields := d["data"].(map[string]any)
	return path != "" && fields
}

// dataDecode reads an answer and leaves its numbers as they are written: as a
// float64, one of 17 digits would come out as another.
func dataDecode(b []byte, v any) error {
	if !json.Valid(b) {
		return errors.New("not JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return dec.Decode(v)
}

// dataPrint prints v as JSON for people: < and & stay as they are.
func dataPrint(w io.Writer, v any, indent string) error {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return err
	}
	// The line breaks are the ones between fields: in a text they are escaped by now.
	_, err := io.WriteString(w, spelled(b.String(), "\n"))
	return err
}

// onOneLine is a path without the characters that spelled escapes. An id can have a
// line break in it, and every document has a line of its own.
func onOneLine(path string) string { return spelled(path, "") }

// spelled escapes what a terminal would act on and nobody would see, but for the
// characters in keep, as JSON does: control characters and the marks that turn the
// direction of a text around. Whoever may write a document could change with those
// what someone else sees of it.
func spelled(text, keep string) string {
	var b strings.Builder
	for _, r := range text {
		if (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) && !strings.ContainsRune(keep, r) {
			_, _ = fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			_, _ = b.WriteRune(r)
		}
	}
	return b.String()
}
