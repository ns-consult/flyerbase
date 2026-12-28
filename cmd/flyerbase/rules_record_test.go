package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests of the roadmap's item record-what-firestore-decides: flyerbase rules record. The
// checker has no Firestore emulator, so recordEmulator stands in for its REST API. Its answers
// were taken from the real one (1.20.4).

// recordAsk is a question that reached the emulator past the owner: who asks what, and which
// documents were there then. Values are as recordValue writes them.
type recordAsk struct {
	who    map[string]any // the token's claims, nil for a guest
	get    string
	writes []recordWrite
	docs   map[string]map[string]any
}

type recordWrite struct {
	kind, path string // create, set, update or delete
	data       map[string]any
}

type recordProject struct {
	rules string
	docs  map[string]map[string]any
}

type recordEmulator struct {
	t   *testing.T
	url string // host:port
	// allow is what the rules say. It sees each document as it is and as it will be.
	allow func(who map[string]any, op, path string, old, next map[string]any) bool
	// before, if it is set, may answer in place of the emulator.
	before func(w http.ResponseWriter, r *http.Request, asks int) bool

	mu       sync.Mutex
	projects map[string]*recordProject
	requests int
	puts     int // how often it got rules
	asks     []recordAsk
	bad      []string // rules files that it doesn't take
}

func newRecordEmulator(t *testing.T) *recordEmulator {
	t.Helper()
	e := &recordEmulator{t: t, allow: recordRules}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	e.url = strings.TrimPrefix(srv.URL, "http://")
	e.projects = map[string]*recordProject{
		"demo-app": {rules: "theirs", docs: map[string]map[string]any{"posts/p1": {"owner": "s:somebody"}}},
		"acme":     {rules: "theirs", docs: map[string]map[string]any{"posts/p1": {"owner": "s:somebody"}}},
	}
	return e
}

func recordFail(w http.ResponseWriter, code int, status, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg, "status": status}})
}

