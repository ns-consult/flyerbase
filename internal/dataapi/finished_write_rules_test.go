package dataapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	cedar "github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// finishedWriteDocs is a Data API whose rules come from a firestore.rules file, with a log and no projection.
type finishedWriteDocs struct {
	t   *testing.T
	api *API
	srv *httptest.Server
	res *firestore.Result
	eng *rules.Engine
	src string
	n   int
}

func newFinishedWriteDocs(t *testing.T) *finishedWriteDocs {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	d := &finishedWriteDocs{t: t, api: &API{Log: l, Source: "//test/finished-write", TrustPayloadHeader: true}}
	d.srv = httptest.NewServer(d.api.Handler())
	t.Cleanup(d.srv.Close)
	return d
}

// use imports a rules file as `flyerbase rules import` does, and has the Data API ask that from now on. The first of
// the lines is line 4 of the file.
func (d *finishedWriteDocs) use(lines ...string) {
	d.t.Helper()
	d.src = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(d.src, firestore.DefaultOptions())
	if err != nil {
		d.t.Fatalf("%v, with the rules\n%s", err, d.src)
	}
	dir := d.t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		d.t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		d.t.Fatalf("the imported rules don't load: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		d.t.Fatal(err)
	}
	d.eng = rules.New(rs)
	d.eng.Loader = finishedWriteLoader{d.api.Log, m}
	d.res, d.api.Rules, d.api.Firestore = res, d.eng, m
}

// finishedWriteLoader is what get() and exists() see: the documents as they are stored.
type finishedWriteLoader struct {
	log *commitlog.Log
	m   *firestore.Manifest
}

func (l finishedWriteLoader) Load(ctx context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
	for _, ti := range l.m.Types {
		if ti.Name != string(uid.Type) || ti.Collection == "" {
			continue
		}
		ev, _, ok, err := l.log.Latest(ctx, ti.Collection+"/"+string(uid.ID))
		if err != nil || !ok {
			return nil, err
		}
		doc, err := ev.Document()
		if err != nil {
			return nil, err
		}
		return &rules.Loaded{Attrs: doc.New, Parents: []cedar.EntityUID{cedar.NewEntityUID("Collection", cedar.String(ti.Collection))}}, nil
	}
	return nil, nil
}

// whole fails if something in the rules wasn't translated.
func (d *finishedWriteDocs) whole() {
	d.t.Helper()
	if r := d.res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		d.t.Fatalf("the import translates %d of %d rules, want all:\n%s\n%s", r.Translated, r.Allows, r.Markdown(), d.src)
	}
}

