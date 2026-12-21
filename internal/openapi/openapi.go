// Package openapi checks HTTP traffic against an OpenAPI 3.1 document: the
// operation must be declared, the response status must be one the
// operation lists, required response headers must be set, and JSON bodies
// must match their JSON Schemas. Tests wrap a handler with
// openapitest.Handler so every request they make is checked (issue #151).
//
// It reads the subset of OpenAPI that Flyerbase's documents use: paths,
// operations, parameters, requestBody, responses, headers and
// components, with $refs into #/components. A path parameter marked
// "x-flyerbase-slashes": true matches the rest of the URL path, slashes
// included, as a document path does.
package openapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// ErrMismatch wraps every difference between traffic and the document.
var ErrMismatch = errors.New("traffic does not match the OpenAPI document")

// Spec is a loaded OpenAPI document.
type Spec struct {
	ops []*operation
}

type operation struct {
	method   string
	template string
	segs     []string // literal segments, or "{name}"
	rest     bool     // the last segment's parameter matches the rest of the path
	body     *jsonschema.Resolved
	bodyReq  bool
	resps    map[string]*response // "200", "4XX" or "default"
}

type response struct {
	json    *jsonschema.Resolved
	types   []string // declared media types; none means no body
	headers []string // required headers
}

var methods = []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}

// Load reads an OpenAPI 3.1 document in JSON.
func Load(doc []byte) (*Spec, error) {
	var root map[string]any
	if err := json.Unmarshal(doc, &root); err != nil {
		return nil, err
	}
	if v, _ := root["openapi"].(string); !strings.HasPrefix(v, "3.1.") {
		return nil, fmt.Errorf("openapi %q: only 3.1 documents are read", v)
	}
	l := loader{root: root}
	comps, _ := root["components"].(map[string]any)
	l.defs, _ = comps["schemas"].(map[string]any)
	paths, _ := root["paths"].(map[string]any)
	s := &Spec{}
	for _, tmpl := range sortedKeys(paths) {
		item, err := l.object(paths[tmpl])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", tmpl, err)
		}
		shared, _ := item["parameters"].([]any)
		for _, m := range methods {
			raw, ok := item[m]
			if !ok {
				continue
			}
			op, err := l.operation(strings.ToUpper(m), tmpl, raw, shared)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", strings.ToUpper(m), tmpl, err)
			}
			s.ops = append(s.ops, op)
		}
	}
	return s, nil
}

type loader struct {
	root map[string]any
	defs map[string]any
}

// object follows a $ref, if any, and returns the object it names.
func (l loader) object(v any) (map[string]any, error) {
	for range 10 {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("want an object, got %T", v)
		}
		ref, ok := m["$ref"].(string)
		if !ok {
			return m, nil
		}
		if !strings.HasPrefix(ref, "#/") {
			return nil, fmt.Errorf("$ref %q: only local references are read", ref)
		}
		var cur any = l.root
		for _, p := range strings.Split(ref[2:], "/") {
			p = strings.ReplaceAll(strings.ReplaceAll(p, "~1", "/"), "~0", "~")
			obj, _ := cur.(map[string]any)
			if cur, ok = obj[p]; !ok {
				return nil, fmt.Errorf("$ref %q does not resolve", ref)
			}
		}
		v = cur
	}
	return nil, errors.New("$ref chain too long")
}

// schema compiles a JSON Schema that may refer to #/components/schemas.
func (l loader) schema(v any) (*jsonschema.Resolved, error) {
	b, err := json.Marshal(map[string]any{"$defs": l.defs, "allOf": []any{v}})
	if err != nil {
		return nil, err
	}
	b = bytes.ReplaceAll(b, []byte(`"#/components/schemas/`), []byte(`"#/$defs/`))
	var sc jsonschema.Schema
	if err := json.Unmarshal(b, &sc); err != nil {
		return nil, err
	}
	return sc.Resolve(nil)
}

func (l loader) operation(method, tmpl string, raw any, shared []any) (*operation, error) {
	opm, err := l.object(raw)
	if err != nil {
		return nil, err
	}
	op := &operation{method: method, template: tmpl, resps: map[string]*response{}}
	params, _ := opm["parameters"].([]any)
	slashes := map[string]bool{}
	for _, p := range append(append([]any{}, shared...), params...) {
		pm, err := l.object(p)
		if err != nil {
			return nil, err
		}
		if pm["in"] == "path" && pm["x-flyerbase-slashes"] == true {
			name, _ := pm["name"].(string)
			slashes[name] = true
		}
	}
	op.segs = strings.Split(strings.Trim(tmpl, "/"), "/")
	for i, seg := range op.segs {
		if name, ok := param(seg); ok && slashes[name] {
			if i != len(op.segs)-1 {
				return nil, fmt.Errorf("parameter %s matches slashes but is not last", name)
			}
			op.rest = true
		}
	}
	if rb, ok := opm["requestBody"]; ok {
		rbm, err := l.object(rb)
		if err != nil {
			return nil, err
		}
		op.bodyReq, _ = rbm["required"].(bool)
		content, _ := rbm["content"].(map[string]any)
		if mt, ok := content["application/json"].(map[string]any); ok && mt["schema"] != nil {
			if op.body, err = l.schema(mt["schema"]); err != nil {
				return nil, fmt.Errorf("request body: %w", err)
			}
		}
	}
	resps, _ := opm["responses"].(map[string]any)
	if len(resps) == 0 {
		return nil, errors.New("no responses")
	}
	for code, rv := range resps {
		r, err := l.response(rv)
		if err != nil {
			return nil, fmt.Errorf("response %s: %w", code, err)
		}
		op.resps[strings.ToUpper(code)] = r
	}
	return op, nil
}

