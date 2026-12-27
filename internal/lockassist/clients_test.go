package lockassist

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/desk/desktest"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/mcpclient"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/problems"
)

var (
	olivia    = caller.Claims{Sub: "olivia", Roles: []string{"problem-owner"}}
	planner   = caller.Claims{Sub: "roadmap-planner", Kind: "agent", AgentRev: "claude-roadmap-planner-1", Scope: "problems:read problems:spec problems:plan"}
	assistant = caller.Claims{Sub: "lock-assistant", Kind: "agent", AgentRev: "gemini-lock-assistant-1", Scope: "problems:read problems:review"}
	deskToken = caller.Claims{Sub: "flyerbase-desk", Kind: "workload", Roles: []string{"desk"}}
	theirs    = caller.Claims{Sub: "flyerbase-checker", Kind: "workload", Roles: []string{"checker"}}
)

const problemFile = `apiVersion: flyerbase.dev/v1alpha1
kind: Problem
metadata:
  name: p1
spec:
  title: Double
  visibility: public
  houseAgents: [roadmap-planner, lock-assistant]
`

// claimed sends claims that the test's servers trust without a signature.
type claimed struct{ c caller.Claims }

func (t claimed) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := json.Marshal(t.c)
	r = r.Clone(r.Context())
	r.Header.Set(dataapi.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	return http.DefaultTransport.RoundTrip(r)
}

func as(url string, c caller.Claims) desk.Client {
	return desk.Client{URL: url, HTTP: &http.Client{Transport: claimed{c}}}
}

// tokens gives the assistant its token.
type tokens struct{ err error }

func (t tokens) For(_ context.Context, trigger *event.Event, onBehalfOf bool) (agent.Credentials, error) {
	if trigger != nil || onBehalfOf {
		return nil, errors.New("the assistant acts for nobody")
	}
	return agent.Bearer("assistant-token"), t.err
}

