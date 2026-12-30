package dataapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	cedar "github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// asked counts what a page costs: calls to the rules service, and documents
// that it reads for get() and exists().
type asked struct {
	calls, loads atomic.Int64
	broken       atomic.Bool
}

type countingLoader struct {
	rules.Loader
	n *atomic.Int64
}

func (l countingLoader) Load(ctx context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
	if uid.Type != "Collection" {
		l.n.Add(1)
	}
	return l.Loader.Load(ctx, uid)
}

func pageRules(t testing.TB, src string) (*API, *rules.Engine, *asked) {
	t.Helper()
	rs, dir := importedSet(t, src)
	a, eng := changingRules(t, rs, dir)
	var n asked
	eng.Loader = countingLoader{eng.Loader, &n.loads}
	h := rules.Handler(eng)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/access/v1/evaluation") {
			if n.calls.Add(1) > 1 && n.broken.Load() {
				http.Error(w, "broken", http.StatusInternalServerError)
				return
			}
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c := &rules.Client{BaseURL: srv.URL}
	a.Rules, a.Manifests.source = c, c
	return a, eng, &n
}

// lookups is a rule that looks up n documents and lets through whoever is in
// all of them, if the document isn't hidden.
func lookups(n int) string {
	cond := "resource.data.hidden == false"
	for i := range n {
		cond += fmt.Sprintf(" && get(/databases/$(db)/documents/teams/%s).data.who == request.auth.uid", []string{"editors", "second", "third"}[i])
	}
	return `service cloud.firestore { match /databases/{db}/documents {
  match /pages/{id} { allow read: if ` + cond + `; }
  match /{path=**}/pages/{id} { allow list: if ` + cond + `; }
} }`
}

func page(n int) []projection.Doc {
	docs := make([]projection.Doc, n)
	for i := range docs {
		docs[i] = projection.Doc{Path: fmt.Sprintf("pages/p%d", i), Data: map[string]any{
			"title": "A page of the handbook", "hidden": i%7 == 3, "words": i, "tags": []any{"a", "b"},
		}}
	}
	return docs
}

func TestPageUnderImportedRulesTakesFewCalls(t *testing.T) {
	a, _, n := pageRules(t, lookups(1))
	ed, docs := user("ed"), page(1000)
	for _, group := range []string{"", "pages"} {
		n.calls.Store(0)
		n.loads.Store(0)
		may, err := a.mayList(t.Context(), ed, group, docs, nil)
		if err != nil {
			t.Fatal(err)
		}
		if calls, loads := n.calls.Load(), n.loads.Load(); calls != 4 || loads != 4 {
			t.Errorf("group %q: 1000 documents took %d calls that read %d documents, not 4 and 4", group, calls, loads)
		}
		for i, d := range docs[:40] {
			_, err := a.decideList(t.Context(), ed, group, d.Path, d.Data, nil)
			if alone := err == nil; alone != may[i] || may[i] != (i%7 != 3) {
				t.Errorf("group %q, %s: %v in the page, %v alone", group, d.Path, may[i], alone)
			}
		}
	}
	if may, err := a.mayList(t.Context(), user("ada"), "", docs, nil); err != nil || slices.Contains(may, true) {
		t.Errorf("somebody else sees a page: %v", err)
	}
	// An agent for ed is asked about twice: for itself, and for ed.
	n.calls.Store(0)
	agent := Principal{AuthType: "agent", ID: "helper", OnBehalfOf: "ed", Hops: 1}
	may, err := a.mayList(t.Context(), agent, "", docs, nil)
	if err != nil || n.calls.Load() > 8 || may[0] == false || may[3] {
		t.Errorf("an agent: %v, %d calls", err, n.calls.Load())
	}
}

func TestPageIsRefusedIfPartOfItCannotBeAsked(t *testing.T) {
	a, _, n := pageRules(t, lookups(1))
	n.broken.Store(true)
	if may, err := a.mayList(t.Context(), user("ed"), "", page(600), nil); err == nil || errors.Is(err, ErrDenied) || may != nil {
		t.Errorf("the second batch failed, and the page is %d documents, %v", len(may), err)
	}
}

// In a canary by the document, one page is decided by two rulesets.
func TestPageDecidedByTwoRulesets(t *testing.T) {
	a, eng, _ := pageRules(t, lookups(1))
	src := strings.ReplaceAll(lookups(1), "hidden == false", "hidden == true")
	two, _ := importedSet(t, strings.Replace(src, "  match /pages", "  match /a/{id} { allow read: if get(/databases/$(db)/documents/teams/admins).data.who == 'x'; }\n  match /pages", 1))
	if two.ManifestID == eng.RuleSet().ManifestID {
		t.Fatal("the manifests are the same")
	}
	eng.Stage("r", two, rollout.Traffic{Stable: eng.RuleSet().Revision, Cohorts: []rollout.Cohort{{Attribute: "resource.id", Values: []string{"p3", "p4"}}}})
	may, err := a.mayList(t.Context(), user("ed"), "", page(8), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []bool{true, true, true, true, false, true, true, true}; !slices.Equal(may, want) {
		t.Errorf("%v, not %v", may, want)
	}
}

func BenchmarkPageUnderImportedRules(b *testing.B) {
	for _, looked := range []int{0, 1, 3} {
		a, _, _ := pageRules(b, lookups(looked))
		for _, size := range []int{20, 100, 1000} {
			b.Run(fmt.Sprintf("lookups=%d/docs=%d", looked, size), func(b *testing.B) {
				docs, took := page(size), []time.Duration{}
				for b.Loop() {
					start := time.Now()
					if _, err := a.mayList(b.Context(), user("ed"), "", docs, nil); err != nil {
						b.Fatal(err)
					}
					took = append(took, time.Since(start))
				}
				slices.Sort(took)
				b.ReportMetric(float64(took[len(took)/2].Microseconds())/1000, "p50-ms")
				b.ReportMetric(float64(took[len(took)*99/100].Microseconds())/1000, "p99-ms")
			})
		}
	}
}