func (d *finishedWriteDocs) send(who *Claims, method, path string, body any) (int, string) {
	d.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		d.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(d.t.Context(), method, d.srv.URL+path, bytes.NewReader(raw))
	if err != nil {
		d.t.Fatal(err)
	}
	if who != nil {
		req.Header.Set(PayloadHeader, token(*who))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	said, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(said)
}

// store writes a document as a server does, which the rules don't hold back.
func (d *finishedWriteDocs) store(name string, data map[string]any) {
	d.t.Helper()
	if status, said := d.send(&Claims{Sub: "server", Kind: "workload"}, http.MethodPut, "/v1/documents/"+name, data); status/100 != 2 {
		d.t.Fatalf("a server can't write %s: %d %s", name, status, said)
	}
}

// id makes up an id that no other document has.
func (d *finishedWriteDocs) id() string {
	d.n++
	return "d" + strconv.Itoa(d.n)
}

// finishedWrite is one write of a request.
type finishedWrite struct {
	op, path string
	data     map[string]any
	mask     []string
	add      map[string]int // what the server adds to numbers
}

func (w finishedWrite) json() map[string]any {
	out := map[string]any{"op": w.op, "path": w.path}
	if w.data != nil {
		out["data"] = w.data
	}
	if w.mask != nil {
		out["updateMask"] = w.mask
	}
	var ts []any
	for f, n := range w.add {
		ts = append(ts, map[string]any{"field": f, "op": "increment", "value": n})
	}
	if ts != nil {
		out["transforms"] = ts
	}
	return out
}

// after is the document once this is written, nil if it isn't there then.
func (w finishedWrite) after(old map[string]any) map[string]any {
	next := map[string]any{}
	switch w.op {
	case "delete":
		return nil
	case "update", "merge":
		if old != nil {
			next = maps.Clone(old)
		}
	}
	for f, v := range w.data {
		if w.mask == nil || slices.Contains(w.mask, f) {
			next[f] = v
		}
	}
	for _, f := range w.mask {
		if _, ok := w.data[f]; !ok {
			delete(next, f)
		}
	}
	for f, n := range w.add {
		was, _ := next[f].(int)
		next[f] = was + n
	}
	return next
}

// commit sends writes in one request, and says if the rules allow it. Any other trouble ends the test.
func (d *finishedWriteDocs) commit(who *Claims, ws ...finishedWrite) bool {
	d.t.Helper()
	var all []any
	for _, w := range ws {
		all = append(all, w.json())
	}
	path, body := "/v1/batch", map[string]any{"writes": all}
	if d.n++; d.n%2 == 0 {
		path, body = "/v1/transactions/commit", map[string]any{"writes": all, "reads": []any{}}
	}
	before := d.last()
	status, said := d.send(who, http.MethodPost, path, body)
	if status != http.StatusForbidden && status != http.StatusOK {
		d.t.Fatalf("%s with %v by %+v: %d %s\n%s", path, all, who, status, said, d.src)
	}
	if after := d.last(); status == http.StatusForbidden && after != before {
		d.t.Errorf("%s with %v is refused, and still writes %d events", path, all, after-before)
	}
	return status == http.StatusOK
}

// last is the sequence of the newest event.
func (d *finishedWriteDocs) last() uint64 {
	d.t.Helper()
	seq, err := d.api.Log.Head(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	return seq
}

// finishedWriteCase is one request about an order o and a receipt r: each as it is, and as it will be. nil is not there.
type finishedWriteCase struct {
	id, uid              string
	order, orderNext     map[string]any
	receipt, receiptNext map[string]any
}

// is compares a field, and is false for == and != if there is no such field.
func finishedWriteIs(doc map[string]any, field string, v any, same bool) bool {
	var is any = doc
	for _, f := range strings.Split(field, ".") {
		in, _ := is.(map[string]any)
		next, ok := in[f]
		if !ok {
			return false
		}
		is = next
	}
	return (is == v) == same
}

const (
	finishedWriteReceipt = "(/databases/$(database)/documents/receipts/$(id))"
	finishedWriteSelf    = "(/databases/$(database)/documents/orders/$(id))"
)

// finishedWriteRules are rules about an order with what Firestore says to them. $R is the receipt's path, and $O that
// of the order itself. Those in the second half may also be reported as not translated.
var finishedWriteRules = []struct {
	rule  string
	may   bool
	allow func(c finishedWriteCase) bool
}{
	{"getAfter$R.data.order == id", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "order", c.id, true) }},
	{"id != getAfter$R.data.order", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "order", c.id, false) }},
	{"!(getAfter$R.data.order == id)", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "order", c.id, false) }},
	{"getAfter$R.data.state == 'paid'", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "state", "paid", true) }},
	{"getAfter$R.data.state != 'paid'", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "state", "paid", false) }},
	{"getAfter$R.data.total == 3", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "total", 3, true) }},
	{"getAfter$R.data.total != 3", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "total", 3, false) }},
	{"getAfter$R.data.done == true", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "done", true, true) }},
	{"getAfter$R.data.by == request.auth.uid", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "by", c.uid, true) }},
	{"request.resource.data.state == getAfter$R.data.state", false, func(c finishedWriteCase) bool {
		s, ok := c.orderNext["state"]
		return ok && finishedWriteIs(c.receiptNext, "state", s, true)
	}},
	{"getAfter$R.data.state != request.resource.data.state", false, func(c finishedWriteCase) bool {
		s, ok := c.orderNext["state"]
		return ok && finishedWriteIs(c.receiptNext, "state", s, false)
	}},
	{"getAfter$R.data.state == 'paid' && getAfter$R.data.order == id && getAfter$R.data.total != 3", false, func(c finishedWriteCase) bool {
		return finishedWriteIs(c.receiptNext, "state", "paid", true) && finishedWriteIs(c.receiptNext, "order", c.id, true) && finishedWriteIs(c.receiptNext, "total", 3, false)
	}},
	{"existsAfter$R", false, func(c finishedWriteCase) bool { return c.receiptNext != nil }},
	{"!existsAfter$R", false, func(c finishedWriteCase) bool { return c.receiptNext == nil }},
	{"!exists$R && existsAfter$R", false, func(c finishedWriteCase) bool { return c.receipt == nil && c.receiptNext != nil }},
	{"exists$R && !existsAfter$R", false, func(c finishedWriteCase) bool { return c.receipt != nil && c.receiptNext == nil }},
	{"existsAfter$R && !(getAfter$R.data.state == 'open')", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "state", "open", false) }},
	{"get$R.data.state == 'open' && getAfter$R.data.state == 'paid'", false, func(c finishedWriteCase) bool {
		return finishedWriteIs(c.receipt, "state", "open", true) && finishedWriteIs(c.receiptNext, "state", "paid", true)
	}},
	{"getAfter$R.data.state == 'paid' || get$R.data.state == 'paid'", false, func(c finishedWriteCase) bool {
		return finishedWriteIs(c.receiptNext, "state", "paid", true) || finishedWriteIs(c.receipt, "state", "paid", true)
	}},
	{"existsAfter$R ? getAfter$R.data.state == 'paid' : request.resource.data.state == 'open'", false, func(c finishedWriteCase) bool {
		if c.receiptNext != nil {
			return finishedWriteIs(c.receiptNext, "state", "paid", true)
		}
		return finishedWriteIs(c.orderNext, "state", "open", true)
	}},
	{"existsAfter$O", false, func(c finishedWriteCase) bool { return c.orderNext != nil }},
	{"!existsAfter$O", false, func(c finishedWriteCase) bool { return c.orderNext == nil }},
	{"getAfter$O.data.state == 'paid'", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.orderNext, "state", "paid", true) }},
	{"getAfter$O.data.state != 'paid'", false, func(c finishedWriteCase) bool { return finishedWriteIs(c.orderNext, "state", "paid", false) }},

	{"getAfter$R == null", true, func(c finishedWriteCase) bool { return c.receiptNext == nil }},
	{"getAfter$R != null", true, func(c finishedWriteCase) bool { return c.receiptNext != nil }},
	{"getAfter$R.data.done", true, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "done", true, true) }},
	{"!getAfter$R.data.done", true, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "done", false, true) }},
	{"getAfter$R.data.at.city == 'Oslo'", true, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "at.city", "Oslo", true) }},
	{"getAfter$R.data.at.city != 'Oslo'", true, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "at.city", "Oslo", false) }},
	{"getAfter$R.id == id", true, func(c finishedWriteCase) bool { return c.receiptNext != nil }},
	{"getAfter$R.data.total > 2", true, func(c finishedWriteCase) bool {
		n, ok := c.receiptNext["total"].(int)
		return ok && n > 2
	}},
	{"!(getAfter$R.data.total > 2)", true, func(c finishedWriteCase) bool {
		n, ok := c.receiptNext["total"].(int)
		return ok && n <= 2
	}},
	{"getAfter$R.data.state in ['paid', 'late']", true, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "state", "paid", true) }},
	{"!(getAfter$R.data.state in ['paid', 'late'])", true, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "state", "paid", false) }},
	{"'state' in getAfter$R.data", true, func(c finishedWriteCase) bool { return c.receiptNext["state"] != nil }},
	{"!('state' in getAfter$R.data)", true, func(c finishedWriteCase) bool { return c.receiptNext != nil && c.receiptNext["state"] == nil }},
	{"getAfter$R.data.keys().hasOnly(['state', 'order'])", true, func(c finishedWriteCase) bool {
		for f := range c.receiptNext {
			if f != "state" && f != "order" {
				return false
			}
		}
		return c.receiptNext != nil
	}},
	{"getAfter$R.data.state.size() == 4", true, func(c finishedWriteCase) bool { return c.receiptNext["state"] != nil }},
	{"getAfter$R.data.state.matches('p.*')", true, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "state", "paid", true) }},
	{"!getAfter$R.data.state.matches('p.*')", true, func(c finishedWriteCase) bool { return finishedWriteIs(c.receiptNext, "state", "paid", false) }},
	{"getAfter$R.data.state is string", true, func(c finishedWriteCase) bool { return c.receiptNext["state"] != nil }},
	{"getAfter$R.data.state == get$R.data.state", true, func(c finishedWriteCase) bool {
		s, ok := c.receipt["state"]
		return ok && finishedWriteIs(c.receiptNext, "state", s, true)
	}},
	{"getAfter$R.data.state != get$R.data.state", true, func(c finishedWriteCase) bool {
		s, ok := c.receipt["state"]
		return ok && finishedWriteIs(c.receiptNext, "state", s, false)
	}},
	{"getAfter$R.data == get$R.data", true, func(c finishedWriteCase) bool {
		return c.receipt != nil && c.receiptNext != nil && reflect.DeepEqual(c.receipt, c.receiptNext)
	}},
}