// gateway serves a scripted model as the model gateway does.
func gateway(t *testing.T, s *script) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/complete" || r.Header.Get("Authorization") != "Bearer assistant-token" {
			http.Error(w, `{"error": "who is asking?"}`, http.StatusUnauthorized)
			return
		}
		var req modelgw.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res, err := s.Complete(r.Context(), req)
		if err != nil {
			http.Error(w, `{"error": "model provider failed"}`, http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// The whole way to a lock, with everything real but the model: a person
// opens a problem, a house agent publishes a task, the assistant attacks
// its spec over MCP, the checker writes the card from that attack, and the
// owner locks the spec.
func TestFromRepositoryToLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url := desktest.DataAPI(t)
	d := &desk.Desk{Data: as(url, deskToken)}
	srv := httptest.NewServer((&desk.Server{Desk: d, DataURL: url, Auth: caller.Authenticator{TrustPayloadHeader: true}, Version: "test"}).Handler())
	t.Cleanup(srv.Close)
	if _, err := d.Open(ctx, as(url, olivia), "olivia", problemFile, false); err != nil {
		t.Fatal(err)
	}
	publish := func(body string) desk.Published {
		t.Helper()
		p, err := d.Publish(ctx, as(url, planner), desk.Caller{Agent: planner.Sub, Model: planner.AgentRev}, desk.PublishIn{Problem: "p1", Spec: body, Files: map[string]string{"tests/double_test.go": lockedTest}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	spec := publish(specBody("t1"))

	model := &script{answers: []any{stub + broken + fine, writes("plus-two", "other", "func Double(n int) int { return n + 2 }") + fine}}
	repo := newRepo(t)
	mcp := MCPDesk{Server: &mcpclient.Server{Endpoint: srv.URL, HTTP: &http.Client{Transport: claimed{assistant}}, Client: "lock-assistant"}}
	t.Cleanup(mcp.Server.Close)
	a := &Assistant{Desk: mcp, Model: GatewayModel{Gateway: agent.Gateway{URL: gateway(t, model)}, Tokens: tokens{}},
		Runner: checker.Local{Checker: problems.Checker{TempDir: t.TempDir()}}, Repo: repo, Problems: []string{"p1"}, ModelName: "lock-assistant",
		TempDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if n, err := a.Once(ctx); n != 1 || err != nil {
		t.Fatalf("Once: %d, %v", n, err)
	}
	if first := model.said(0); !strings.Contains(first, "<spec-review nonce=") || !strings.Contains(first, "- twice: Double(n) is 2n.") || !strings.Contains(first, "func TestDouble(") {
		t.Errorf("the model wasn't shown the spec as the desk gives it:\n%s", first)
	}

	if st, err := d.Status(ctx, as(url, olivia), desk.Caller{Person: "olivia"}, "p1"); err != nil || st.Tokens != 3000 || st.Untold != 0 {
		t.Errorf("after two answers of 1500 tokens the problem has spent %d, and %d didn't say, %v", st.Tokens, st.Untold, err)
	}

	w := &checker.Worker{Data: as(url, theirs), Repo: &checker.Repo{URL: repo.URL, Remote: repo.Remote, Dir: filepath.Join(t.TempDir(), "mirror")},
		Specs: checker.Local{Checker: problems.Checker{TempDir: t.TempDir()}}, Problems: []string{"p1"}, TempDir: t.TempDir(), Log: a.Log}
	if n, err := w.Cards(ctx); n != 1 || err != nil {
		t.Fatalf("Cards: %d, %v", n, err)
	}
	q, err := d.Locks(ctx, as(url, olivia), "olivia", "p1")
	if err != nil || len(q.Cards) != 1 || q.Cards[0].State != "ready" || q.Cards[0].Spec != spec.Spec {
		t.Fatalf("the queue: %+v, %v", q, err)
	}
	v, err := d.Card(ctx, as(url, olivia), "olivia", q.Cards[0].Card)
	if err != nil {
		t.Fatal(err)
	}
	card := v.Body
	var fakes []string
	for _, f := range card.Fakes {
		if !f.Caught || f.Untested {
			t.Errorf("fake %+v", f)
		}
		fakes = append(fakes, f.Name)
	}
	if len(card.Assistants) != 1 || card.Assistants[0].Model != assistant.AgentRev || !slices.Equal(fakes, []string{"stub", "plus-two"}) {
		t.Errorf("the card has fakes %v, and assistants %+v", fakes, card.Assistants)
	}
	c, err := d.Confirm(ctx, as(url, olivia), "olivia", "p1", []desk.Confirmation{{Card: q.Cards[0].Card, CardHash: q.Cards[0].Hash}}, "")
	if err != nil || len(c.Locks) != 1 {
		t.Fatalf("Confirm: %+v, %v", c, err)
	}

	// Nothing else waits for the assistant, and the desk's no is a no. What
	// the owner writes to it, nobody has read then: its model never sees it.
	owner := desk.Caller{Person: "olivia"}
	st, err := d.Status(ctx, as(url, olivia), owner, "p1")
	if err != nil || len(st.Agents) != 1 || st.Agents[0].Agent != assistant.Sub {
		t.Fatalf("the problem's agents: %+v, %v", st.Agents, err)
	}
	if _, err := d.Say(ctx, owner, "p1", desk.Saying{Text: "Try a stub first.", To: st.Agents[0].ID}); err != nil {
		t.Fatal(err)
	}
	if n, err := a.Once(ctx); n != 0 || err != nil || len(model.asked) != 2 {
		t.Errorf("Once with nothing left: %d, %v after %d calls", n, err, len(model.asked))
	}
	if st, err = d.Status(ctx, as(url, olivia), owner, "p1"); err != nil || len(st.Notes) != 1 || !st.Notes[0].Read.IsZero() {
		t.Errorf("what the owner wrote to the assistant: %+v, %v", st.Notes, err)
	}
	if _, err := mcp.ReviewNext(ctx, "p1", nil); !errors.Is(err, desk.ErrNoReview) || err.Error() != "no spec waits for a lock assistant on problem p1" {
		t.Errorf("ReviewNext: %v", err)
	}
	if _, err := mcp.Attack(ctx, desk.AttackIn{Problem: "p1", Spec: spec.Spec}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "the desk refused: bad attack: it has 0 fakes") {
		t.Errorf("Attack: %v", err)
	}
	next := publish(specBody("t1") + "# v2\n")
	if out, err := mcp.ReviewNext(ctx, "p1", nil); err != nil || out.Review.Spec != next.Spec || out.Review.Family != "google" {
		t.Errorf("ReviewNext: %+v, %v", out.Review, err)
	}
	if _, err := mcp.ReviewNext(ctx, "p1", []string{next.Spec}); !errors.Is(err, desk.ErrNoReview) || !strings.HasSuffix(err.Error(), "but the 1 you skipped") {
		t.Errorf("ReviewNext past the only spec: %v", err)
	}
}

// A hole in a spec's tests, from the attack that finds it to the version
// that closes it, with everything real but the model: a version that still
// has it costs no tokens, and the card of the one that doesn't says so.
func TestFromHoleToStrongerTests(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	url := desktest.DataAPI(t)
	d := &desk.Desk{Data: as(url, deskToken)}
	srv := httptest.NewServer((&desk.Server{Desk: d, DataURL: url, Auth: caller.Authenticator{TrustPayloadHeader: true}, Version: "test"}).Handler())
	t.Cleanup(srv.Close)
	if _, err := d.Open(ctx, as(url, olivia), "olivia", problemFile, false); err != nil {
		t.Fatal(err)
	}
	model := &script{}
	repo := newRepo(t)
	mcp := MCPDesk{Server: &mcpclient.Server{Endpoint: srv.URL, HTTP: &http.Client{Transport: claimed{assistant}}, Client: "lock-assistant"}}
	t.Cleanup(mcp.Server.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := &Assistant{Desk: mcp, Model: GatewayModel{Gateway: agent.Gateway{URL: gateway(t, model)}, Tokens: tokens{}},
		Runner: checker.Local{Checker: problems.Checker{TempDir: t.TempDir()}}, Repo: repo, Problems: []string{"p1"}, ModelName: "lock-assistant",
		TempDir: t.TempDir(), Log: log}
	w := &checker.Worker{Data: as(url, theirs), Repo: &checker.Repo{URL: repo.URL, Remote: repo.Remote, Dir: filepath.Join(t.TempDir(), "mirror")},
		Specs: checker.Local{Checker: problems.Checker{TempDir: t.TempDir()}}, Problems: []string{"p1"}, TempDir: t.TempDir(), Log: log}

	// round publishes a version of the spec, has it attacked and checked, and
	// returns the queue's card.
	round := func(body, test string, answers ...any) (string, desk.QueueCard) {
		t.Helper()
		p, err := d.Publish(ctx, as(url, planner), desk.Caller{Agent: planner.Sub, Model: planner.AgentRev}, desk.PublishIn{Problem: "p1", Spec: body, Files: map[string]string{"tests/double_test.go": test}})
		if err != nil {
			t.Fatal(err)
		}
		model.answers, model.asked = answers, nil
		if n, err := a.Once(ctx); n != 1 || err != nil || len(model.asked) != len(answers) {
			t.Fatalf("Once: %d, %v after %d calls; want %d calls", n, err, len(model.asked), len(answers))
		}
		if n, err := w.Cards(ctx); n != 1 || err != nil {
			t.Fatalf("Cards: %d, %v", n, err)
		}
		q, err := d.Locks(ctx, as(url, olivia), "olivia", "p1")
		if err != nil || len(q.Cards) != 1 || q.Cards[0].Spec != p.Spec {
			t.Fatalf("the queue: %+v, %v", q, err)
		}
		return p.Spec, q.Cards[0]
	}

	first, card := round(specBody("t1"), lockedTest, answersAll+fine)
	if card.State != desk.CardBlocked || card.Earlier != nil {
		t.Fatalf("the first version: %+v", card)
	}
	_, card = round(specBody("t1")+"# the same tests\n", lockedTest)
	if want := []desk.EarlierFake{{Name: "answers", Spec: first, Now: desk.EarlierPasses}}; card.State != desk.CardBlocked || !slices.Equal(card.Earlier, want) {
		t.Fatalf("a version with the same hole: %+v, want %+v", card, want)
	}
	second := card.Spec

	stronger := strings.Replace(lockedTest, "{2, 3}", "{2, 3, 5}", 1)
	body := strings.Replace(specBody("t1"), sum(lockedTest), sum(stronger), 1)
	_, card = round(body, stronger, stub+fine, broken+fine)
	if said := model.said(0); !strings.Contains(said, "\nFake answers (hard-coded), written for an earlier version of this spec, which this one has to catch:\ndiff --git a/calc/double.go b/calc/double.go\n") ||
		!strings.Contains(said, "\nanswers (hard-coded): caught: ./calc TestDouble failed\n") {
		t.Errorf("the model wasn't told of the earlier fake:\n%s", said)
	}
	if want := []desk.EarlierFake{{Name: "answers", Spec: second, Now: desk.EarlierCaught}}; card.State != desk.CardReady || !slices.Equal(card.Earlier, want) {
		t.Fatalf("a version without the hole: %+v, want %+v", card, want)
	}
}

// An older desk doesn't take what an attack took, and gets the attack all the same. Once
// a problem's tokens are spent, there is nothing to do.
func TestDeskAnswers(t *testing.T) {
	t.Parallel()
	type olderIn struct {
		Problem string                `json:"problem"`
		Spec    string                `json:"spec"`
		Fakes   []problems.AttackFake `json:"fakes"`
	}
	var got []string
	older := mcp.NewServer(&mcp.Implementation{Name: "desk"}, nil)
	mcp.AddTool(older, &mcp.Tool{Name: desk.ToolAttack}, func(_ context.Context, _ *mcp.CallToolRequest, in olderIn) (*mcp.CallToolResult, problems.AttackRecord, error) {
		got = append(got, in.Problem+" "+in.Spec)
		if in.Spec == "s2" {
			return nil, problems.AttackRecord{}, errors.New("spec s2 isn't the newest version of task t1")
		}
		return nil, problems.AttackRecord{ID: in.Spec + "-1"}, nil
	})
	mcp.AddTool(older, &mcp.Tool{Name: desk.ToolReviewNext}, func(context.Context, *mcp.CallToolRequest, desk.ReviewIn) (*mcp.CallToolResult, desk.ReviewOut, error) {
		return nil, desk.ReviewOut{}, fmt.Errorf("%w: problem p1 has spent 10 of its 10 tokens", desk.ErrOverBudget)
	})
	today := mcp.NewServer(&mcp.Implementation{Name: "desk"}, nil)
	mcp.AddTool(today, &mcp.Tool{Name: desk.ToolAttack}, func(_ context.Context, _ *mcp.CallToolRequest, in desk.AttackIn) (*mcp.CallToolResult, problems.AttackRecord, error) {
		got = append(got, fmt.Sprintf("%s %s with %d tokens", in.Problem, in.Spec, in.Tokens))
		return nil, problems.AttackRecord{}, errors.New("spec s2 isn't the newest version of task t1")
	})
	serves := func(desk *mcp.Server) MCPDesk {
		srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return desk }, nil))
		t.Cleanup(srv.Close)
		d := MCPDesk{Server: &mcpclient.Server{Endpoint: srv.URL}}
		t.Cleanup(d.Server.Close)
		return d
	}
	d, now := serves(older), serves(today)
	ctx := context.Background()
	fakes := []problems.AttackFake{{Name: "stub", Kind: problems.FakeStub, Patch: "diff"}}
	if rec, err := d.Attack(ctx, desk.AttackIn{Problem: "p1", Spec: "s1", Fakes: fakes, Tokens: 1500}); err != nil || rec.ID != "s1-1" {
		t.Errorf("Attack: %+v, %v", rec, err)
	}
	for _, d := range []MCPDesk{d, now} {
		if _, err := d.Attack(ctx, desk.AttackIn{Problem: "p1", Spec: "s2", Fakes: fakes, Tokens: 1500}); !errors.Is(err, ErrRefused) || !strings.HasSuffix(err.Error(), "spec s2 isn't the newest version of task t1") {
			t.Errorf("an attack that it refuses for another reason: %v", err)
		}
	}
	if want := []string{"p1 s1", "p1 s2", "p1 s2 with 1500 tokens"}; !slices.Equal(got, want) {
		t.Errorf("it took %+v, want %+v", got, want)
	}
	if _, err := d.ReviewNext(ctx, "p1", nil); !errors.Is(err, desk.ErrOverBudget) || errors.Is(err, ErrRefused) || err.Error() != "over budget: problem p1 has spent 10 of its 10 tokens" {
		t.Errorf("ReviewNext: %v", err)
	}
}

// Trouble on the way to the desk or the gateway isn't their answer.
func TestClientsInTrouble(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	mcp := MCPDesk{Server: &mcpclient.Server{Endpoint: gone.URL}}
	if _, err := mcp.ReviewNext(ctx, "p1", nil); err == nil || errors.Is(err, desk.ErrNoReview) || errors.Is(err, ErrRefused) {
		t.Errorf("a desk that is down: %v", err)
	}
	if _, err := mcp.Attack(ctx, desk.AttackIn{}); err == nil || errors.Is(err, ErrRefused) {
		t.Errorf("a desk that is down: %v", err)
	}
	url := gateway(t, &script{answers: []any{"hello"}})
	if res, err := (GatewayModel{Gateway: agent.Gateway{URL: url}, Tokens: tokens{}}).Complete(ctx, modelgw.Request{}); err != nil || res.Content[0].Text != "hello" {
		t.Errorf("Complete: %+v, %v", res, err)
	}
	if _, err := (GatewayModel{Gateway: agent.Gateway{URL: url}, Tokens: tokens{}}).Complete(ctx, modelgw.Request{}); agent.StatusOf(err) != 502 {
		t.Errorf("a provider that is down: %v", err)
	}
	if _, err := (GatewayModel{Gateway: agent.Gateway{URL: url}, Tokens: tokens{errors.New("no token today")}}).Complete(ctx, modelgw.Request{}); err == nil || err.Error() != "the assistant's token: no token today" {
		t.Errorf("no token: %v", err)
	}
}
