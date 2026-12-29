package flyerbase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// These tests run what docs/consistency-across-aggregates.md tells people to
// do, and hold it to the limits that it names. Change the two together.

// bankRules let anybody signed in do anything with accounts, and with the
// transfers and receipts below them: the tests are about consistency.
const bankRules = `@id("bank") permit (principal is User, action, resource);`

const bankSchema = `
entity User = { roles: Set<String>, emailVerified: Bool };
entity Collection;
entity Account in [Collection] = { balance?: Long };
type RequestContext = { now: datetime, updateMask?: Set<String>, limit?: Long };
action get, list, create, update, delete appliesTo {
  principal: [User], resource: [Account], context: RequestContext,
};
`

type bank struct {
	*flyerbase.Client
	url string
}

func openBank(t *testing.T, shards int) bank {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"bank.cedar": bankRules, "schema.cedarschema": bankSchema} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	url := emulator(t, "-rules", dir, "-types", "accounts=Account",
		"-shards", strconv.Itoa(shards))
	return bank{flyerbase.New(url, token("teller")), url}
}

// call sends a request as the guide shows it. The answer's fields are in out.
func (b bank) call(t *testing.T, method, path, body string) (status int, out map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, b.url+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := token("teller")(context.Background())
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	// The headers of a write that reacts to an event.
	if method == http.MethodPost && path == "/v1/batch" {
		req.Header.Set("Ce-Correlationid", "01JGUIDE")
		req.Header.Set("Ce-Causationid", "01JGUIDE")
		req.Header.Set("Ce-Hops", "0")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// open makes an account, and waits until every read sees it.
func (b bank) open(t *testing.T, id string, balance int) int64 {
	t.Helper()
	w, err := b.Doc("accounts/"+id).Create(context.Background(), flyerbase.Data{"balance": balance})
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := b.strong(t, "accounts/"+id); d == nil {
		t.Fatalf("a strong read right after a create doesn't see accounts/%s", id)
	}
	return w.Version
}

// strong reads one document with consistency=strong; nil if it isn't there.
func (b bank) strong(t *testing.T, path string) (data map[string]any, version int64) {
	t.Helper()
	st, out := b.call(t, "GET", "/v1/documents/"+path+"?consistency=strong", "")
	if st == http.StatusNotFound {
		return nil, 0
	}
	if st != http.StatusOK {
		t.Fatalf("GET %s: %d %v", path, st, out)
	}
	return out["data"].(map[string]any), int64(out["version"].(float64))
}

func (b bank) balance(t *testing.T, id string) float64 {
	t.Helper()
	d, _ := b.strong(t, "accounts/"+id)
	return d["balance"].(float64)
}

func TestGuideOneShard(t *testing.T) {
	b, ctx := openBank(t, 1), context.Background()
	b.open(t, "a", 100)
	b.open(t, "b", 0)

	// Decide from one aggregate, write two and a record of it.
	pay := func(amount int, between func()) (*flyerbase.CommitResult, int, error) {
		runs := 0
		res, err := b.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
			runs++
			from, err := tx.Get(ctx, b.Doc("accounts/a"))
			if err != nil {
				return err
			}
			to, err := tx.Get(ctx, b.Doc("accounts/b"))
			if err != nil {
				return err
			}
			if between != nil && runs == 1 {
				between()
			}
			if from.Data["balance"].(float64) < float64(amount) {
				return errors.New("not enough money")
			}
			tx.Update(b.Doc("accounts/a"), flyerbase.Data{"balance": from.Data["balance"].(float64) - float64(amount)})
			tx.Update(b.Doc("accounts/b"), flyerbase.Data{"balance": to.Data["balance"].(float64) + float64(amount)})
			return nil
		})
		return res, runs, err
	}
	res, _, err := pay(30, nil)
	if err != nil {
		t.Fatal(err)
	}

	// The highest version is good for a read of any document, and a query.
	var latest int64
	for _, w := range res.Writes {
		latest = max(latest, w.Version)
	}
	for id, want := range map[string]float64{"a": 70, "b": 30} {
		s, err := b.Doc("accounts/"+id).Get(ctx, flyerbase.MinVersion(latest))
		if err != nil || s.Data["balance"] != want {
			t.Fatalf("%s: %+v %v, want %v", id, s, err, want)
		}
	}
	page, err := b.Collection("accounts").Where(flyerbase.Where("balance", ">=", 30)).MinVersion(latest).Get(ctx)
	if err != nil || len(page.Documents) != 2 || page.ReadAt < latest {
		t.Fatalf("query at %d: %+v %v", latest, page, err)
	}
	// Ahead of the log there is no older answer, but a 503.
	if st, _ := b.call(t, "GET", fmt.Sprintf("/v1/documents/accounts/a?minVersion=%d", latest+1000), ""); st != http.StatusServiceUnavailable {
		t.Fatalf("a version that isn't there yet: %d, want 503", st)
	}

	// Strong: a write's version was never passed on.
	if _, err := b.Doc("accounts/a").Update(ctx, flyerbase.Data{"balance": 50}); err != nil {
		t.Fatal(err)
	}
	s, err := b.Doc("accounts/a").Get(ctx, flyerbase.Strong())
	if err != nil || s.Data["balance"] != 50.0 {
		t.Fatalf("strong read: %+v %v", s, err)
	}
	if _, err := b.Doc("accounts/a").Update(ctx, flyerbase.Data{"balance": 51}); err != nil {
		t.Fatal(err)
	}
	of51 := b.Collection("accounts").Where(flyerbase.Where("balance", "==", 51)).Strong()
	if page, err = of51.Get(ctx); err != nil || len(page.Documents) != 1 || page.Positions != nil {
		t.Fatalf("strong query: %+v %v", page, err)
	}
	if _, err := b.Doc("accounts/b").Update(ctx, flyerbase.Data{"balance": 51}); err != nil {
		t.Fatal(err)
	}
	if n, err := of51.Aggregate(ctx, flyerbase.Count("n")); err != nil || n.Values["n"] != int64(2) {
		t.Fatalf("strong count: %+v %v", n, err)
	}
	if _, err := b.Doc("accounts/b").Update(ctx, flyerbase.Data{"balance": 30}); err != nil {
		t.Fatal(err)
	}
	l := of51.Listen(ctx)
	defer l.Close()
	if v, err := l.Next(ctx); err != nil || len(v.Docs) != 1 {
		t.Fatalf("strong listener: %+v %v", v, err)
	}

	// Somebody else's write between the reads and the commit: it runs again.
	_, runs, err := pay(50, func() {
		if _, err := b.Doc("accounts/a").Update(ctx, flyerbase.Data{"balance": 20}); err != nil {
			t.Error(err)
		}
	})
	if err == nil || runs != 2 {
		t.Fatalf("%d runs, %v; want a second run that finds too little money", runs, err)
	}

	// Reads alone are checked by Check.
	runs = 0
	_, err = b.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
		runs++
		for _, id := range []string{"a", "b"} {
			if _, err := tx.Get(ctx, b.Doc("accounts/"+id)); err != nil {
				return err
			}
		}
		if runs == 1 {
			if _, err := b.Doc("accounts/b").Update(ctx, flyerbase.Data{"balance": 1}); err != nil {
				return err
			}
		}
		return tx.Check(ctx)
	})
	if err != nil || runs != 2 {
		t.Fatalf("check: %d runs, %v; want 2 runs", runs, err)
	}
}