func finishedWriteCond(rule string) string {
	return strings.NewReplacer("$R", finishedWriteReceipt, "$O", finishedWriteSelf).Replace(rule)
}

// finishedWriteDoc makes up the fields of an order or a receipt.
func finishedWriteDoc(id, uid string) map[string]any {
	doc := map[string]any{"order": id, "by": uid, "state": []string{"paid", "open"}[rand.IntN(2)], "total": 1 + rand.IntN(4), "done": rand.IntN(2) == 0,
		"at": map[string]any{"city": []string{"Oslo", "Rome"}[rand.IntN(2)]}}
	if rand.IntN(4) == 0 {
		doc["order"], doc["by"] = "other", "somebody"
	}
	for f := range doc {
		if rand.IntN(4) == 0 {
			delete(doc, f)
		}
	}
	return doc
}

// finishedWriteOn makes up a write of a document that is there as old, or nil if it is to be left alone.
func finishedWriteOn(path, id, uid string, old map[string]any) *finishedWrite {
	w := &finishedWrite{path: path, data: finishedWriteDoc(id, uid)}
	ops := []string{"create", "set", "merge"}
	if old != nil {
		ops = []string{"set", "merge", "update", "update", "delete"}
	}
	w.op = ops[rand.IntN(len(ops))]
	switch w.op {
	case "delete":
		w.data = nil
		return w
	case "merge", "update":
		w.mask = []string{}
		for f := range w.data {
			if rand.IntN(3) > 0 {
				w.mask = append(w.mask, f)
			}
		}
		if rand.IntN(4) == 0 && !slices.Contains(w.mask, "state") {
			delete(w.data, "state") // it is in the mask and not in the data, so it goes
			w.mask = append(w.mask, "state")
		}
		if len(w.mask) == 0 {
			w.data["n"], w.mask = "1", []string{"n"}
		}
		for f := range w.data {
			if !slices.Contains(w.mask, f) {
				delete(w.data, f)
			}
		}
	}
	if rand.IntN(3) == 0 && (w.mask == nil || !slices.Contains(w.mask, "total")) {
		w.add = map[string]int{"total": 1 + rand.IntN(2)}
	}
	return w
}