func (e *recordEmulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.requests++
	asks := len(e.asks)
	e.mu.Unlock()
	if e.before != nil && e.before(w, r, asks) {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var parts []string
	for _, s := range strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/") {
		p, err := url.PathUnescape(s)
		if err != nil {
			recordFail(w, 400, "INVALID_ARGUMENT", err.Error())
			return
		}
		parts = append(parts, p)
	}
	path := strings.Join(parts, "/")
	unknown := func() {
		e.t.Errorf("the emulator got %s %s, which isn't one of the requests that the item needs", r.Method, r.URL)
		recordFail(w, 404, "NOT_FOUND", "no such method")
	}
	if name, ok := strings.CutPrefix(path, "emulator/v1/projects/"); ok && r.Method == http.MethodPut && strings.HasSuffix(name, ":securityRules") {
		e.putRules(w, r, strings.TrimSuffix(name, ":securityRules"))
		return
	}
	if name, ok := strings.CutPrefix(path, "emulator/v1/projects/"); ok && r.Method == http.MethodDelete && strings.HasSuffix(name, "/databases/(default)/documents") {
		if p := e.project(strings.TrimSuffix(name, "/databases/(default)/documents")); p != nil {
			p.docs = map[string]map[string]any{}
		}
		_, _ = io.WriteString(w, "{\n}\n")
		return
	}
	if len(parts) < 6 || parts[0] != "v1" || parts[1] != "projects" || parts[3] != "databases" || parts[4] != "(default)" {
		unknown()
		return
	}
	p := e.project(parts[2])
	if p == nil {
		recordFail(w, 403, "PERMISSION_DENIED", "not yours")
		return
	}
	who, owner, ok := e.token(r)
	if !ok {
		recordFail(w, 401, "UNAUTHENTICATED", "not a token")
		return
	}
	switch {
	case r.Method == http.MethodPost && len(parts) == 6 && parts[5] == "documents:commit":
		e.commit(w, r, parts[2], p, who, owner)
	case r.Method == http.MethodGet && len(parts) > 6 && parts[5] == "documents" && len(parts)%2 == 0:
		doc := strings.Join(parts[6:], "/")
		old := p.docs[doc]
		if !owner {
			e.asks = append(e.asks, recordAsk{who: who, get: doc, docs: recordCopy(p.docs)})
			if !e.allow(who, "get", doc, old, nil) {
				recordFail(w, 403, "PERMISSION_DENIED", "\nfalse for 'get' @ L4")
				return
			}
		}
		if old == nil {
			recordFail(w, 404, "NOT_FOUND", "Document ("+strings.Join(parts[1:], "/")+") not found.")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": strings.Join(parts[1:], "/"), "createTime": "2026-12-28T15:10:43.092660Z", "updateTime": "2026-12-28T15:10:43.092660Z"})
	default:
		unknown()
	}
}

// project is the project of that name, if the command may use it.
func (e *recordEmulator) project(name string) *recordProject {
	p := e.projects[name]
	if !strings.HasPrefix(name, "demo-") || name == "demo-" || (p != nil && p.rules == "theirs") {
		e.t.Errorf("the command uses the project %q, which isn't its own", name)
		return nil
	}
	if p == nil {
		p = &recordProject{docs: map[string]map[string]any{}}
		e.projects[name] = p
	}
	return p
}

func (e *recordEmulator) putRules(w http.ResponseWriter, r *http.Request, name string) {
	var body struct {
		Rules struct {
			Files []struct{ Name, Content string }
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Rules.Files) != 1 {
		recordFail(w, 400, "INVALID_ARGUMENT", "want one rules file")
		return
	}
	p, content := e.project(name), body.Rules.Files[0].Content
	if p == nil {
		recordFail(w, 403, "PERMISSION_DENIED", "not yours")
		return
	}
	if slices.Contains(e.bad, content) {
		recordFail(w, 400, "INVALID_ARGUMENT", "Error compiling rules:\nL2:29 Unexpected ';'.")
		return
	}
	p.rules = content
	e.puts++
	_, _ = io.WriteString(w, "{\n}\n")
}

// token reads who asks as the emulator does: the uid is the token's sub.
func (e *recordEmulator) token(r *http.Request) (who map[string]any, owner, ok bool) {
	h := r.Header.Values("Authorization")
	if len(h) == 0 {
		return nil, false, true
	}
	if h[0] == "Bearer owner" {
		return nil, true, true
	}
	parts := strings.Split(strings.TrimPrefix(h[0], "Bearer "), ".")
	if len(h) != 1 || !strings.HasPrefix(h[0], "Bearer ") || len(parts) != 3 || parts[2] != "" {
		e.t.Errorf("Authorization is %q, want an unsigned token", h)
		return nil, false, false
	}
	var head map[string]any
	for i, into := range []*map[string]any{&head, &who} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if err != nil || d.Decode(into) != nil {
			e.t.Errorf("part %d of the token %q isn't JSON in base64url without padding", i, h[0])
			return nil, false, false
		}
	}
	if head["alg"] != "none" || who["sub"] == nil || who["sub"] != who["user_id"] {
		e.t.Errorf("the token has the header %v and the claims %v", head, who)
		return nil, false, false
	}
	return who, false, true
}

func (e *recordEmulator) commit(w http.ResponseWriter, r *http.Request, project string, p *recordProject, who map[string]any, owner bool) {
	var body struct {
		Writes []struct {
			Update *struct {
				Name   string
				Fields map[string]map[string]any
			}
			Delete          string
			UpdateMask      *struct{ FieldPaths []string }
			CurrentDocument *struct{ Exists *bool }
		}
	}
	d := json.NewDecoder(r.Body)
	d.UseNumber()
	d.DisallowUnknownFields()
	if err := d.Decode(&body); err != nil {
		recordFail(w, 400, "INVALID_ARGUMENT", "Invalid JSON payload received: "+err.Error())
		return
	}
	next, ask := recordCopy(p.docs), recordAsk{who: who, docs: recordCopy(p.docs)}
	allowed, code, msg := true, 0, ""
	for _, wr := range body.Writes {
		name, kind := wr.Delete, "delete"
		var data map[string]any
		if wr.Update != nil {
			name, kind, data = wr.Update.Name, "set", map[string]any{}
			for k, v := range wr.Update.Fields {
				s, err := recordTyped(v, false)
				if err != nil {
					recordFail(w, 400, "INVALID_ARGUMENT", err.Error())
					return
				}
				data[k] = s
			}
		}
		path, ok := strings.CutPrefix(name, "projects/"+project+"/databases/(default)/documents/")
		if !ok || strings.Count(path, "/")%2 != 1 || (wr.Update != nil) == (wr.Delete != "") {
			recordFail(w, 400, "INVALID_ARGUMENT", "not a write: "+name)
			return
		}
		old, exists := next[path]
		if c := wr.CurrentDocument; c != nil && c.Exists != nil && kind != "delete" {
			kind = map[bool]string{true: "update", false: "create"}[*c.Exists]
			switch {
			case *c.Exists && !exists:
				code, msg = 404, "no entity to update: "+path
			case !*c.Exists && exists:
				code, msg = 409, "entity already exists: "+path
			}
		}
		ask.writes = append(ask.writes, recordWrite{kind, path, data})
		after := data
		if m := wr.UpdateMask; m != nil && kind != "delete" {
			after = map[string]any{}
			for k, v := range old {
				after[k] = v
			}
			var fields []string
			for _, f := range m.FieldPaths {
				k, err := recordFieldName(f)
				if err != nil {
					recordFail(w, 400, "INVALID_ARGUMENT", err.Error())
					return
				}
				fields = append(fields, k)
				if v, ok := data[k]; ok {
					after[k] = v
				} else {
					delete(after, k)
				}
			}
			slices.Sort(fields)
			if !owner && !slices.Equal(fields, recordKeys(data)) {
				e.t.Errorf("the update of %s has the mask %q for the fields %q", path, m.FieldPaths, recordKeys(data))
			}
		} else if kind == "update" && !owner {
			e.t.Errorf("the update of %s has no mask, so it would replace the document", path)
		}
		op := "update"
		if !exists {
			op = "create"
		}
		if kind == "delete" {
			op, after = "delete", nil
			delete(next, path)
		} else {
			next[path] = after
		}
		allowed = allowed && (owner || e.allow(who, op, path, old, after))
	}
	if !owner {
		e.asks = append(e.asks, ask)
	}
	switch {
	case !allowed: // the rules come before everything else
		recordFail(w, 403, "PERMISSION_DENIED", "\nfalse for 'update' @ L4")
	case code == 404:
		recordFail(w, code, "NOT_FOUND", msg)
	case code == 409:
		recordFail(w, code, "ALREADY_EXISTS", msg)
	default:
		p.docs = next
		_, _ = io.WriteString(w, `{"writeResults": [{"updateTime": "2026-12-28T15:10:43.092660Z"}], "commitTime": "2026-12-28T15:10:43.092660Z"}`)
	}
}

func recordCopy(docs map[string]map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for p, d := range docs {
		out[p] = d // a document is replaced, never changed
	}
	return out
}

func recordKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

var recordSimpleField = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// recordFieldName is the one field that a path of a mask names.
func recordFieldName(path string) (string, error) {
	if recordSimpleField.MatchString(path) {
		return path, nil
	}
	if len(path) < 3 || path[0] != '`' || path[len(path)-1] != '`' {
		return "", fmt.Errorf("Invalid field path %q", path) //nolint:staticcheck // the emulator's words
	}
	var b strings.Builder
	for in := path[1 : len(path)-1]; in != ""; in = in[1:] {
		if in[0] == '`' {
			return "", fmt.Errorf("Invalid field path %q", path) //nolint:staticcheck // the emulator's words
		}
		if in[0] == '\\' && len(in) > 1 {
			in = in[1:]
		}
		b.WriteByte(in[0])
	}
	return b.String(), nil
}

// recordTyped turns a value of the REST API into plain data that shows its type: "s:a", "i:1",
// "d:1.5", true, nil, a list or a map.
func recordTyped(v map[string]any, inList bool) (any, error) {
	if len(v) != 1 {
		return nil, fmt.Errorf("a value has one type, not %v", v)
	}
	for kind, x := range v {
		switch kind {
		case "nullValue":
			return nil, nil
		case "booleanValue":
			if b, ok := x.(bool); ok {
				return b, nil
			}
		case "stringValue":
			if s, ok := x.(string); ok {
				return "s:" + s, nil
			}
		case "integerValue":
			if n, err := strconv.ParseInt(fmt.Sprint(x), 10, 64); err == nil {
				return fmt.Sprintf("i:%d", n), nil
			}
		case "doubleValue":
			if f, err := strconv.ParseFloat(fmt.Sprint(x), 64); err == nil {
				return fmt.Sprintf("d:%v", f), nil
			}
		case "arrayValue":
			if inList {
				return nil, fmt.Errorf("Nested arrays are not allowed") //nolint:staticcheck // the emulator's words
			}
			out := []any{}
			m, _ := x.(map[string]any)
			list, _ := m["values"].([]any)
			for _, e := range list {
				m, _ := e.(map[string]any)
				t, err := recordTyped(m, true)
				if err != nil {
					return nil, err
				}
				out = append(out, t)
			}
			return out, nil
		case "mapValue":
			out := map[string]any{}
			m, _ := x.(map[string]any)
			fields, _ := m["fields"].(map[string]any)
			for k, e := range fields {
				m, _ := e.(map[string]any)
				t, err := recordTyped(m, false)
				if err != nil {
					return nil, err
				}
				out[k] = t
			}
			return out, nil
		}
	}
	return nil, fmt.Errorf("not a value: %v", v)
}

// recordPlain is what recordTyped makes of a value that a case has.
func recordPlain(v any) any {
	switch x := v.(type) {
	case string:
		return "s:" + x
	case json.Number:
		if n, err := strconv.ParseInt(x.String(), 10, 64); err == nil {
			return fmt.Sprintf("i:%d", n)
		}
		f, _ := x.Float64()
		return fmt.Sprintf("d:%v", f)
	case []any:
		out := []any{}
		for _, e := range x {
			out = append(out, recordPlain(e))
		}
		return out
	case map[string]any:
		return recordPlainDoc(x)
	}
	return v
}

func recordPlainDoc(d map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range d {
		out[k] = recordPlain(v)
	}
	return out
}

// recordRules are the rules that the stand-in knows: posts belong to their owner, teams to who
// has the claim, and open is open.
func recordRules(who map[string]any, op, path string, old, next map[string]any) bool {
	uid := "s:" + fmt.Sprint(who["sub"])
	switch strings.Split(path, "/")[0] {
	case "open":
		return true
	case "posts":
		switch op {
		case "get":
			return old != nil && (old["public"] == true || who != nil && old["owner"] == uid)
		case "create":
			return who != nil && next["owner"] == uid
		case "update":
			return who != nil && old["owner"] == uid && next["owner"] == uid
		}
		return who != nil && old != nil && old["owner"] == uid
	case "teams":
		teams, _ := who["teams"].([]any)
		return who["level"] == json.Number("7") && slices.Contains(teams, any(strings.Split(path, "/")[1]))
	}
	return false
}

// recordFiles writes the cases and a rules file, and names where the answers go.
func recordFiles(t *testing.T, cases, rules string) (casesFile, out, rulesFile string) {
	t.Helper()
	dir := t.TempDir()
	casesFile, rulesFile = filepath.Join(dir, "cases.jsonl"), filepath.Join(dir, "firestore.rules")
	for f, s := range map[string]string{casesFile: cases, rulesFile: rules} {
		if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return casesFile, filepath.Join(t.TempDir(), "answers.jsonl"), rulesFile
}

func recordRun(t *testing.T, args ...string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		done <- rulesCmd(append([]string{"record"}, args...), &stdout, &stderr)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatalf("flyerbase rules record %q doesn't end", args)
		return nil
	}
}

type recordLine struct {
	id      string
	allowed bool
	err     string
	at      time.Time
}

// recordRead reads the answers, and checks that a line has nothing but what it may have.
func recordRead(t *testing.T, file string) []recordLine {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		t.Errorf("the last line has no end")
	}
	var out []recordLine
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		l := recordLine{}
		l.id, _ = m["id"].(string)
		switch keys := strings.Join(recordKeys(m), " "); keys {
		case "allowed at id":
			var ok bool
			if l.allowed, ok = m["allowed"].(bool); !ok {
				t.Errorf("line %q: allowed isn't true or false", sc.Text())
			}
			at, _ := m["at"].(string)
			if l.at, err = time.Parse(time.RFC3339, at); err != nil {
				t.Errorf("line %q: %v", sc.Text(), err)
			}
		case "error id":
			if l.err, _ = m["error"].(string); l.err == "" {
				t.Errorf("line %q: the error says nothing", sc.Text())
			}
		default:
			t.Errorf("line %q has %s, want id, allowed and at, or id and error", sc.Text(), keys)
		}
		out = append(out, l)
	}
	return out
}