// A query that a transaction bases itself on isn't checked at the commit. A
// document that every writer changes makes up for it.
func TestGuideQueryInATransaction(t *testing.T) {
	b, ctx := openBank(t, 1), context.Background()
	b.open(t, "a", 100)

	// Opens a transfer only if the account has none; meanwhile someone else does.
	openOne := func(id string, guard bool, meanwhile string) (runs int, err error) {
		add := func(c *flyerbase.Batch, id string) {
			c.Create(b.Doc("accounts/a/transfers/"+id), flyerbase.Data{"state": "open"})
			if guard {
				c.Update(b.Doc("accounts/a"), nil, flyerbase.With(flyerbase.Increment("transfersChanged", 1)))
			}
		}
		_, err = b.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
			runs++
			account, err := tx.Get(ctx, b.Doc("accounts/a"))
			if err != nil {
				return err
			}
			open, err := b.Collection("accounts/a/transfers").Where(flyerbase.Where("state", "==", "open")).
				MinVersion(account.Version).Get(ctx)
			if err != nil {
				return err
			}
			if len(open.Documents) > 0 {
				return errors.New("one is open")
			}
			if runs == 1 {
				other := b.Batch()
				add(other, meanwhile)
				if _, err := other.Commit(ctx); err != nil {
					return err
				}
			}
			add(&tx.Batch, id)
			return nil
		})
		return runs, err
	}
	count := func() int {
		st, out := b.call(t, "POST", "/v1/query", `{"collection": "accounts/a/transfers", "consistency": "strong"}`)
		if st != http.StatusOK {
			t.Fatalf("query: %d %v", st, out)
		}
		return len(out["documents"].([]any))
	}
	if runs, err := openOne("t1", false, "t2"); err != nil || runs != 1 || count() != 2 {
		t.Fatalf("without a guard: %d runs, %v, %d open; the guide says that both are written", runs, err, count())
	}
	for _, id := range []string{"t1", "t2"} {
		if _, err := b.Doc("accounts/a/transfers/" + id).Delete(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(); n != 0 {
		t.Fatalf("%d left", n)
	}
	if runs, err := openOne("t3", true, "t4"); err == nil || runs != 2 || count() != 1 {
		t.Fatalf("with a guard: %d runs, %v, %d open; want a second run that finds one", runs, err, count())
	}
}

// send is step 1 of the guide's saga.
func (b bank) send(t *testing.T, id, to string, amount int) {
	t.Helper()
	st, out := b.call(t, "POST", "/v1/batch", fmt.Sprintf(`{"writes": [
	  {"op": "update", "path": "accounts/a", "transforms": [{"field": "balance", "op": "increment", "value": %d}]},
	  {"op": "create", "path": "accounts/a/transfers/%s", "data": {"to": %q, "amount": %d, "state": "sending"}}]}`,
		-amount, id, to, amount))
	if st != http.StatusOK {
		t.Fatalf("send: %d %v", st, out)
	}
}

// receive is step 2: the other account decides once. It reports the decision.
func (b bank) receive(t *testing.T, id, to string, amount float64) bool {
	t.Helper()
	receipt := "accounts/" + to + "/received/" + id
	st, out := b.call(t, "POST", "/v1/batch", fmt.Sprintf(`{"writes": [
	  {"op": "create", "path": %q, "data": {"accepted": true}},
	  {"op": "update", "path": "accounts/%s", "transforms": [{"field": "balance", "op": "increment", "value": %v}]}]}`,
		receipt, to, amount))
	if st == http.StatusNotFound {
		st, out = b.call(t, "POST", "/v1/batch", fmt.Sprintf(`{"writes": [{"op": "create", "path": %q, "data": {"accepted": false}}]}`, receipt))
	}
	if st != http.StatusOK && st != http.StatusConflict {
		t.Fatalf("receive: %d %v", st, out)
	}
	d, _ := b.strong(t, receipt)
	return d["accepted"].(bool)
}

// finish is step 3: done, or the money goes back.
func (b bank) finish(t *testing.T, id string, version int64, amount float64, accepted bool) int {
	t.Helper()
	body := fmt.Sprintf(`{"writes": [{"op": "update", "path": "accounts/a/transfers/%s", "ifVersion": %d, "data": {"state": "done"}}]}`, id, version)
	if !accepted {
		body = fmt.Sprintf(`{"writes": [
		  {"op": "update", "path": "accounts/a/transfers/%s", "ifVersion": %d, "data": {"state": "returned"}},
		  {"op": "update", "path": "accounts/a", "transforms": [{"field": "balance", "op": "increment", "value": %v}]}]}`, id, version, amount)
	}
	st, out := b.call(t, "POST", "/v1/batch", body)
	if st != http.StatusOK && st != http.StatusConflict {
		t.Fatalf("finish: %d %v", st, out)
	}
	return st
}

// deliver is the function that the transfer's event triggers.
func (b bank) deliver(t *testing.T, id string) {
	t.Helper()
	d, version := b.strong(t, "accounts/a/transfers/"+id)
	if d["state"] != "sending" {
		return
	}
	amount := d["amount"].(float64)
	b.finish(t, id, version, amount, b.receive(t, id, d["to"].(string), amount))
}

func TestGuideSaga(t *testing.T) {
	for _, shards := range []int{1, 4} {
		t.Run(fmt.Sprintf("shards=%d", shards), func(t *testing.T) {
			b := openBank(t, shards)
			b.open(t, "a", 100)
			// With several shards, one of these is on another shard than a.
			others := []string{"b", "c", "d", "e", "f", "g"}
			for _, id := range others {
				b.open(t, id, 0)
			}
			for _, to := range others {
				id := "to-" + to
				b.send(t, id, to, 10)
				if got, there := b.balance(t, "a"), b.balance(t, to); got != 90 || there != 0 {
					t.Fatalf("on its way to %s: a has %v and %s has %v, want 90 and 0", to, got, to, there)
				}
				// The first delivery stops after step 2, and it comes twice more.
				if !b.receive(t, id, to, 10) {
					t.Fatalf("%s refused", to)
				}
				b.deliver(t, id)
				b.deliver(t, id)
				if got := b.balance(t, to); got != 10 {
					t.Fatalf("%s has %v, want 10", to, got)
				}
				if d, _ := b.strong(t, "accounts/a/transfers/"+id); d["state"] != "done" {
					t.Fatalf("transfer %v", d)
				}
				if _, err := b.Doc("accounts/a").Update(context.Background(), flyerbase.Data{"balance": 100}); err != nil {
					t.Fatal(err)
				}
			}

			// Nobody is there: the money comes back, once.
			b.send(t, "lost", "z", 10)
			_, version := b.strong(t, "accounts/a/transfers/lost")
			if b.receive(t, "lost", "z", 10) {
				t.Fatal("an account that isn't there took money")
			}
			// It is opened now, and another delivery must not decide anew.
			b.open(t, "z", 0)
			b.deliver(t, "lost")
			if st := b.finish(t, "lost", version, 10, false); st != http.StatusConflict {
				t.Fatalf("finished twice: %d", st)
			}
			if a, z := b.balance(t, "a"), b.balance(t, "z"); a != 100 || z != 0 {
				t.Fatalf("a has %v and z has %v, want 100 and 0", a, z)
			}
		})
	}
}

func TestGuideSeveralShards(t *testing.T) {
	b, ctx := openBank(t, 4), context.Background()
	va := b.open(t, "a", 100)
	other, vo := "", int64(0)
	for _, id := range []string{"b", "c", "d", "e", "f", "g", "h", "i"} {
		if v := b.open(t, id, 0); v%4 != va%4 {
			other, vo = "accounts/"+id, v
		}
	}
	if other == "" {
		t.Fatal("no account on another shard")
	}
	_, err := b.Batch().Update(b.Doc("accounts/a"), flyerbase.Data{"balance": 1}).
		Update(b.Doc(other), flyerbase.Data{"balance": 1}).Commit(ctx)
	var fe *flyerbase.Error
	if !errors.As(err, &fe) || fe.Status != http.StatusBadRequest {
		t.Fatalf("a batch across shards: %v, want 400", err)
	}
	// Reads across shards can be checked together.
	reads := func(o int64) string {
		return fmt.Sprintf(`{"reads": [{"path": "accounts/a", "version": %d}, {"path": %q, "version": %d}], "writes": []}`, va, other, o)
	}
	if st, out := b.call(t, "POST", "/v1/transactions/commit", reads(vo)); st != http.StatusOK {
		t.Fatalf("check across shards: %d %v", st, out)
	}
	w, err := b.Doc(other).Update(ctx, flyerbase.Data{"balance": 5})
	if err != nil {
		t.Fatal(err)
	}
	if st, out := b.call(t, "POST", "/v1/transactions/commit", reads(vo)); st != http.StatusConflict || out["path"] != other || int64(out["version"].(float64)) != w.Version {
		t.Fatalf("check after a change: %d %v, want a 409 that names it", st, out)
	}
	// Strong waits for every shard.
	page, err := b.Collection("accounts").Strong().Get(ctx)
	if err != nil || len(page.Documents) != 9 {
		t.Fatalf("strong query: %+v %v", page, err)
	}
	// Its positions have every write, each on its shard.
	if len(page.Positions) != 4 || page.ReadAt != slices.Min(page.Positions)*4 {
		t.Fatalf("positions %v and readAt %d", page.Positions, page.ReadAt)
	}
	for _, v := range []int64{va, w.Version} {
		if page.Positions[v%4] < v/4 {
			t.Errorf("positions %v don't have version %d", page.Positions, v)
		}
	}
	n, err := b.Collection("accounts").MinPositions(page.Positions).Aggregate(ctx, flyerbase.Count("n"))
	if err != nil || n.Values["n"] != int64(9) || !slices.Equal(n.Positions, page.Positions) {
		t.Fatalf("count at %v: %+v %v", page.Positions, n, err)
	}
	// A later page waits for all shards of the page before it.
	asked := &queryBodies{}
	db := flyerbase.New(b.url, token("teller"), flyerbase.WithHTTPClient(&http.Client{Transport: asked}))
	all, err := db.Collection("accounts").Limit(4).Strong().All(ctx)
	if err != nil || len(all) != 9 || len(asked.sent) != 3 {
		t.Fatalf("%d documents in %d pages, %v", len(all), len(asked.sent), err)
	}
	for i, q := range asked.sent {
		if first := i == 0; (q.Consistency == "strong") != first || slices.Equal(q.MinPositions, page.Positions) == first {
			t.Errorf("page %d asked for %+v", i, q)
		}
	}
	// A position that a shard isn't at yet is a 503.
	ahead := slices.Clone(page.Positions)
	ahead[3] += 1000
	if _, err := b.Collection("accounts").MinPositions(ahead).Get(ctx); !errors.As(err, &fe) || fe.Status != http.StatusServiceUnavailable {
		t.Errorf("positions ahead of the log: %v, want 503", err)
	}
	if _, err := b.Collection("accounts").MinPositions([]int64{1}).Get(ctx); !errors.As(err, &fe) || fe.Status != http.StatusBadRequest {
		t.Errorf("one position for four shards: %v, want 400", err)
	}
}

// queryBodies keeps what each query asked to wait for.
type queryBodies struct {
	sent []struct {
		Consistency  string
		MinPositions []int64
	}
}

func (q *queryBodies) RoundTrip(r *http.Request) (*http.Response, error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	q.sent = append(q.sent, struct {
		Consistency  string
		MinPositions []int64
	}{})
	if err := json.Unmarshal(b, &q.sent[len(q.sent)-1]); err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	return http.DefaultTransport.RoundTrip(r)
}