// Every rule about every kind of write of the two documents, in any order, is what Firestore says.
func TestFinishedWriteAnswers(t *testing.T) {
	d := newFinishedWriteDocs(t)
	var lines []string
	at := map[int]int{}
	for i, r := range finishedWriteRules {
		cond := strings.ReplaceAll(finishedWriteCond(r.rule), "/orders/", fmt.Sprintf("/orders%d/", i))
		lines = append(lines, fmt.Sprintf("match /orders%d/{id} {", i))
		switch rand.IntN(3) {
		case 0:
			lines = append(lines, "function done() { return "+cond+"; }")
			cond = "done()"
		case 1:
			if !strings.Contains(cond, "getAfter"+finishedWriteReceipt+".") {
				break
			}
			lines = append(lines, "function later(what) { return getAfter(/databases/$(database)/documents/$(what)/$(id)); }")
			cond = strings.ReplaceAll(cond, "getAfter"+finishedWriteReceipt+".", "later('receipts').")
		}
		lines = append(lines, "allow create, update, delete: if "+cond+";", "}")
		lines = strings.Split(strings.Join(lines, "\n"), "\n")
		at[i] = 4 + len(lines) - 2
	}
	d.use(append(lines, "match /receipts/{id} { allow write: if true; }")...)
	untold := map[int]bool{}
	for _, is := range d.res.Report.Issues {
		untold[is.Line] = true
	}
	kinds := map[bool]int{}
	for i, r := range finishedWriteRules {
		full := !untold[at[i]] && !untold[at[i]-1] // of the rule, or of the function before it
		if !full && !r.may {
			t.Errorf("%s isn't translated: %s", r.rule, d.res.Report.Markdown())
			return
		}
		coll := fmt.Sprintf("orders%d/", i)
		for range 14 {
			id, uid := d.id(), "u"+strconv.Itoa(rand.IntN(1e6))
			c := finishedWriteCase{id: id, uid: uid}
			if rand.IntN(2) == 0 {
				c.order = finishedWriteDoc(id, uid)
				d.store(coll+id, c.order)
			}
			if rand.IntN(2) == 0 {
				c.receipt = finishedWriteDoc(id, uid)
				d.store("receipts/"+id, c.receipt)
			}
			w := finishedWriteOn(coll+id, id, uid, c.order)
			ws := []finishedWrite{*w}
			c.orderNext, c.receiptNext = w.after(c.order), c.receipt
			if rand.IntN(4) > 0 {
				w := finishedWriteOn("receipts/"+id, id, uid, c.receipt)
				ws = append(ws, *w)
				c.receiptNext = w.after(c.receipt)
			}
			if rand.IntN(3) == 0 { // another receipt, which says something else
				ws = append(ws, finishedWrite{op: "create", path: "receipts/" + id + "x", data: finishedWriteDoc("other", uid)})
			}
			rand.Shuffle(len(ws), func(i, j int) { ws[i], ws[j] = ws[j], ws[i] })
			got, want := d.commit(&Claims{Sub: uid}, ws...), r.allow(c)
			if got && !want || want && !got && full {
				t.Errorf("if %s: allowed: %v, want %v as in Firestore, with the order %v and the receipt %v before, and the writes %+v", r.rule, got, want, c.order, c.receipt, ws)
			}
			kinds[want]++
		}
	}
	if kinds[true] < 100 || kinds[false] < 100 {
		t.Errorf("Firestore allows %d of these requests and refuses %d: too few to say something", kinds[true], kinds[false])
	}
}