// recordAnswers writes answers as "id yes", "id no" and "id error", one per line.
func recordAnswers(lines []recordLine) string {
	var b strings.Builder
	for _, l := range lines {
		a := "no"
		if l.err != "" {
			a = "error"
		} else if l.allowed {
			a = "yes"
		}
		fmt.Fprintf(&b, "%s %s\n", l.id, a)
	}
	return b.String()
}

// recordExpected reads the cases themselves: what should reach the emulator for each.
func recordExpected(t *testing.T, cases string) []recordAsk {
	t.Helper()
	var out []recordAsk
	for line := range strings.Lines(cases) {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var c struct {
			Auth *struct {
				UID    string
				Claims map[string]any
			}
			Documents map[string]map[string]any
			Get       string
			Writes    []map[string]any
		}
		d := json.NewDecoder(strings.NewReader(line))
		d.UseNumber()
		if err := d.Decode(&c); err != nil {
			t.Fatal(err, line)
		}
		a := recordAsk{get: c.Get, docs: map[string]map[string]any{}}
		if c.Auth != nil {
			a.who = map[string]any{}
			for k, v := range c.Auth.Claims {
				a.who[k] = v
			}
			a.who["sub"], a.who["user_id"] = c.Auth.UID, c.Auth.UID
		}
		for p, d := range c.Documents {
			a.docs[p] = recordPlainDoc(d)
		}
		for _, w := range c.Writes {
			for _, kind := range []string{"create", "set", "update", "delete"} {
				if p, ok := w[kind].(string); ok {
					wr := recordWrite{kind: kind, path: p}
					if data, ok := w["data"].(map[string]any); ok {
						wr.data = recordPlainDoc(data)
					}
					a.writes = append(a.writes, wr)
				}
			}
		}
		out = append(out, a)
	}
	return out
}

