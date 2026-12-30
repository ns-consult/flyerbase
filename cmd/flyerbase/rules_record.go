package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// rulesRecord asks the Firestore emulator about each case of a file, and writes
// down what it said for rules replay.
func rulesRecord(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rules record", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesUsage) }
	casesFile := fs.String("cases", "", "file with a case on each line")
	out := fs.String("out", "", "file to write Firestore's answers to")
	emulator := fs.String("emulator", "", "HOST:PORT of the Firestore emulator (default $FIRESTORE_EMULATOR_HOST)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	address := cmp.Or(*emulator, os.Getenv("FIRESTORE_EMULATOR_HOST"))
	switch {
	case *casesFile == "":
		return errors.New("want -cases FILE, with what to ask")
	case *out == "":
		return errors.New("want -out FILE, for Firestore's answers")
	case address == "":
		return errors.New("want -emulator HOST:PORT, or FIRESTORE_EMULATOR_HOST, for the Firestore emulator")
	case fs.NArg() != 1:
		return errors.New("want one file with Firestore Security Rules, after the flags")
	}
	e, err := newFirestoreEmulator(address)
	if err != nil {
		return err
	}
	defer e.client.CloseIdleConnections()
	rulesFile := fs.Arg(0)
	rules, err := os.ReadFile(rulesFile)
	if err != nil {
		return err
	}
	cases, err := readFirestoreCases(*casesFile)
	if err != nil {
		return err
	}
	for _, c := range cases {
		if err := checkCasePaths(c); err != nil {
			return fmt.Errorf("%s:%d: %w", *casesFile, c.line, err)
		}
	}
	if err := mayWriteAnswers(*out, *casesFile, rulesFile); err != nil {
		return err
	}

	ctx := context.Background()
	if err := e.setRules(ctx, filepath.Base(rulesFile), string(rules)); err != nil {
		return fmt.Errorf("%s: %w", rulesFile, err)
	}
	var answers bytes.Buffer
	count := map[string]int{}
	for _, c := range cases {
		a, err := e.ask(ctx, c)
		if err != nil {
			return fmt.Errorf("the case %q: %w", c.id, err)
		}
		line, err := json.Marshal(a)
		if err != nil {
			return err
		}
		answers.Write(append(line, '\n'))
		switch {
		case a.Error != "":
			count["error"]++
		case *a.Allowed:
			count["allowed"]++
		default:
			count["refused"]++
		}
	}
	if err := writeAnswers(*out, answers.Bytes()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%d cases: %d allowed, %d refused, %d with an error\n", len(cases), count["allowed"], count["refused"], count["error"])
	return err
}

// checkCasePaths tells which path of a case can't be a document's.
func checkCasePaths(c firestoreCase) error {
	paths := slices.Sorted(maps.Keys(c.Documents))
	if len(c.Writes) == 0 {
		paths = append(paths, c.Get)
	}
	for _, w := range c.Writes {
		paths = append(paths, w.Path)
	}
	for _, p := range paths {
		if err := (dataapi.FirestoreCase{Get: p}).Check(); err != nil {
			return err
		}
	}
	return nil
}

// recordedAnswer is a line that rules replay reads.
type recordedAnswer struct {
	ID      string `json:"id"`
	Allowed *bool  `json:"allowed,omitempty"`
	At      string `json:"at,omitempty"`
	Error   string `json:"error,omitempty"`
}

// firestoreEmulator is a project of its own in the Firestore emulator on this machine.
type firestoreEmulator struct {
	client  *http.Client
	base    string // http://HOST:PORT
	project string // projects/ID
}

// newFirestoreEmulator refuses an address that isn't this machine: only an
// emulator takes the sign-ins that this makes up, and a rules file and somebody's
// documents have no business anywhere else.
func newFirestoreEmulator(address string) (*firestoreEmulator, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("the emulator's address %q isn't HOST:PORT, such as 127.0.0.1:8080", address)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return nil, fmt.Errorf("the emulator's address %q has no port", address)
	}
	hosts := []string{host}
	if host == "localhost" {
		hosts = []string{"127.0.0.1", "::1"} // whatever a name server says
	} else if ip, err := netip.ParseAddr(host); err != nil || !ip.IsLoopback() || ip.Is4In6() || ip.Zone() != "" {
		return nil, fmt.Errorf("the emulator has to be on this machine, at localhost, 127.0.0.1 or [::1], and not at %q", address)
	}
	dial := func(ctx context.Context, _, _ string) (conn net.Conn, err error) {
		for _, h := range hosts {
			if conn, err = new(net.Dialer).DialContext(ctx, "tcp", net.JoinHostPort(h, port)); err == nil {
				return conn, nil
			}
		}
		return nil, err
	}
	return &firestoreEmulator{
		client: &http.Client{
			Transport:     &http.Transport{DialContext: dial}, // and no proxy
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Timeout:       2 * time.Minute,
		},
		base:    "http://" + address,
		project: "projects/demo-" + strings.ToLower(rand.Text()),
	}, nil
}

const firestoreDocuments = "/databases/(default)/documents"

// setRules gives the project its rules.
func (e *firestoreEmulator) setRules(ctx context.Context, name, rules string) error {
	type file struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	r, err := e.do(ctx, http.MethodPut, "/emulator/v1/"+e.project+":securityRules", "",
		map[string]any{"rules": map[string]any{"files": []file{{name, rules}}}})
	if err != nil {
		return err
	}
	if r.status != http.StatusOK {
		return fmt.Errorf("the emulator doesn't take these rules: %s", spelled(r.message(), "\n"))
	}
	return nil
}

// ask puts one case to the emulator. An error means that it can't be reached.
// Whatever else goes wrong is the case's own.
func (e *firestoreEmulator) ask(ctx context.Context, c firestoreCase) (recordedAnswer, error) {
	failed := func(what string, r emulatorReply) recordedAnswer {
		return recordedAnswer{ID: c.id, Error: what + r.message()}
	}
	r, err := e.do(ctx, http.MethodDelete, "/emulator/v1/"+e.project+firestoreDocuments, "", nil)
	if err != nil {
		return recordedAnswer{}, err
	}
	if r.status != http.StatusOK {
		return failed("the project can't be emptied: ", r), nil
	}
	if len(c.Documents) > 0 {
		var writes []any
		for _, path := range slices.Sorted(maps.Keys(c.Documents)) {
			writes = append(writes, map[string]any{"update": e.document(path, c.Documents[path])})
		}
		r, err := e.commit(ctx, "owner", writes) // past the rules
		if err != nil {
			return recordedAnswer{}, err
		}
		if r.status != http.StatusOK {
			return failed("the documents can't be put there: ", r), nil
		}
	}

	token := ""
	if c.UID != "" {
		if token, err = unsignedToken(c.UID, c.Claims); err != nil {
			return recordedAnswer{}, err
		}
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	if len(c.Writes) == 0 {
		r, err = e.do(ctx, http.MethodGet, "/v1/"+e.project+firestoreDocuments+"/"+pathInURL(c.Get), token, nil)
	} else {
		writes := make([]any, len(c.Writes))
		for i, w := range c.Writes {
			writes[i] = e.write(w.Op, w.Path, w.Data, w.ServerTimestamps)
		}
		r, err = e.commit(ctx, token, writes)
	}
	if err != nil {
		return recordedAnswer{}, err
	}
	var allowed bool
	switch {
	case r.status == http.StatusOK, r.status == http.StatusNotFound && len(c.Writes) == 0:
		allowed = true // a document that isn't there can be read too, if the rules let it through
	case r.status == http.StatusForbidden:
	default:
		return failed("", r), nil
	}
	return recordedAnswer{ID: c.id, Allowed: &allowed, At: at}, nil
}

func (e *firestoreEmulator) commit(ctx context.Context, token string, writes []any) (emulatorReply, error) {
	return e.do(ctx, http.MethodPost, "/v1/"+e.project+firestoreDocuments+":commit", token, map[string]any{"writes": writes})
}

// write is a case's write as Firestore's REST API has it.
func (e *firestoreEmulator) write(op, path string, data map[string]any, times []string) map[string]any {
	if op == "delete" {
		return map[string]any{"delete": e.name(path)}
	}
	w := map[string]any{"update": e.document(path, data)}
	var transforms []any
	for _, name := range times {
		transforms = append(transforms, map[string]any{"fieldPath": quotedField(name), "setToServerValue": "REQUEST_TIME"})
	}
	if len(transforms) > 0 {
		w["updateTransforms"] = transforms
	}
	switch op {
	case "create":
		w["currentDocument"] = map[string]any{"exists": false}
	case "update":
		fields := []string{}
		for _, name := range slices.Sorted(maps.Keys(data)) {
			fields = append(fields, quotedField(name))
		}
		w["currentDocument"], w["updateMask"] = map[string]any{"exists": true}, map[string]any{"fieldPaths": fields}
	}
	return w
}

func (e *firestoreEmulator) name(path string) string {
	return e.project + firestoreDocuments + "/" + path
}

func (e *firestoreEmulator) document(path string, data map[string]any) map[string]any {
	return map[string]any{"name": e.name(path), "fields": firestoreFields(data)}
}

func firestoreFields(data map[string]any) map[string]any {
	out := make(map[string]any, len(data))
	for name, v := range data {
		out[name] = firestoreValue(v)
	}
	return out
}

// firestoreValue is a value from readFirestoreCases as the REST API has it.
func firestoreValue(v any) map[string]any {
	switch v := v.(type) {
	case nil:
		return map[string]any{"nullValue": nil}
	case bool:
		return map[string]any{"booleanValue": v}
	case int64:
		return map[string]any{"integerValue": strconv.FormatInt(v, 10)}
	case string:
		return map[string]any{"stringValue": v}
	case []any:
		values := make([]any, len(v))
		for i, x := range v {
			values[i] = firestoreValue(x)
		}
		return map[string]any{"arrayValue": map[string]any{"values": values}}
	case map[string]any:
		return map[string]any{"mapValue": map[string]any{"fields": firestoreFields(v)}}
	}
	return map[string]any{"doubleValue": v}
}

var plainField = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z_0-9]*$`)

// quotedField is a whole field name in a mask, where a point would lead into a map.
func quotedField(name string) string {
	if plainField.MatchString(name) {
		return name
	}
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(name) + "`"
}