func (l loader) response(v any) (*response, error) {
	m, err := l.object(v)
	if err != nil {
		return nil, err
	}
	r := &response{}
	content, _ := m["content"].(map[string]any)
	for _, mt := range sortedKeys(content) {
		r.types = append(r.types, mt)
		media, _ := content[mt].(map[string]any)
		if mt == "application/json" && media["schema"] != nil {
			if r.json, err = l.schema(media["schema"]); err != nil {
				return nil, err
			}
		}
	}
	headers, _ := m["headers"].(map[string]any)
	for _, name := range sortedKeys(headers) {
		h, err := l.object(headers[name])
		if err != nil {
			return nil, fmt.Errorf("header %s: %w", name, err)
		}
		if h["required"] == true {
			r.headers = append(r.headers, name)
		}
	}
	return r, nil
}

func param(seg string) (string, bool) {
	if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
		return seg[1 : len(seg)-1], true
	}
	return "", false
}

func (op *operation) match(method, path string) bool {
	if method != op.method {
		return false
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) < len(op.segs) || (!op.rest && len(segs) != len(op.segs)) {
		return false
	}
	for i, t := range op.segs {
		if _, ok := param(t); ok {
			if segs[i] == "" {
				return false
			}
			continue
		}
		if segs[i] != t {
			return false
		}
	}
	return true
}

// Exchange is one request and its response.
type Exchange struct {
	Method      string
	Path        string
	RequestType string // Content-Type of the request
	Request     []byte
	Status      int
	Header      http.Header // response headers
	Response    []byte
}

// Operation names the operation that serves method and path, such as
// "POST /v1/query", or "" when the document declares none.
func (s *Spec) Operation(method, path string) string {
	if op := s.find(method, path); op != nil {
		return op.method + " " + op.template
	}
	return ""
}

func (s *Spec) find(method, path string) *operation {
	for _, op := range s.ops {
		if op.match(method, path) {
			return op
		}
	}
	return nil
}

// Check reports how an exchange differs from the document. A request body
// that does not match its schema must be refused with a 4xx; a matching
// one may still be refused, for reasons a schema cannot say.
func (s *Spec) Check(x Exchange) error {
	op := s.find(x.Method, x.Path)
	if op == nil {
		return fmt.Errorf("%w: %s %s is not a declared operation", ErrMismatch, x.Method, x.Path)
	}
	name := op.method + " " + op.template
	if reqErr := op.checkRequest(x); reqErr != nil && (x.Status < 400 || x.Status > 499) {
		return fmt.Errorf("%w: %s: the request does not match the document (%w) but got %d", ErrMismatch, name, reqErr, x.Status)
	}
	code := strconv.Itoa(x.Status)
	r := op.resps[code]
	if r == nil {
		r = op.resps[code[:1]+"XX"]
	}
	if r == nil {
		r = op.resps["DEFAULT"]
	}
	if r == nil {
		return fmt.Errorf("%w: %s: status %d is not declared", ErrMismatch, name, x.Status)
	}
	for _, h := range r.headers {
		if x.Header.Get(h) == "" {
			return fmt.Errorf("%w: %s %d: header %s is required", ErrMismatch, name, x.Status, h)
		}
	}
	if len(r.types) == 0 {
		if len(bytes.TrimSpace(x.Response)) > 0 {
			return fmt.Errorf("%w: %s %d: declares no body, got %q", ErrMismatch, name, x.Status, truncate(x.Response))
		}
		return nil
	}
	mt, _, _ := mime.ParseMediaType(x.Header.Get("Content-Type"))
	if !contains(r.types, mt) {
		return fmt.Errorf("%w: %s %d: Content-Type %q, want one of %v", ErrMismatch, name, x.Status, mt, r.types)
	}
	if mt == "application/json" && r.json != nil {
		if err := validate(r.json, x.Response); err != nil {
			return fmt.Errorf("%w: %s %d: response body: %w", ErrMismatch, name, x.Status, err)
		}
	}
	return nil
}

func (op *operation) checkRequest(x Exchange) error {
	if len(bytes.TrimSpace(x.Request)) == 0 {
		if op.bodyReq {
			return errors.New("the body is required")
		}
		return nil
	}
	if op.body == nil {
		return nil
	}
	if mt, _, _ := mime.ParseMediaType(x.RequestType); x.RequestType != "" && mt != "application/json" {
		return fmt.Errorf("Content-Type %q", mt)
	}
	return validate(op.body, x.Request)
}

func validate(r *jsonschema.Resolved, body []byte) error {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	return r.Validate(v)
}

func truncate(b []byte) string {
	if len(b) > 200 {
		return string(b[:200]) + "..."
	}
	return string(b)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