// recordCheckAsks compares what reached the emulator with the cases. A token may have more
// claims than the case names, such as when it ends.
func recordCheckAsks(t *testing.T, e *recordEmulator, cases string) {
	t.Helper()
	want := recordExpected(t, cases)
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.asks) != len(want) {
		t.Fatalf("the emulator was asked %d times past the owner, want once for each of %d cases", len(e.asks), len(want))
	}
	for i, got := range e.asks {
		w := want[i]
		if (got.who == nil) != (w.who == nil) {
			t.Errorf("question %d is asked as %v, want %v", i+1, got.who, w.who)
		}
		for k, v := range w.who {
			if !reflect.DeepEqual(got.who[k], v) {
				t.Errorf("question %d: the claim %s is %v, want %v", i+1, k, got.who[k], v)
			}
		}
		for k := range got.who {
			if _, ok := w.who[k]; !ok && !slices.Contains([]string{"iss", "aud", "iat", "exp", "auth_time", "firebase"}, k) {
				t.Errorf("question %d has the claim %s, which the case doesn't", i+1, k)
			}
		}
		if got.get != w.get || !reflect.DeepEqual(got.writes, w.writes) {
			t.Errorf("question %d is get %q, writes %v\nwant get %q, writes %v", i+1, got.get, got.writes, w.get, w.writes)
		}
		if !reflect.DeepEqual(got.docs, w.docs) {
			t.Errorf("question %d finds the documents %v\nwant %v", i+1, got.docs, w.docs)
		}
	}
}

func TestRecordFirestoreDecisions(t *testing.T) {
	e := newRecordEmulator(t)
	me, other := "u"+strconv.Itoa(rand.IntN(1e6)), "v"+strconv.Itoa(rand.IntN(1e6))
	doc := fmt.Sprintf(`"documents": {"posts/p1": {"owner": %q, "title": "a"}, "posts/p2": {"owner": %q, "public": true}}`, me, other)
	as := func(uid string) string { return fmt.Sprintf(`"auth": {"uid": %q}`, uid) }
	cases := "# what the app does\n" + strings.Join([]string{
		`{"id": "own", ` + as(me) + `, ` + doc + `, "get": "posts/p1"}`,
		`{"id": "other's", ` + as(other) + `, ` + doc + `, "get": "posts/p1"}`,
		`{"id": "guest reads", ` + doc + `, "get": "posts/p2"}`,
		`{"id": "guest is refused", ` + doc + `, "get": "posts/p1"}`,
		"",
		`{"id": "nothing there, open", "get": "open/x"}`, // the documents before are gone
		`{"id": "nothing there, closed", ` + as(me) + `, "get": "posts/p1"}`,
		`{"id": "create", ` + as(me) + `, "writes": [{"create": "posts/n", "data": {"owner": "` + me + `"}}]}`,
		`{"id": "create once more", ` + as(me) + `, "writes": [{"create": "posts/n", "data": {"owner": "` + me + `"}}]}`,
		`{"id": "create for another", ` + as(me) + `, "writes": [{"create": "posts/n", "data": {"owner": "` + other + `"}}]}`,
		`{"id": "update keeps the rest", ` + as(me) + `, ` + doc + `, "writes": [{"update": "posts/p1", "data": {"title": "b"}}], "known": "why not"}`,
		`{"id": "update the owner", ` + as(me) + `, ` + doc + `, "writes": [{"update": "posts/p1", "data": {"owner": "` + other + `"}}]}`,
		`{"id": "set takes the rest away", ` + as(me) + `, ` + doc + `, "writes": [{"set": "posts/p1", "data": {"title": "b"}}]}`,
		`{"id": "set a new one", ` + as(me) + `, ` + doc + `, "writes": [{"set": "posts/n", "data": {"owner": "` + me + `"}}]}`,
		`{"id": "set nothing", ` + as(me) + `, "writes": [{"set": "open/n", "data": {}}]}`,
		`{"id": "delete", ` + as(me) + `, ` + doc + `, "writes": [{"delete": "posts/p1"}]}`,
		`{"id": "delete another's", ` + as(me) + `, ` + doc + `, "writes": [{"delete": "posts/p2"}]}`,
		`{"id": "guest writes", "writes": [{"set": "open/a/b/c", "data": {"n": 1}}]}`,
		`{"id": "both", ` + as(me) + `, ` + doc + `, "writes": [{"delete": "posts/p1"}, {"create": "open/log", "data": {"what": "gone"}}, {"update": "open/x/y/z", "data": {"n": 1}}], "documents": {"posts/p1": {"owner": "` + me + `"}, "open/x/y/z": {"n": 0}}}`,
		`{"id": "one of three", ` + as(me) + `, ` + doc + `, "writes": [{"set": "open/a", "data": {}}, {"delete": "posts/p2"}, {"set": "open/b", "data": {}}]}`,
		`{"id": "claims", "auth": {"uid": "` + me + `", "claims": {"teams": ["blue", "red"], "level": 7, "address": {"zip": null}, "odd": "????>>>>~~~~", "od": "????>>>>~~~~", "o": "????>>>>~~~~"}}, "get": "teams/red"}`,
		`{"id": "other claims", "auth": {"uid": "` + me + `", "claims": {"teams": ["blue"], "level": 7}}, "get": "teams/red"}`,
		`{"id": "a claim can't be the uid", "auth": {"uid": "` + me + `", "claims": {"sub": "` + other + `", "user_id": "` + other + `"}}, ` + doc + `, "get": "posts/p1"}`,
	}, "\n") // the last line has no end
	// JSON takes the last of two fields with one name, so take the first documents out.
	cases = strings.Replace(cases, `"both", `+as(me)+`, `+doc+`, `, `"both", `+as(me)+`, `, 1)
	rules := "rules_version = '2';\n// é " + me + "\nservice cloud.firestore {}\n"
	file, out, rulesFile := recordFiles(t, cases, rules)
	if err := recordRun(t, "-cases", file, "-emulator", e.url, "-out", out, rulesFile); err != nil {
		t.Fatal(err)
	}
	want := `own yes
other's no
guest reads yes
guest is refused no
nothing there, open yes
nothing there, closed no
create yes
create once more yes
create for another no
update keeps the rest yes
update the owner no
set takes the rest away no
set a new one yes
set nothing yes
delete yes
delete another's no
guest writes yes
both yes
one of three no
claims yes
other claims no
a claim can't be the uid yes
`
	if got := recordAnswers(recordRead(t, out)); got != want {
		t.Errorf("the answers are\n%swant\n%s", got, want)
	}
	recordCheckAsks(t, e, cases)
	own := 0
	for name, p := range e.projects {
		if p.rules == "theirs" {
			if len(p.docs) != 1 {
				t.Errorf("the project %s has %v now", name, p.docs)
			}
			continue
		}
		if own++; p.rules != rules {
			t.Errorf("the emulator has the rules %q, want the file %q", p.rules, rules)
		}
	}
	if own != 1 || e.puts != 1 {
		t.Errorf("the command used %d projects and sent rules %d times, want 1 and once", own, e.puts)
	}
}

