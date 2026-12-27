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

	"github.com/ns-consult/flyerbase/internal/query"
)

const dataUsage = `usage: flyerbase data get [flags] <path>
       flyerbase data list [flags] <collection>
       flyerbase data watch [flags] <collection or path>

  get    print a document's fields as JSON, such as those of posts/p1
  list   print a collection's documents, one per line: the document's path, a
         tab and its fields as JSON
  watch  print what is there, one per line, and then a line for each change as
         it happens, until Ctrl-C: added, changed or removed, a tab, the path,
         a tab and the fields. It connects again by itself

They ask the Data API as whoever the token belongs to, so they print what the
rules let that caller see (docs/data-api.md#from-a-terminal). They only read.

flags:
  -url URL          the Data API (default $FLYERBASE_DATA_URL, else
                    http://localhost:8080)
  -token-file FILE  the file with your token (default: the token in
                    $FLYERBASE_TOKEN; without one you aren't signed in)
  -json             print each document as the API gives it: path, data,
                    version, times and types. With watch, "type" is what
                    happened to it

flags of list, and of watch with a collection:
  -where 'FIELD OP VALUE'       only the documents that match, such as
                                'published == true' or 'tags in ["a", "b"]'.
                                VALUE is JSON. Give it again for another
                                filter: all have to match
  -order-by 'FIELD [asc|desc]'  sort by a field. Give it again to sort by
                                another one after it
  -limit N                      only the first N documents (watch: at most 1000,
                                which it also follows without this flag)`

// dataCmd runs the data CLI: it reads over the Data API, so what it prints is
// what the rules let the token's owner see.
func dataCmd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("data", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, dataUsage) }
	addr := fs.String("url", envOr("FLYERBASE_DATA_URL", "http://localhost:8080"), "")
	tokenFile := fs.String("token-file", "", "")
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
	if len(pos) != 2 || pos[0] != "get" && pos[0] != "list" && pos[0] != "watch" {
		fs.Usage()
		return errors.New("missing or wrong arguments")
	}
	var wrong error
	fromFile := false
	fs.Visit(func(f *flag.Flag) {
		fromFile = fromFile || f.Name == "token-file"
		if pos[0] == "get" && slices.Contains([]string{"where", "order-by", "limit"}, f.Name) {
			wrong = fmt.Errorf("get prints one document, and -%s is for list", f.Name)
		}
	})
	if wrong != nil {
		return wrong
	}
	base, err := url.Parse(*addr)
	if err != nil || base.Scheme != "http" && base.Scheme != "https" || base.Host == "" {
		return fmt.Errorf("the Data API's address %q isn't one like http://localhost:8080", *addr)
	}
	token := os.Getenv("FLYERBASE_TOKEN")
	if fromFile {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			return fmt.Errorf("no token: %w", err)
		}
		if token = string(b); strings.TrimSpace(token) == "" {
			return fmt.Errorf("there is no token in %s", *tokenFile)
		}
	}
	if token = strings.TrimSpace(token); strings.ContainsFunc(token, unicode.IsSpace) {
		from := "$FLYERBASE_TOKEN"
		if fromFile {
			from = *tokenFile
		}
		return fmt.Errorf("%s holds something else than a token: there is space in it", from)
	}

	c := dataClient{base: base, token: token, http: &http.Client{
		Timeout: time.Minute,
		// The token is for the address that it was given for, not for where
		// that one points to.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if pos[0] == "watch" {
		q.Limit = limit
		return c.watch(stdout, stderr, pos[1], q, *tokenFile, *asJSON)
	}
	if pos[0] == "get" {
		err = c.get(context.Background(), stdout, pos[1], *asJSON)
	} else {
		q.Collection = pos[1]
		var omitted []string
		if omitted, err = c.list(context.Background(), stdout, q, limit, *asJSON); err == nil && len(omitted) > 0 {
			_, _ = fmt.Fprintln(stderr, "flyerbase data: documents may be missing. These rules allow you to read them, but can't be turned into a filter for a list:", strings.Join(omitted, ", "))
		}
	}
	if err != nil && token != "" {
		// The API's words, or a proxy's, can have the token in them.
		if s := err.Error(); strings.Contains(s, token) {
			return errors.New(strings.ReplaceAll(s, token, "[your token]"))
		}
	}
	return err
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

// dataClient asks a Data API, and only reads.
type dataClient struct {
	base  *url.URL
	token string
	http  *http.Client
}

// dataRefused is an answer other than 200, with the API's own words if it has any.
type dataRefused struct {
	status int
	words  string
}

func (e *dataRefused) Error() string {
	s := strings.TrimSpace(fmt.Sprintf("the API answered %d %s", e.status, http.StatusText(e.status)))
	if e.words != "" {
		s += ": " + e.words
	}
	return s
}

// ask sends one request and returns what a 200 has in it.
func (c dataClient) ask(ctx context.Context, method string, body io.Reader, path ...string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base.JoinPath(path...).String(), body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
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
		Error string `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	_ = json.Unmarshal(b, &said)
	if to := res.Header.Get("Location"); said.Error == "" && to != "" {
		said.Error = "it points to " + to
	}
	return &dataRefused{status: res.StatusCode, words: said.Error}
}

// notRead says what a refusal means for what was asked for.
func notRead(err error, what string) error {
	if refused := (*dataRefused)(nil); errors.As(err, &refused) && refused.status == http.StatusForbidden {
		return fmt.Errorf("you may not read %s: %w", what, err)
	}
	return err
}

func (c dataClient) get(ctx context.Context, w io.Writer, path string, whole bool) error {
	path = strings.Trim(path, "/")
	segs := strings.Split(path, "/")
	if slices.ContainsFunc(segs, func(s string) bool { return s == "" || s == "." || s == ".." }) {
		return fmt.Errorf("%q isn't the path of a document", path)
	}
	if len(segs)%2 != 0 {
		return fmt.Errorf("%s is a collection, not a document. To see its documents: flyerbase data list %[1]s", path)
	}
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	b, err := c.ask(ctx, http.MethodGet, nil, append([]string{"v1", "documents"}, segs...)...)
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
		b, err := c.ask(ctx, http.MethodPost, bytes.NewReader(body), "v1", "query")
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