// pathInURL escapes a document's path. A part of points alone would lead to
// another document.
func pathInURL(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if parts[i] = url.PathEscape(p); p == "." || p == ".." {
			parts[i] = strings.ReplaceAll(p, ".", "%2E")
		}
	}
	return strings.Join(parts, "/")
}

// unsignedToken signs somebody in, as only an emulator takes it.
func unsignedToken(uid string, claims map[string]any) (string, error) {
	all := maps.Clone(claims)
	if all == nil {
		all = map[string]any{}
	}
	all["sub"], all["user_id"] = uid, uid
	payload, err := json.Marshal(all)
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	return encode([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + encode(payload) + ".", nil
}

type emulatorReply struct {
	status int
	body   []byte // its beginning
}

// message is what the emulator says is wrong, never empty.
func (r emulatorReply) message() string {
	var said struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(r.body, &said) // or else the status has to do
	if m := strings.TrimSpace(said.Error.Message); m != "" {
		return m
	}
	return strings.TrimSpace(fmt.Sprintf("the emulator answers with %d %s", r.status, http.StatusText(r.status)))
}

func (e *firestoreEmulator) do(ctx context.Context, method, path, token string, body any) (emulatorReply, error) {
	var in io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return emulatorReply{}, err
		}
		in = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, in)
	if err != nil {
		return emulatorReply{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := e.client.Do(req)
	if err != nil {
		return emulatorReply{}, fmt.Errorf("the emulator can't be reached: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	r := emulatorReply{status: res.StatusCode}
	if r.body, err = io.ReadAll(io.LimitReader(res.Body, 1<<20)); err == nil {
		_, err = io.Copy(io.Discard, res.Body)
	}
	if err != nil {
		return emulatorReply{}, fmt.Errorf("the emulator's answer breaks off: %w", err)
	}
	return r, nil
}

// mayWriteAnswers finds out before anything is asked if the answers could be
// written, and wouldn't take the place of what they come from.
func mayWriteAnswers(out string, sources ...string) error {
	if dir, err := os.Stat(filepath.Dir(out)); err != nil {
		return err
	} else if !dir.IsDir() {
		return fmt.Errorf("%s isn't a directory", filepath.Dir(out))
	}
	was, err := os.Stat(out)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if was.IsDir() {
		return fmt.Errorf("-out: %s is a directory", out)
	}
	for _, s := range sources {
		if i, err := os.Stat(s); err == nil && os.SameFile(i, was) {
			return fmt.Errorf("-out: %s is what this reads", out)
		}
	}
	return nil
}

// writeAnswers writes a file in one step: whoever looks finds the old one or the new
// one, and never a part.
func writeAnswers(name string, data []byte) (err error) {
	if to, err := filepath.EvalSymlinks(name); err == nil {
		name = to
	}
	mode := os.FileMode(0o644)
	if was, err := os.Stat(name); err == nil {
		if !was.Mode().IsRegular() { // such as /dev/stdout
			return os.WriteFile(name, data, mode)
		}
		mode = was.Mode().Perm()
	}
	part := filepath.Join(filepath.Dir(name), ".answers-"+strings.ToLower(rand.Text()))
	defer func() {
		if err != nil {
			_ = os.Remove(part)
		}
	}()
	if err := os.WriteFile(part, data, mode); err != nil {
		return err
	}
	return os.Rename(part, name)
}