// may asks for one write by itself, not in a batch.
func (d *finishedWriteDocs) may(who *Claims, method, name string, body map[string]any) bool {
	d.t.Helper()
	status, said := d.send(who, method, "/v1/documents/"+name, body)
	if status != http.StatusForbidden && status/100 != 2 {
		d.t.Fatalf("%s of %s with %v by %+v: %d %s", method, name, body, who, status, said)
	}
	return status/100 == 2
}

// has says if a document is there.
func (d *finishedWriteDocs) has(name string) bool {
	d.t.Helper()
	_, _, ok, err := d.api.Log.Latest(d.t.Context(), name)
	if err != nil {
		d.t.Fatal(err)
	}
	return ok
}

// An order may be created only together with its receipt, whichever way the two are written.
func TestFinishedWriteTogether(t *testing.T) {
	d := newFinishedWriteDocs(t)
	d.use(
		"function receipt(id) { return getAfter(/databases/$(database)/documents/receipts/$(id)).data; }",
		"match /orders/{id} { allow create, update: if receipt(id).order == id; allow delete: if !existsAfter(/databases/$(database)/documents/receipts/$(id)); }",
		"match /receipts/{id} { allow write: if true; }",
		"match /pairs/{id} { allow create: if getAfter(/databases/$(database)/documents/pairs/$(request.resource.data.other)).data.other == id; }",
		"match /members/{id} { allow create: if existsAfter(/databases/$(database)/documents/teams/$(id)/people/$(request.auth.uid)); }",
		"match /teams/{id}/people/{uid} { allow create: if existsAfter(/databases/$(database)/documents/members/$(id)) && uid == request.auth.uid; }",
		"match /moved/{id} { allow update: if getAfter(/databases/$(database)/documents/receipts/$(resource.data.receipt)).data.state == 'back'; }",
		"match /open/{id} { allow create: if getAfter(/databases/$(database)/documents/config/main).data.state != 'closed'; }",
		"match /own/{id} { allow delete: if !existsAfter(/databases/$(database)/documents/own/$(id)); allow create, update: if getAfter(/databases/$(database)/documents/own/$(id)).data.state == 'on'; }",
		"match /kept/{id} { allow delete: if existsAfter(/databases/$(database)/documents/kept/$(id)) || getAfter(/databases/$(database)/documents/kept/$(id)).data.state == 'on'; }",
		"match /config/{id} { allow write: if false; }",
		"match /count/{id} { allow create: if getAfter(/databases/$(database)/documents/count/$(id)).data.n == 2; allow update: if getAfter(/databases/$(database)/documents/count/$(id)).data.n == 5; }",
		"match /mine/{id} { allow get: if existsAfter(/databases/$(database)/documents/mine/$(id)) && getAfter(/databases/$(database)/documents/mine/$(id)).data.state == 'on'; }")
	d.whole()
	who := &Claims{Sub: "ann"}
	order := func(op, id string) finishedWrite {
		return finishedWrite{op: op, path: "orders/" + id, data: map[string]any{"total": 1}}
	}
	receipt := func(op, id, of string) finishedWrite {
		return finishedWrite{op: op, path: "receipts/" + id, data: map[string]any{"order": of, "state": "new"}}
	}
	gone := func(name string) finishedWrite { return finishedWrite{op: "delete", path: name} }
	some := func(op, name, field string, v any) finishedWrite {
		return finishedWrite{op: op, path: name, data: map[string]any{field: v}, mask: []string{field}}
	}
	type test struct {
		what   string
		stored map[string]map[string]any
		ws     []finishedWrite
		want   bool
	}
	var all []test
	for range 2 {
		id, other := d.id(), d.id()
		odd := "a b%&é '" + d.id()
		there := map[string]map[string]any{"receipts/" + id: {"order": id, "state": "new"}}
		for _, c := range []test{
			{"order and receipt", nil, []finishedWrite{order("create", id), receipt("create", id, id)}, true},
			{"set and merge", nil, []finishedWrite{order("set", id), some("merge", "receipts/"+id, "order", id)}, true},
			{"an id with odd characters", nil, []finishedWrite{order("create", odd), receipt("create", odd, odd)}, true},
			{"the order alone", nil, []finishedWrite{order("create", id)}, false},
			{"a receipt for another order", nil, []finishedWrite{order("create", id), receipt("create", id, other)}, false},
			{"another receipt", nil, []finishedWrite{order("create", id), receipt("create", other, id)}, false},
			{"a receipt from before", there, []finishedWrite{order("create", id)}, true},
			{"a receipt from before that goes", there, []finishedWrite{order("create", id), gone("receipts/" + id)}, false},
			{"a receipt from before that changes hands", there, []finishedWrite{order("create", id), some("update", "receipts/"+id, "order", other)}, false},
			{"another field of a receipt from before", there, []finishedWrite{order("create", id), some("update", "receipts/"+id, "state", "x")}, true},
			{"a receipt from before without the field", there, []finishedWrite{order("create", id), {op: "set", path: "receipts/" + id, data: map[string]any{"state": "x"}}}, false},
			{"a receipt from before, written as it is", there, []finishedWrite{order("create", id), receipt("set", id, id)}, true},
			{"two orders and their receipts", nil, []finishedWrite{order("create", id), order("create", other), receipt("create", id, id), receipt("create", other, other)}, true},
			{"two orders and one receipt", nil, []finishedWrite{order("create", id), order("create", other), receipt("create", id, id)}, false},
			{"two orders with each other's receipt", nil, []finishedWrite{order("create", id), order("create", other), receipt("create", id, other), receipt("create", other, id)}, false},
			{"each needs the other", nil, []finishedWrite{some("create", "pairs/"+id, "other", other), some("create", "pairs/"+other, "other", id)}, true},
			{"one needs another", nil, []finishedWrite{some("create", "pairs/"+id, "other", other)}, false},
			{"the other names somebody else", nil, []finishedWrite{some("create", "pairs/"+id, "other", other), some("create", "pairs/"+other, "other", other)}, false},
			{"a document further down, and one's own id", nil, []finishedWrite{some("create", "members/"+id, "n", "1"), some("create", "teams/"+id+"/people/ann", "n", "1")}, true},
			{"somebody else's id", nil, []finishedWrite{some("create", "members/"+id, "n", "1"), some("create", "teams/"+id+"/people/bob", "n", "1")}, false},
			{"the path is in the document from before", map[string]map[string]any{"moved/" + id: {"receipt": other}}, []finishedWrite{some("update", "moved/"+id, "receipt", id), receipt("create", id, id), some("create", "receipts/"+other, "state", "back")}, true},
			{"the path is in the document from before, not in the new one", map[string]map[string]any{"moved/" + id: {"receipt": other}}, []finishedWrite{some("update", "moved/"+id, "receipt", id), some("create", "receipts/"+id, "state", "back"), receipt("create", other, id)}, false},
			{"the server adds to a number", nil, []finishedWrite{{op: "create", path: "count/" + id, data: map[string]any{}, add: map[string]int{"n": 2}}}, true},
			{"the server adds something else to a number", nil, []finishedWrite{{op: "create", path: "count/" + id, data: map[string]any{}, add: map[string]int{"n": 3}}}, false},
			{"the server adds to a number that replaces another", map[string]map[string]any{"count/" + id: {"n": 3}}, []finishedWrite{{op: "set", path: "count/" + id, data: map[string]any{"n": 4}, add: map[string]int{"n": 1}}}, true},
			{"the server adds to a number from before", map[string]map[string]any{"count/" + id: {"n": 3}}, []finishedWrite{{op: "update", path: "count/" + id, data: map[string]any{"m": 1}, mask: []string{"m"}, add: map[string]int{"n": 2}}}, true},
		} {
			// The ids are made anew for each case.
			fresh := strings.NewReplacer(id, d.id()+"i", other, d.id()+"o")
			stored := map[string]map[string]any{}
			for name, doc := range c.stored {
				stored[fresh.Replace(name)] = finishedWriteFresh(doc, fresh)
			}
			var ws []finishedWrite
			for _, w := range c.ws {
				w.path, w.data = fresh.Replace(w.path), finishedWriteFresh(w.data, fresh)
				ws = append(ws, w)
			}
			all = append(all, test{c.what, stored, ws, c.want})
		}
	}
	for i, c := range all {
		for name, doc := range c.stored {
			d.store(name, doc)
		}
		if i%2 == 1 {
			slices.Reverse(c.ws)
		}
		who := who
		if strings.Contains(c.what, "receipt") && i%3 == 0 { // an agent has what the user has for whom it acts
			who = &Claims{Sub: "agent", Kind: "agent", ActOnBehalf: "ann", AgentRev: "r1"}
		}
		if got := d.commit(who, c.ws...); got != c.want {
			t.Errorf("%s: allowed %v, want %v as in Firestore (before: %v, writes: %+v)", c.what, got, c.want, c.stored, c.ws)
		}
		for _, w := range c.ws {
			if _, before := c.stored[w.path]; !before && d.has(w.path) != c.want {
				t.Errorf("%s: %s is there: %v, want %v", c.what, w.path, !c.want, c.want)
			}
		}
	}

	// By itself a write is all of its request.
	id := d.id()
	if d.may(who, http.MethodPost, "orders/"+id, map[string]any{}) {
		t.Error("an order alone, not in a batch, is created")
	}
	d.store("receipts/"+id, map[string]any{"order": id})
	if !d.may(who, http.MethodPost, "orders/"+id, map[string]any{}) || !d.may(who, http.MethodPatch, "orders/"+id, map[string]any{"n": 1}) {
		t.Error("an order whose receipt was there before isn't created and changed, not in a batch")
	}
	if d.may(who, http.MethodDelete, "orders/"+id, nil) {
		t.Error("an order whose receipt stays is deleted")
	}
	if !d.may(who, http.MethodDelete, "receipts/"+id, nil) || !d.may(who, http.MethodDelete, "orders/"+id, nil) {
		t.Error("an order whose receipt is gone isn't deleted")
	}
	// About the document itself.
	if d.may(who, http.MethodPost, "own/a", map[string]any{"state": "off"}) || !d.may(who, http.MethodPost, "own/a", map[string]any{"state": "on"}) {
		t.Error("a document that is created isn't as it will be")
	}
	if !d.may(who, http.MethodPatch, "own/a", map[string]any{"n": 1}) || d.may(who, http.MethodPatch, "own/a", map[string]any{"state": "off"}) {
		t.Error("a document that is changed isn't as it will be")
	}
	if !d.may(who, http.MethodDelete, "own/a", nil) {
		t.Error("a document that is deleted is still there afterwards")
	}
	d.store("kept/a", map[string]any{"state": "on"})
	if d.may(who, http.MethodDelete, "kept/a", nil) {
		t.Error("a document that is deleted is there afterwards, or has its fields")
	}
	// A document that nobody may write, with != as well.
	if d.may(who, http.MethodPost, "open/a", map[string]any{}) {
		t.Error("a field of a document that isn't there is different from a text")
	}
	for state, want := range map[string]bool{"closed": false, "on": true} {
		d.store("config/main", map[string]any{"state": state})
		if got := d.may(who, http.MethodPost, "open/"+state, map[string]any{}); got != want {
			t.Errorf("a document that the request doesn't write, with state %s: allowed %v, want %v", state, got, want)
		}
	}
	// A rule for reading sees the document as it is.
	for state, want := range map[string]bool{"on": true, "off": false} {
		doc := map[string]any{"state": state}
		d.store("mine/"+state, doc)
		res, rctx, err := d.res.Manifest.Request(firestore.Op{Path: "mine/" + state, Old: doc, UID: "ann"})
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.eng.Evaluate(t.Context(), rules.Request{Subject: rules.Ref{Type: "User", ID: "ann", Properties: map[string]any{"uid": "ann", "roles": []any{}, "emailVerified": true}}, Action: "get", Resource: res, Context: rctx})
		if err != nil || got.Allow != want {
			t.Errorf("reading a document with state %s: allowed %v, want %v (%v)", state, got.Allow, want, err)
		}
	}

	// What the server works out can't be sent along: every name in the imported files, in the document and as a claim.
	raw, err := json.Marshal(d.res.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	names := regexp.MustCompile(`"([^"\s]{1,60})"`).FindAllStringSubmatch(d.res.Schema+string(raw), -1)
	id = d.id()
	inner := map[string]any{"order": id, "receipts/" + id: map[string]any{"order": id}}
	for _, m := range names {
		inner[m[1]] = true
	}
	for _, v := range []any{true, id, inner} {
		doc := map[string]any{}
		for _, m := range names {
			doc[m[1]] = v
		}
		if status, said := d.send(&Claims{Sub: "ann", Custom: doc}, http.MethodPost, "/v1/documents/orders/"+id, doc); status/100 != 4 {
			t.Errorf("an order alone, with %v beside it: %d %s, want it refused", v, status, said)
		}
	}
}

func finishedWriteFresh(doc map[string]any, fresh *strings.Replacer) map[string]any {
	if doc == nil {
		return nil
	}
	out := map[string]any{}
	for f, v := range doc {
		if s, ok := v.(string); ok {
			v = fresh.Replace(s)
		}
		out[f] = v
	}
	return out
}

// Every use that can't be translated is reported with its line and allows nothing, and the rest of the file is imported.
func TestFinishedWriteReports(t *testing.T) {
	d := newFinishedWriteDocs(t)
	conds := []string{
		"getAfter().data.state == 'paid'",
		"getAfter(id).data.state != 'paid'",
		"getAfter('receipts/a').data.state != 'paid'",
		"getAfter" + finishedWriteReceipt,
		"existsAfter()",
		"existsAfter(id)",
		"existsAfter" + finishedWriteReceipt + " == 'yes'",
		"existsAfter(/databases/$(database)/documents/receipts)",
		"getAfter(/databases/$(database)/documents/receipts).data.state != 'paid'",
		"getAfter(/databases/other/documents/receipts/$(id)).data.state != 'paid'",
		"existsAfter(/receipts/$(id))",
	}
	var lines []string
	at := map[int]int{}
	for i, c := range conds {
		for range rand.IntN(3) {
			lines = append(lines, "// a line")
		}
		lines = append(lines, fmt.Sprintf("match /c%d/{id} {", i))
		at[i] = 4 + len(lines)
		lines = append(lines, "  allow create: if "+c+";", "}", fmt.Sprintf("match /or%d/{id} {", i),
			"  allow create: if request.resource.data.code == 'yes' || "+c+";", "}", fmt.Sprintf("match /not%d/{id} {", i),
			"  allow create: if !("+c+");", "}")
	}
	d.use(append(lines, "match /good/{id} { allow create: if existsAfter"+finishedWriteReceipt+" && getAfter"+finishedWriteReceipt+".data.state == 'paid'; }", "match /receipts/{id} { allow write: if true; }")...)
	reported := map[int]bool{}
	for _, is := range d.res.Report.Issues {
		if is.Severity != firestore.SevUntranslated || is.Msg == "" {
			t.Errorf("an issue that isn't about what wasn't translated: %+v", is)
		}
		reported[is.Line] = true
	}
	who := &Claims{Sub: "ann"}
	for i, c := range conds {
		for what, line := range map[string]int{"": at[i], " after a ||": at[i] + 3, " in a !": at[i] + 6} {
			if !reported[line] {
				t.Errorf("if %s%s: nothing is reported for line %d", c, what, line)
			}
			delete(reported, line)
		}
		for _, coll := range []string{"c", "or", "not"} {
			id := d.id()
			if d.commit(who, finishedWrite{op: "create", path: fmt.Sprintf("%s%d/%s", coll, i, id), data: map[string]any{"n": 1}}, finishedWrite{op: "create", path: "receipts/" + id, data: map[string]any{"state": "x"}}) {
				t.Errorf("if %s (%s%d): allowed, though it wasn't translated", c, coll, i)
			}
		}
		if !d.commit(who, finishedWrite{op: "create", path: fmt.Sprintf("or%d/%s", i, d.id()), data: map[string]any{"code": "yes"}}) {
			t.Errorf("request.resource.data.code == 'yes' || %s: the first half doesn't count", c)
		}
	}
	if len(reported) > 0 {
		t.Errorf("other lines are reported too: %v", reported)
	}
	if r, n := d.res.Report, len(conds); r.Allows != 3*n+2 || r.Translated != 2 || r.Partial != n || r.Dropped != 2*n {
		t.Errorf("the report counts %d rules, %d translated, %d in part and %d dropped, want %d, 2, %d and %d", r.Allows, r.Translated, r.Partial, r.Dropped, 3*n+2, n, 2*n)
	}
	for state, want := range map[string]bool{"paid": true, "open": false} {
		id := d.id()
		if got := d.commit(who, finishedWrite{op: "create", path: "good/" + id, data: map[string]any{"n": 1}}, finishedWrite{op: "create", path: "receipts/" + id, data: map[string]any{"state": state}}); got != want {
			t.Errorf("the rule after them, with a receipt that is %s: allowed %v, want %v", state, got, want)
		}
	}
}

func TestFinishedWriteDemo(t *testing.T) {
	d := newFinishedWriteDocs(t)
	rule := "getAfter(/databases/$(database)/documents/receipts/$(id)).data.order == id"
	d.use("match /orders/{id} { allow create: if "+rule+"; }", "match /receipts/{id} { allow write: if true; }")
	say := func(format string, args ...any) {
		if testing.Verbose() {
			fmt.Printf(format+"\n", args...)
		}
	}
	say("match /orders/{id}: allow create: if\n  %s;", rule)
	say("the import translates %d of %d rules", d.res.Report.Translated, d.res.Report.Allows)
	order := func(id string) finishedWrite {
		return finishedWrite{op: "create", path: "orders/" + id, data: map[string]any{"total": 5}}
	}
	receipt := func(id, of string) finishedWrite {
		return finishedWrite{op: "create", path: "receipts/" + id, data: map[string]any{"order": of}}
	}
	for _, c := range []struct {
		what string
		ws   []finishedWrite
		want bool
	}{
		{"order o1 and its receipt in one batch", []finishedWrite{order("o1"), receipt("o1", "o1")}, true},
		{"the same, the receipt first", []finishedWrite{receipt("o2", "o2"), order("o2")}, true},
		{"order o3 alone", []finishedWrite{order("o3")}, false},
		{"order o4 and a receipt for another order", []finishedWrite{order("o4"), receipt("o4", "o9")}, false},
	} {
		got := d.commit(&Claims{Sub: "ann"}, c.ws...)
		say("  %s: %s", c.what, map[bool]string{true: "written", false: "refused, and nothing is written"}[got])
		if got != c.want {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
	}
	d.whole()
}