func TestRecordFirestoreValues(t *testing.T) {
	e := newRecordEmulator(t)
	n := rand.Int64N(1 << 40)
	doc := fmt.Sprintf(`{"n": %d, "big": 9007199254740993, "low": -9223372036854775808, "high": 9223372036854775807, "over": 9223372036854775808, "one": 1.0, "exp": 1e3, "half": -0.5,
		"zero": 0, "yes": true, "no": false, "null": null, "text": "é \"q\" \u0000😀\n", "empty": "", "list": [1, 2.5, "x", null, {"in": [3]}], "none": [], "map": {"a": {"b": %d}, "c.d": 1}, "emptymap": {},
		"a b": 1, "a.b": 2, "`+"`"+`": 3, "\\": 4, "1st": 5, "é": 6, "a`+"`"+`\\b": 7, "x-y": 8}`, n, n+1)
	doc = strings.ReplaceAll(strings.ReplaceAll(doc, "\n", " "), "\t", "")
	docs := `"documents": {"open/a": ` + doc + `, "open/a b?#%2F%é+&=": {"n": 1}, "open/a/deep:er/(x)": {}}`
	cases := `{"id": "set", ` + docs + `, "writes": [{"set": "open/new", "data": ` + doc + `}]}
{"id": "create", "writes": [{"create": "open/a b?#%2F%é+&=", "data": ` + doc + `}]}
{"id": "update", ` + docs + `, "writes": [{"update": "open/a", "data": ` + doc + `}, {"delete": "open/a b?#%2F%é+&="}]}
{"id": "get \u003c&\u003e é\n", ` + docs + `, "get": "open/a b?#%2F%é+&="}
{"id": "get deep", ` + docs + `, "get": "open/a/deep:er/(x)"}
{"id": "get nothing", "get": "open/documents:commit"}
`
	file, out, rules := recordFiles(t, cases, "service cloud.firestore {}")
	if err := recordRun(t, "-out="+out, "-cases="+file, "-emulator="+e.url, rules); err != nil {
		t.Fatal(err)
	}
	if got, want := recordAnswers(recordRead(t, out)), "set yes\ncreate yes\nupdate yes\nget <&> é\n yes\nget deep yes\nget nothing yes\n"; got != want {
		t.Errorf("the answers are\n%swant\n%s", got, want)
	}
	recordCheckAsks(t, e, cases)
}

func TestRecordFirestoreErrorsAreNoAnswer(t *testing.T) {
	e := newRecordEmulator(t)
	cases := `{"id": "update nothing", "writes": [{"update": "open/x", "data": {"n": 1}}]}
{"id": "refused, and nothing there", "writes": [{"update": "posts/x", "data": {"n": 1}}]}
{"id": "create what is there", "documents": {"open/x": {}}, "writes": [{"create": "open/x", "data": {"n": 1}}]}
{"id": "a list in a list", "writes": [{"set": "open/x", "data": {"l": [[1]]}}]}
{"id": "documents that can't be", "documents": {"open/x": {"l": [[1]]}}, "get": "open/x"}
{"id": "broken 500", "get": "open/500"}
{"id": "broken 503", "get": "open/503"}
{"id": "broken 401", "get": "open/401"}
{"id": "broken 429", "get": "open/429"}
{"id": "broken 400", "get": "open/400"}
{"id": "Broken Commit", "writes": [{"set": "open/502", "data": {"break": true}}]}
{"id": "accepted 202", "get": "open/202"}
{"id": "accepted 204", "get": "open/204"}
{"id": "accepted 201", "writes": [{"set": "open/w", "data": {"answer": 201}}]}
{"id": "accepted 204 too", "writes": [{"delete": "open/gone204"}]}
{"id": "elsewhere 302", "get": "open/302"}
{"id": "elsewhere 307", "writes": [{"set": "open/w", "data": {"answer": 307}}]}
{"id": "documents 403", "documents": {"open/y": {"put": 403}}, "get": "open/y"}
{"id": "documents 403 too", "documents": {"open/y": {"put": 403}}, "writes": [{"set": "open/y", "data": {}}]}
{"id": "documents 404", "documents": {"open/y": {"put": 404}}, "get": "open/y"}
{"id": "documents 202", "documents": {"open/y": {"put": 202}}, "get": "open/y"}
{"id": "not emptied 500", "documents": {"open/z": {}}, "get": "open/z"}
{"id": "not emptied 403", "get": "open/z"}
{"id": "not emptied 404", "get": "open/z"}
{"id": "fine after all", "documents": {"open/y": {}}, "writes": [{"update": "open/y", "data": {"n": 1}}]}
`
	// answer gives the code in place of the emulator's own answer.
	answer := func(w http.ResponseWriter, code int) bool {
		switch {
		case code == 302 || code == 307:
			w.Header().Set("Location", "http://"+e.url+"/elsewhere")
			w.WriteHeader(code)
		case code < 300 && code != 204:
			w.WriteHeader(code)
			_, _ = io.WriteString(w, "{\n}\n")
		case code == 204 || code == 503: // not every answer is JSON
			w.WriteHeader(code)
		default:
			recordFail(w, code, "BROKEN", "broken")
		}
		return true
	}
	unanswered := map[string]bool{} // the cases whose question may not be sent
	var ids []string
	for line := range strings.Lines(cases) {
		id := strings.Split(line, `"`)[3]
		ids = append(ids, id)
		unanswered[id] = strings.HasPrefix(id, "documents ") || strings.HasPrefix(id, "not emptied ")
	}
	emptied, code := 0, regexp.MustCompile(`"(answer|put)":\{"integerValue":"?(\d+)"?\}|/open/(?:gone)?(\d+)"?`)
	e.before = func(w http.ResponseWriter, r *http.Request, _ int) bool {
		if r.URL.Path == "/elsewhere" {
			_, _ = io.WriteString(w, "{\n}\n")
			return true
		}
		if r.Method == http.MethodDelete {
			emptied++
			if n, ok := strings.CutPrefix(ids[min(emptied, len(ids))-1], "not emptied "); ok {
				c, _ := strconv.Atoi(n)
				return answer(w, c)
			}
			return false
		}
		if emptied > 0 && r.Header.Get("Authorization") != "Bearer owner" && unanswered[ids[min(emptied, len(ids))-1]] {
			t.Errorf("%s: the question is asked all the same", ids[emptied-1])
		}
		in := r.URL.Path
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"break"`)) {
				recordFail(w, 502, "UNAVAILABLE", "bad gateway")
				return true
			}
			var flat bytes.Buffer
			_ = json.Compact(&flat, body)
			in = flat.String()
		}
		m := code.FindStringSubmatch(in)
		if m == nil {
			return false
		}
		c, _ := strconv.Atoi(m[2] + m[3])
		return answer(w, c)
	}
	file, out, rules := recordFiles(t, cases, "service cloud.firestore {}")
	if err := recordRun(t, "-cases", file, "-out", out, "-emulator", e.url, rules); err != nil {
		t.Fatalf("cases with an error end the command: %v", err)
	}
	want := `update nothing error
refused, and nothing there no
create what is there error
a list in a list error
documents that can't be error
broken 500 error
broken 503 error
broken 401 error
broken 429 error
broken 400 error
Broken Commit error
accepted 202 error
accepted 204 error
accepted 201 error
accepted 204 too error
elsewhere 302 error
elsewhere 307 error
documents 403 error
documents 403 too error
documents 404 error
documents 202 error
not emptied 500 error
not emptied 403 error
not emptied 404 error
fine after all yes
`
	if got := recordAnswers(recordRead(t, out)); got != want {
		t.Errorf("the answers are\n%swant\n%s", got, want)
	}
}

// recordOut is the file of the answers and what else is in its folder.
func recordOut(t *testing.T, out string) (text string, files []string) {
	t.Helper()
	list, err := os.ReadDir(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range list {
		files = append(files, f.Name())
	}
	raw, _ := os.ReadFile(out)
	return string(raw), files
}

func TestRecordFirestoreStops(t *testing.T) {
	ask := `{"id": "a", "get": "open/a"}
{"id": "b", "documents": {"open/b": {}}, "get": "open/b"}
{"id": "c", "get": "open/c"}
`
	fails := map[string]func(e *recordEmulator, cases, rules string){
		"the emulator goes away": func(e *recordEmulator, _, _ string) {
			e.before = func(w http.ResponseWriter, _ *http.Request, asks int) bool {
				if asks < 2 {
					return false
				}
				c, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = c.Close()
				}
				return true
			}
		},
		"the rules aren't taken": func(e *recordEmulator, _, rules string) {
			raw, _ := os.ReadFile(rules)
			e.bad = []string{string(raw)}
		},
	}
	for _, code := range []int{202, 204, 403, 404, 500} {
		fails[fmt.Sprintf("the rules get a %d", code)] = func(e *recordEmulator, _, _ string) {
			e.before = func(w http.ResponseWriter, r *http.Request, _ int) bool {
				if r.Method == http.MethodPut {
					w.WriteHeader(code)
				}
				return r.Method == http.MethodPut
			}
		}
	}
	for name, fail := range fails {
		for _, before := range []string{"", "from before\n"} {
			e := newRecordEmulator(t)
			file, out, rules := recordFiles(t, ask, "service cloud.firestore {;}")
			args := []string{"-cases", file, "-out", out, "-emulator", e.url, rules}
			if err := recordRun(t, args...); err != nil {
				t.Fatal(err)
			}
			if got := recordAnswers(recordRead(t, out)); got != "a yes\nb yes\nc yes\n" {
				t.Fatalf("the answers are\n%s", got)
			}
			if err := os.Remove(out); err != nil {
				t.Fatal(err)
			}
			var files []string
			if before != "" {
				files = []string{filepath.Base(out)}
				if err := os.WriteFile(out, []byte(before), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			e.mu.Lock()
			e.asks = nil
			e.mu.Unlock()
			fail(e, file, rules)
			err := recordRun(t, args...)
			if err == nil {
				t.Errorf("%s: the command succeeds", name)
				continue
			}
			if text, now := recordOut(t, out); text != before || !slices.Equal(now, files) {
				t.Errorf("%s: %q was there, and now there are %q with %q", name, before, now, text)
			}
			if name == "the rules aren't taken" && !strings.Contains(err.Error(), "L2:29 Unexpected ';'") {
				t.Errorf("%s: the error %q doesn't have the emulator's message", name, err)
			}
			if strings.HasPrefix(name, "the rules") && len(e.asks) > 0 {
				t.Errorf("%s, and it asks all the same", name)
			}
		}
	}
}

func TestRecordFirestoreRefusesOtherLines(t *testing.T) {
	good := `{"id": "good", "get": "open/a"}`
	for _, line := range []string{
		`{"id": "good", "get": "open/b"}`, // there twice, with others in between
		`{"get": "open/a"}`, `{"id": "", "get": "open/a"}`, `{"id": 7, "get": "open/a"}`,
		`{"id": "x"}`, `{"id": "x", "get": "open/a", "writes": [{"delete": "open/a"}]}`, `{"id": "x", "writes": []}`, `{"id": "x", "writes": {"delete": "open/a"}}`,
		`{"id": "x", "get": "open"}`, `{"id": "x", "get": "open/a/b"}`, `{"id": "x", "get": "/open/a"}`, `{"id": "x", "get": "open/a/"}`, `{"id": "x", "get": "open//a/b"}`, `{"id": "x", "get": ""}`,
		`{"id": "x", "writes": [{"data": {}}]}`, `{"id": "x", "writes": [{"create": "open/a", "delete": "open/a"}]}`, `{"id": "x", "writes": [{"create": "open/a"}]}`,
		`{"id": "x", "writes": [{"set": "open/a"}]}`, `{"id": "x", "writes": [{"update": "open/a"}]}`, `{"id": "x", "writes": [{"update": "open/a", "data": {}}]}`,
		`{"id": "x", "writes": [{"delete": "open/a", "data": {"n": 1}}]}`, `{"id": "x", "writes": [{"set": "open/a", "data": [1]}]}`, `{"id": "x", "writes": [{"set": "open", "data": {}}]}`,
		`{"id": "x", "writes": [{"set": "open/a", "data": {}}, {"delete": "open/a"}]}`, `{"id": "x", "writes": [{"set": "open/a", "data": {}}, {"set": "open/b", "data": {}}, {"delete": "open/a"}]}`, `{"id": "x", "writes": [{"set": "open/a", "data": {}, "mask": ["n"]}]}`,
		`{"id": "x", "get": "open/a", "auth": {}}`, `{"id": "x", "get": "open/a", "auth": {"uid": ""}}`, `{"id": "x", "get": "open/a", "auth": "bob"}`, `{"id": "x", "get": "open/a", "auth": {"uid": "bob", "team": "red"}}`,
		`{"id": "x", "get": "open/a", "auth": {"uid": "bob", "claims": ["red"]}}`, `{"id": "x", "get": "open/a", "documents": {"open": {}}}`, `{"id": "x", "get": "open/a", "documents": {"open/a": 1}}`,
		`{"id": "x", "get": "open/a", "document": {}}`, `{"id": "x", "get": "open/a", "known": true}`,
		`{"id": "x", "get": "open/a"} {"id": "y", "get": "open/a"}`, `{"id": "x", "get": "open/a"`, `[]`, `"x"`, `null`, `no JSON`,
	} {
		e := newRecordEmulator(t)
		// Lines before it that are none, and other cases behind the first.
		at, others := rand.IntN(3), rand.IntN(3)
		cases := good + "\n"
		if strings.HasPrefix(line, `{"id": "good"`) {
			others = 2 + rand.IntN(3)
		}
		for i := range others {
			cases += fmt.Sprintf(`{"id": "Good%d", "get": "open/a"}`+"\n", i)
		}
		at += others
		cases += strings.Repeat("\n", at-others) + "# next\n" + line + "\n" + `{"id": "last", "get": "open/a"}` + "\n"
		file, out, rules := recordFiles(t, cases, "service cloud.firestore {}")
		err := recordRun(t, "-cases", file, "-out", out, "-emulator", e.url, rules)
		if want := regexp.MustCompile(`(^|[^0-9])` + strconv.Itoa(3+at) + `([^0-9]|$)`); err == nil || !want.MatchString(strings.ReplaceAll(err.Error(), file, "")) {
			t.Errorf("with the line %s the error is %v, want one that names line %d", line, err, 3+at)
		}
		if e.requests > 0 {
			t.Errorf("with the line %s the emulator gets %d requests", line, e.requests)
		}
		if _, files := recordOut(t, out); len(files) > 0 {
			t.Errorf("with the line %s there is %q", line, files)
		}
	}
	// The same lines without the wrong one work, and a file with no case doesn't.
	e := newRecordEmulator(t)
	file, out, rules := recordFiles(t, good+"\r\n\n  \n# next\n"+`{"id": "Good", "get": "open/a"}`+"\n"+`  {"id": "last", "get": "open/a"}  `, "service cloud.firestore {}")
	if err := recordRun(t, "-cases", file, "-out", out, "-emulator", e.url, rules); err != nil {
		t.Fatal(err)
	}
	if got := recordAnswers(recordRead(t, out)); got != "good yes\nGood yes\nlast yes\n" {
		t.Errorf("the answers are\n%s", got)
	}
	file, out, rules = recordFiles(t, "# none\n\n", "service cloud.firestore {}")
	if err := recordRun(t, "-cases", file, "-out", out, "-emulator", e.url, rules); err == nil {
		t.Error("a file without a case is taken")
	}
}

func TestRecordFirestoreAsksOnlyThisMachine(t *testing.T) {
	e, unused := newRecordEmulator(t), newRecordEmulator(t)
	_, port, err := net.SplitHostPort(e.url)
	if err != nil {
		t.Fatal(err)
	}
	file, out, rules := recordFiles(t, `{"id": "a", "get": "open/a"}`, "service cloud.firestore {}")
	run := func(flag, env string) error {
		t.Setenv("FIRESTORE_EMULATOR_HOST", env)
		args := []string{"-cases", file, "-out", out}
		if flag != "" {
			args = append(args, "-emulator", flag)
		}
		return recordRun(t, append(args, rules)...)
	}
	for _, c := range [][2]string{{e.url, ""}, {"", e.url}, {e.url, unused.url}, {"localhost:" + port, ""}, {e.url, "192.0.2.1:8080"}} {
		n := len(e.asks)
		if err := run(c[0], c[1]); err != nil || len(e.asks) != n+1 {
			t.Errorf("-emulator %q, FIRESTORE_EMULATOR_HOST %q: %v, and %d questions", c[0], c[1], err, len(e.asks)-n)
		}
	}
	if unused.requests > 0 {
		t.Error("the variable's emulator is asked although -emulator names another")
	}
	if l, err := net.Listen("tcp", "[::1]:0"); err == nil {
		v6 := newRecordEmulator(t)
		srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: v6, ReadHeaderTimeout: time.Minute}}
		srv.Start()
		t.Cleanup(srv.Close)
		if err := run(l.Addr().String(), ""); err != nil || len(v6.asks) != 1 {
			t.Errorf("-emulator %s: %v, and %d questions", l.Addr(), err, len(v6.asks))
		}
	}
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	refused := []string{"", "192.0.2.1:8080", "example.com:8080", "127.0.0.1.example.com:" + port, "localhost.example.com:" + port, "10.127.0.1:" + port, "[2001:db8::1]:8080", "example.com:8080@127.0.0.1:" + port, e.url + "/x"}
	// An address of this machine that others can reach is refused too.
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && !ip.IP.IsLoopback() && ip.IP.To4() != nil {
			l, err := net.Listen("tcp", net.JoinHostPort(ip.IP.String(), "0"))
			if err != nil {
				continue
			}
			srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: unused, ReadHeaderTimeout: time.Minute}}
			srv.Start()
			t.Cleanup(srv.Close)
			refused = append(refused, l.Addr().String())
		}
	}
	// Neither may it look a name up first.
	var lookups atomic.Int32
	resolver := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		lookups.Add(1)
		return nil, errors.New("no names here")
	}}
	defer func() { net.DefaultResolver = resolver }()
	n := e.requests
	for _, addr := range refused {
		for i, where := range [][2]string{{addr, ""}, {"", addr}} {
			err := run(where[0], where[1])
			if err == nil {
				t.Errorf("the address %q is taken (%d)", addr, i)
			} else if op := new(net.OpError); errors.As(err, &op) || strings.Contains(err.Error(), "dial tcp") || lookups.Load() > 0 {
				t.Errorf("the address %q is refused only after trying it: %v", addr, err)
			}
			lookups.Store(0)
		}
	}
	if e.requests != n || unused.requests > 0 {
		t.Errorf("addresses that are refused got %d requests", e.requests-n+unused.requests)
	}
	if _, files := recordOut(t, out); len(files) > 0 {
		t.Errorf("a refused address leaves %q", files)
	}
}

func TestRecordFirestoreSaysWhen(t *testing.T) {
	e := newRecordEmulator(t)
	var mu sync.Mutex
	var asked []time.Time
	emptied := 0
	const slow = 2500 * time.Millisecond
	e.before = func(_ http.ResponseWriter, r *http.Request, _ int) bool {
		owner := r.Header.Get("Authorization") == "Bearer owner"
		mu.Lock()
		if r.Method == http.MethodDelete {
			emptied++
		}
		at := emptied
		if r.Method == http.MethodGet || r.Method == http.MethodPost && !owner {
			asked = append(asked, time.Now())
		}
		mu.Unlock()
		// What is slow: the answer to a, the documents of b, emptying it for c, the answer to d.
		if at == 1 && r.Method == http.MethodGet || at == 2 && owner && r.Method == http.MethodPost ||
			at == 3 && r.Method == http.MethodDelete || at == 4 && r.Method == http.MethodPost {
			time.Sleep(slow)
		}
		return false
	}
	file, out, rules := recordFiles(t, `{"id": "a", "get": "open/a"}
{"id": "b", "documents": {"posts/b": {"owner": "bo"}}, "get": "posts/b"}
{"id": "c", "get": "open/c"}
{"id": "d", "writes": [{"set": "open/d", "data": {"n": 1}}]}
{"id": "e", "get": "posts/e"}
`, "service cloud.firestore {}")
	if err := recordRun(t, "-cases", file, "-out", out, "-emulator", e.url, rules); err != nil {
		t.Fatal(err)
	}
	lines := recordRead(t, out)
	if got, want := recordAnswers(lines), "a yes\nb no\nc yes\nd yes\ne no\n"; got != want || len(asked) != 5 {
		t.Fatalf("%d questions, and the answers are\n%swant\n%s", len(asked), got, want)
	}
	for i, l := range lines {
		if d := l.at.Sub(asked[i]).Abs(); d > 1500*time.Millisecond {
			t.Errorf("%s was asked at %v, and the answer says %v", l.id, asked[i], l.at)
		}
	}
}

func TestRecordFirestoreTwiceAtOnce(t *testing.T) {
	e := newRecordEmulator(t)
	var wg sync.WaitGroup
	errs, outs := make([]error, 4), make([]string, 4)
	for i := range errs {
		var cases strings.Builder
		for k := range 20 {
			fmt.Fprintf(&cases, `{"id": "%d", "auth": {"uid": "u%d"}, "documents": {"posts/p%d": {"owner": "u%d"}}, "get": "posts/p%d"}`+"\n", k, i, k%3, i, k%4)
		}
		file, out, rules := recordFiles(t, cases.String(), "service cloud.firestore {}")
		outs[i] = out
		wg.Go(func() {
			var b bytes.Buffer
			errs[i] = rulesCmd([]string{"record", "-cases", file, "-out", out, "-emulator", e.url, rules}, &b, &b)
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
		for k, l := range recordRead(t, outs[i]) {
			if l.err != "" || l.allowed != (k%3 == k%4) {
				t.Errorf("run %d, case %d: %+v, so another run got in between", i, k, l)
			}
		}
	}
}

func TestRecordFirestoreIsExplained(t *testing.T) {
	e := newRecordEmulator(t)
	file, out, rules := recordFiles(t, `{"id": "a", "get": "open/a"}`, "service cloud.firestore {}")
	all := [][]string{{"-cases", file}, {"-out", out}, {"-emulator", e.url}}
	if err := recordRun(t, append(slices.Concat(all...), rules)...); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FIRESTORE_EMULATOR_HOST", "")
	for i := range all {
		args := slices.Concat(slices.Delete(slices.Clone(all), i, i+1)...)
		if err := recordRun(t, append(args, rules)...); err == nil {
			t.Errorf("flyerbase rules record works without %s", all[i][0])
		}
	}
	for _, more := range [][]string{{}, {rules, rules}, {rules + ".none"}} {
		if err := recordRun(t, append(slices.Concat(all...), more...)...); err == nil {
			t.Errorf("flyerbase rules record takes the rules files %q", more)
		}
	}
	for _, flag := range []string{"-cases", "-out", "-emulator"} {
		if !regexp.MustCompile(`flyerbase rules record [^\n]*` + flag + `\b`).MatchString(rulesUsage) {
			t.Errorf("the usage of flyerbase rules has no line for record with %s", flag)
		}
	}
	docs, err := os.ReadFile("../../docs/rules-firestore.md")
	if err != nil || !regexp.MustCompile(`(?m)^flyerbase rules record .*-cases `).Match(docs) {
		t.Errorf("docs/rules-firestore.md has no line that begins with flyerbase rules record (%v)", err)
	}
}

func TestRecordFirestoreDemo(t *testing.T) {
	e := newRecordEmulator(t)
	cases := `{"id": "ana-edits-her-post", "auth": {"uid": "ana"}, "documents": {"posts/news": {"owner": "ana"}}, "writes": [{"update": "posts/news", "data": {"title": "Hi"}}]}
{"id": "bo-edits-anas-post", "auth": {"uid": "bo"}, "documents": {"posts/news": {"owner": "ana"}}, "writes": [{"update": "posts/news", "data": {"title": "Ha"}}]}
{"id": "a-guest-reads-it", "documents": {"posts/news": {"owner": "ana", "public": true}}, "get": "posts/news"}
{"id": "ana-edits-what-is-gone", "auth": {"uid": "ana"}, "writes": [{"update": "open/old", "data": {"title": "Hi"}}]}
`
	file, out, rules := recordFiles(t, cases, "service cloud.firestore {}")
	fmt.Print("> cat cases.jsonl\n", cases, "> flyerbase rules record -cases cases.jsonl -out answers.jsonl firestore.rules\n")
	if err := recordRun(t, "-cases", file, "-out", out, "-emulator", e.url, rules); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(out)
	fmt.Print("> cat answers.jsonl\n", string(raw))
	if got, want := recordAnswers(recordRead(t, out)), "ana-edits-her-post yes\nbo-edits-anas-post no\na-guest-reads-it yes\nana-edits-what-is-gone error\n"; got != want {
		t.Errorf("the answers are\n%swant\n%s", got, want)
	}
}
