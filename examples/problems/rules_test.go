// Package problems holds the documents and rules for shared problems
// (epic #337, issue #341). These tests prove each rule with cases it
// allows and cases it denies.
package problems

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// seen collects the rules that decided some case. TestMain fails the run
// if a rule in rules/ decided none, so no rule goes untested.
var seen = map[string]bool{}

func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 && flag.Lookup("test.run").Value.String() == "" {
		if missing := untested(); len(missing) > 0 {
			fmt.Println("rules no case exercises:", missing)
			code = 1
		}
	}
	os.Exit(code)
}

func untested() []string {
	var out []string
	files, _ := os.ReadDir("rules")
	id := regexp.MustCompile(`@id\("([^"]+)"\)`)
	for _, f := range files {
		b, _ := os.ReadFile("rules/" + f.Name())
		for _, m := range id.FindAllStringSubmatch(string(b), -1) {
			if !seen[m[1]] {
				out = append(out, m[1])
			}
		}
	}
	return out
}

func uid(typ, id string) types.EntityUID {
	return types.NewEntityUID(types.EntityType(typ), types.String(id))
}

func coll(name string) []types.EntityUID { return []types.EntityUID{uid("Collection", name)} }

func engine(t *testing.T) *rules.Engine {
	t.Helper()
	rs, err := rules.LoadDir("rules")
	if err != nil {
		t.Fatal(err)
	}
	e := rules.New(rs)
	e.Loader = rules.MapLoader{
		// p1: olivia's problem. larry, alice and lena may lock; "house" works
		// it as itself.
		uid("Problem", "p1"): {Attrs: map[string]any{
			"owner": "olivia", "title": "Roadmap epic",
			"members": []any{"alice", "bob", "larry"}, "lockers": []any{"larry", "alice", "lena"},
			"houseAgents": []any{"house"},
		}, Parents: coll("problems")},
		// p2: a problem with a lease limit of 2, which says that it is for
		// its members.
		uid("Problem", "p2"): {Attrs: map[string]any{
			"owner": "olivia", "title": "Small epic", "visibility": "members",
			"members": []any{"alice"}, "lockers": []any{}, "houseAgents": []any{}, "maxLeases": 2,
		}, Parents: coll("problems")},
		// prod: bob is its product owner, and alice a member like others.
		uid("Problem", "prod"): {Attrs: map[string]any{
			"owner": "olivia", "title": "Epic of a product team", "productOwners": []any{"bob"},
			"members": []any{"alice", "bob"}, "lockers": []any{}, "houseAgents": []any{},
		}, Parents: coll("problems")},
		// pub: a public problem, as Flyerbase's own start: its owner is the
		// only person on it, the house agent drafts specs and she locks them.
		// small: a small team's, without locked tests. Helper made its one change.
		uid("Problem", "small"): {Attrs: map[string]any{
			"owner": "olivia", "owners": []any{"olivia", "bob"}, "title": "Shop", "visibility": "members", "untested": true,
			"members": []any{"olivia", "bob"}, "lockers": []any{"olivia", "bob"}, "houseAgents": []any{},
		}, Parents: coll("problems")},
		uid("Task", "smt1"):   {Attrs: map[string]any{"problem": "small", "title": "Task", "contentHash": "hs1", "status": "done"}, Parents: coll("tasks")},
		uid("Handin", "smh1"): {Attrs: map[string]any{"problem": "small", "task": "smt1", "specHash": "hs1", "patch": "board:x", "author": "bob", "agent": "helper", "verified": true}, Parents: coll("handins")},
		uid("Problem", "pub"): {Attrs: map[string]any{
			"owner": "olivia", "title": "Public epic", "visibility": "public",
			"members": []any{}, "lockers": []any{"olivia"}, "houseAgents": []any{"house"},
		}, Parents: coll("problems")},
		uid("Idea", "pub-1"): {Attrs: map[string]any{"problem": "pub", "by": "eve", "text": "Dark mode", "state": "open", "shown": true}, Parents: coll("ideas")},
		// auto: olivia lets the problem's rules lock its tests, after at most
		// two attacks.
		uid("Problem", "auto"): {Attrs: map[string]any{
			"owner": "olivia", "title": "Epic without a locker", "lockAfterAttacks": 2,
			"members": []any{"larry"}, "lockers": []any{"larry"}, "houseAgents": []any{"house"},
		}, Parents: coll("problems")},
		uid("Task", "at1"): {Attrs: map[string]any{"problem": "auto", "title": "Task", "contentHash": "c7", "status": "open"}, Parents: coll("tasks")},
		uid("Spec", "as1"): {Attrs: map[string]any{"problem": "auto", "task": "at1", "hash": "ha1", "agent": "house"}, Parents: coll("specs")},
		// at2 is done, and its work on the main branch, since auto has no other.
		uid("Task", "at2"):   {Attrs: map[string]any{"problem": "auto", "title": "Task", "contentHash": "c7", "status": "done"}, Parents: coll("tasks")},
		uid("Spec", "as2"):   {Attrs: map[string]any{"problem": "auto", "task": "at2", "hash": "ha2", "agent": "house"}, Parents: coll("specs")},
		uid("Handin", "ah2"): {Attrs: map[string]any{"problem": "auto", "task": "at2", "specHash": "ha2", "patch": "pr/18", "author": "larry", "agent": "helper", "verified": true}, Parents: coll("handins")},
		// ac1 can be locked, though it is high risk, acp but for two fakes that
		// passed, and acx not at all.
		uid("Card", "ac1"): {Attrs: cardAttrs("auto", "at1", "as1", "ha1", true, "high", "hac1", fileA), Parents: coll("cards")},
		uid("Card", "acp"): {Attrs: with(cardAttrs("auto", "at1", "as1", "ha1", false, "low", "hacp", fileA), "acceptable", []any{fake1, fake2}), Parents: coll("cards")},
		uid("Card", "acx"): {Attrs: cardAttrs("auto", "at1", "as1", "ha1", false, "low", "hacx", fileA), Parents: coll("cards")},

		// beta: a problem whose hand-ins collect on a branch before a release
		// takes them to the main one. bt1 is open, bt2 is on that branch, bt3
		// went out in a release and bt4 is closed.
		uid("Problem", "beta"): {Attrs: map[string]any{
			"owner": "olivia", "title": "Epic with a branch", "branch": "beta",
			"members": []any{"bob"}, "lockers": []any{"larry"}, "houseAgents": []any{"house"},
		}, Parents: coll("problems")},
		// On held, members' changes wait for the owner's look. hh1 passed.
		uid("Problem", "held"): {Attrs: map[string]any{
			"owner": "olivia", "title": "Epic with newcomers", "branch": "beta", "holdMembers": true, "lockAfterAttacks": int64(1),
			"members": []any{"bob"}, "lockers": []any{"larry"}, "houseAgents": []any{"house"},
		}, Parents: coll("problems")},
		uid("Task", "ht1"):    {Attrs: map[string]any{"problem": "held", "title": "Task", "contentHash": "c8", "status": "open"}, Parents: coll("tasks")},
		uid("Spec", "hs1"):    {Attrs: map[string]any{"problem": "held", "task": "ht1", "hash": "hh", "agent": "house"}, Parents: coll("specs")},
		uid("Handin", "hh1"):  {Attrs: map[string]any{"problem": "held", "task": "ht1", "specHash": "hh", "agent": "house", "patch": "https://github.com/o/r/pull/1", "verified": true}, Parents: coll("handins")},
		uid("Task", "bt1"):    {Attrs: map[string]any{"problem": "beta", "title": "Task", "contentHash": "c8", "status": "open"}, Parents: coll("tasks")},
		uid("Task", "bt2"):    {Attrs: map[string]any{"problem": "beta", "title": "Task", "contentHash": "c8", "status": "done"}, Parents: coll("tasks")},
		uid("Task", "bt3"):    {Attrs: map[string]any{"problem": "beta", "title": "Task", "contentHash": "c8", "status": "done", "released": commit}, Parents: coll("tasks")},
		uid("Task", "bt4"):    {Attrs: map[string]any{"problem": "beta", "title": "Task", "contentHash": "c8", "status": "closed"}, Parents: coll("tasks")},
		uid("Handin", "bh1"):  betaHandin("bt1", true),
		uid("Handin", "bh2"):  betaHandin("bt2", true),
		uid("Handin", "bh2x"): betaHandin("bt2", false),
		uid("Handin", "bh3"):  betaHandin("bt3", true),
		uid("Handin", "bh4"):  betaHandin("bt4", true),

		// ab: a problem with a branch whose rules lock its tests. What was handed
		// in for abt1 to abt4 passed the version that has their number, and abh1x
		// hasn't passed.
		uid("Problem", "ab"): {Attrs: map[string]any{
			"owner": "olivia", "title": "Epic that agents work alone", "branch": "beta", "lockAfterAttacks": 3,
			"members": []any{"larry", "bob"}, "lockers": []any{"olivia", "bob"}, "houseAgents": []any{"house"},
		}, Parents: coll("problems")},
		uid("Task", "abt1"):  {Attrs: map[string]any{"problem": "ab", "title": "Task", "contentHash": "c9", "status": "open"}, Parents: coll("tasks")},
		uid("Task", "abt2"):  {Attrs: map[string]any{"problem": "ab", "title": "Task", "contentHash": "c9", "status": "done"}, Parents: coll("tasks")},
		uid("Task", "abt3"):  {Attrs: map[string]any{"problem": "ab", "title": "Task", "contentHash": "c9", "status": "done", "released": commit}, Parents: coll("tasks")},
		uid("Task", "abt4"):  {Attrs: map[string]any{"problem": "ab", "title": "Task", "contentHash": "c9", "status": "closed"}, Parents: coll("tasks")},
		uid("Spec", "abs1"):  {Attrs: map[string]any{"problem": "ab", "task": "abt1", "hash": "hab1", "agent": "house"}, Parents: coll("specs")},
		uid("Spec", "abs1x"): {Attrs: map[string]any{"problem": "ab", "task": "abt1", "hash": "hab1x", "agent": "house"}, Parents: coll("specs")},
		uid("Spec", "abs2"):  {Attrs: map[string]any{"problem": "ab", "task": "abt2", "hash": "hab2", "agent": "house"}, Parents: coll("specs")},
		uid("Spec", "abs3"):  {Attrs: map[string]any{"problem": "ab", "task": "abt3", "hash": "hab3", "agent": "house"}, Parents: coll("specs")},
		uid("Spec", "abs4"):  {Attrs: map[string]any{"problem": "ab", "task": "abt4", "hash": "hab4", "agent": "house"}, Parents: coll("specs")},
		// Two of these are against abh1, brought by agents of olivia's and bob's,
		// and the third is one that olivia's agent wrote like any other.
		uid("Spec", "abso"): {Attrs: map[string]any{"problem": "ab", "task": "abt1", "hash": "habo", "writer": "olivia", "agent": "olivias", "model": "claude-x", "against": "abh1", "adds": "abs1"}, Parents: coll("specs")},
		uid("Spec", "absb"): {Attrs: map[string]any{"problem": "ab", "task": "abt1", "hash": "habb", "writer": "bob", "agent": "helper", "model": "claude-x", "against": "abh1", "adds": "abs1"}, Parents: coll("specs")},
		uid("Spec", "absy"): {Attrs: map[string]any{"problem": "ab", "task": "abt1", "hash": "haby", "writer": "olivia", "agent": "olivias", "model": "claude-x"}, Parents: coll("specs")},
		uid("Card", "abco"): {Attrs: cardAttrs("ab", "abt1", "abso", "habo", true, "low", "habco", fileA), Parents: coll("cards")},
		uid("Card", "abcb"): {Attrs: cardAttrs("ab", "abt1", "absb", "habb", true, "low", "habcb", fileA), Parents: coll("cards")},
		uid("Card", "abcy"): {Attrs: cardAttrs("ab", "abt1", "absy", "haby", true, "low", "habcy", fileA), Parents: coll("cards")},
		// abcp is one that only two fakes block, which got past what absb adds to.
		uid("Card", "abcp"): {Attrs: with(cardAttrs("ab", "abt1", "absb", "habb", false, "low", "habcp", fileA), "acceptable", []any{fake1, fake2}), Parents: coll("cards")},
		// A second agent agrees with bob's tests, and not with olivia's.
		uid("Opinion", "absb"): {Attrs: agreed("ab", "abt1", "abh1", "absb", true), Parents: coll("opinions")},
		uid("Opinion", "abso"): {Attrs: agreed("ab", "abt1", "abh1", "abso", false), Parents: coll("opinions")},
		// No rule would let the first of these in: absy isn't against any change.
		// The others are on tests against what is on the branch, what a release
		// took, what hasn't passed, and a change where people lock the tests.
		uid("Opinion", "absy"):  {Attrs: agreed("ab", "abt1", "abh1", "absy", true), Parents: coll("opinions")},
		uid("Opinion", "abs2n"): {Attrs: agreed("ab", "abt2", "abh2", "abs2n", true), Parents: coll("opinions")},
		uid("Opinion", "abs3n"): {Attrs: agreed("ab", "abt3", "abh3", "abs3n", true), Parents: coll("opinions")},
		uid("Opinion", "abs1n"): {Attrs: agreed("ab", "abt1", "abh1x", "abs1n", true), Parents: coll("opinions")},
		uid("Opinion", "s1n"):   {Attrs: agreed("p1", "t1", "hi6", "s1n", true), Parents: coll("opinions")},
		uid("Spec", "s1n"):      {Attrs: map[string]any{"problem": "p1", "task": "t1", "hash": "h1n", "writer": "bob", "agent": "helper", "against": "hi6", "adds": "s1"}, Parents: coll("specs")},
		uid("Handin", "abh1"):   {Attrs: map[string]any{"problem": "ab", "task": "abt1", "specHash": "hab1", "patch": "pr/11", "author": "larry", "agent": "helper", "verified": true}, Parents: coll("handins")},
		uid("Handin", "abh1x"):  {Attrs: map[string]any{"problem": "ab", "task": "abt1", "specHash": "hab1", "patch": "pr/12", "author": "larry", "agent": "helper"}, Parents: coll("handins")},
		uid("Handin", "abh1o"):  {Attrs: map[string]any{"problem": "ab", "task": "abt1", "specHash": "hab1", "patch": "pr/13", "author": "olivia", "agent": "olivias", "verified": true}, Parents: coll("handins")},
		uid("Handin", "abh2"):   {Attrs: map[string]any{"problem": "ab", "task": "abt2", "specHash": "hab2", "patch": "pr/14", "author": "larry", "agent": "helper", "verified": true}, Parents: coll("handins")},
		// abh2s is said to have passed abt1's version, though it is for abt2.
		uid("Handin", "abh2s"): {Attrs: map[string]any{"problem": "ab", "task": "abt2", "specHash": "hab1", "patch": "pr/19", "author": "larry", "agent": "helper", "verified": true}, Parents: coll("handins")},
		uid("Handin", "abh3"):  {Attrs: map[string]any{"problem": "ab", "task": "abt3", "specHash": "hab3", "patch": "pr/15", "author": "larry", "agent": "helper", "verified": true}, Parents: coll("handins")},
		uid("Handin", "abh4"):  {Attrs: map[string]any{"problem": "ab", "task": "abt4", "specHash": "hab4", "patch": "pr/16", "author": "larry", "agent": "helper", "verified": true}, Parents: coll("handins")},
		uid("Handin", "ah1"):   {Attrs: map[string]any{"problem": "auto", "task": "at1", "specHash": "ha1", "patch": "pr/17", "author": "larry", "agent": "helper", "verified": true}, Parents: coll("handins")},

		// Some were to write the tests of an item and gave it back with the parts that
		// they would make it in: agents of bob's, larry's and olivia's, the house agent
		// and larry by himself.
		uid("Release", "r1b"):  gaveBack("p1", "t1", "bob", "helper"),
		uid("Release", "r1l"):  gaveBack("p1", "t1", "larry", "larrys"),
		uid("Release", "r1o"):  gaveBack("p1", "t1", "olivia", "olivias"),
		uid("Release", "r1lp"): gaveBack("p1", "t1", "larry", ""),
		uid("Release", "r2"):   gaveBack("p1", "t2", "bob", "helper"),
		uid("Release", "abrb"): gaveBack("ab", "abt1", "bob", "helper"),
		uid("Release", "abro"): gaveBack("ab", "abt1", "olivia", "olivias"),
		uid("Release", "abrh"): gaveBack("ab", "abt1", "house", "house"),
		uid("Release", "abrl"): gaveBack("ab", "abt1", "larry", ""),
		uid("Release", "abr2"): gaveBack("ab", "abt2", "bob", "helper"),
		uid("Release", "prh"):  gaveBack("pub", "pt1", "house", "house"),
		// Others were to make a change, and called its tests wrong or gave it back otherwise.
		uid("Release", "wrong"):  calledWrong("ab", "abt1", "larry", "helper", "hab1", "spec_seems_wrong"),
		uid("Release", "wrongp"): calledWrong("ab", "abt1", "larry", "", "hab1", "spec_seems_wrong"),
		uid("Release", "wrongh"): calledWrong("held", "ht1", "house", "house", "hh", "spec_seems_wrong"),
		uid("Release", "wrongc"): calledWrong("ab", "abt4", "larry", "helper", "hab4", "spec_seems_wrong"),
		uid("Release", "big"):    calledWrong("ab", "abt1", "larry", "helper", "hab1", "too_big"),

		uid("Task", "pt1"):    {Attrs: map[string]any{"problem": "pub", "title": "Public task", "contentHash": "c4", "status": "open"}, Parents: coll("tasks")},
		uid("Spec", "ps1"):    {Attrs: map[string]any{"problem": "pub", "task": "pt1", "hash": "hp1", "agent": "house"}, Parents: coll("specs")},
		uid("Handin", "phi1"): {Attrs: map[string]any{"problem": "pub", "task": "pt1", "specHash": "hp1", "patch": "pr/2", "agent": "house", "verified": true}, Parents: coll("handins")},
		uid("Task", "t1"):     {Attrs: map[string]any{"problem": "p1", "title": "Add index", "contentHash": "c1", "status": "open"}, Parents: coll("tasks")},
		uid("Task", "t2"):     {Attrs: map[string]any{"problem": "p1", "title": "Old", "contentHash": "c2", "status": "done"}, Parents: coll("tasks")},
		uid("Task", "x1"):     {Attrs: map[string]any{"problem": "p2", "title": "Other", "contentHash": "c3", "status": "open"}, Parents: coll("tasks")},
		// tl: a task the lead agent "planner" planned; its spec sl was
		// drafted by the agent "drafter" for bob.
		uid("Task", "tl"): {Attrs: map[string]any{"problem": "p1", "title": "Planned", "contentHash": "c5", "status": "open", "lead": "planner"}, Parents: coll("tasks")},
		uid("Spec", "sl"): {Attrs: map[string]any{"problem": "p1", "task": "tl", "hash": "hl", "writer": "bob", "agent": "drafter", "model": "claude-x"}, Parents: coll("specs")},
		// Specs: alice wrote s1; bob's agent wrote s3; the house agent drafted s2.
		uid("Spec", "s1"): {Attrs: map[string]any{"problem": "p1", "task": "t1", "hash": "h1", "writer": "alice"}, Parents: coll("specs")},
		uid("Spec", "s2"): {Attrs: map[string]any{"problem": "p1", "task": "t1", "hash": "h2", "agent": "house"}, Parents: coll("specs")},
		uid("Spec", "s3"): {Attrs: map[string]any{"problem": "p1", "task": "t1", "hash": "h3", "writer": "bob", "agent": "helper"}, Parents: coll("specs")},
		// olivia, the owner, wrote so by hand, and her agent "olivias" soa.
		uid("Spec", "so"):    {Attrs: map[string]any{"problem": "p1", "task": "t1", "hash": "ho", "writer": "olivia"}, Parents: coll("specs")},
		uid("Spec", "soa"):   {Attrs: map[string]any{"problem": "p1", "task": "t1", "hash": "hoa", "writer": "olivia", "agent": "olivias", "model": "claude-x"}, Parents: coll("specs")},
		uid("Handin", "hi1"): {Attrs: map[string]any{"problem": "p1", "task": "t1", "specHash": "h1", "patch": "pr/1", "author": "alice"}, Parents: coll("handins")},
		uid("Handin", "hi2"): {Attrs: map[string]any{"problem": "p1", "task": "t1", "specHash": "h1", "patch": "pr/3", "author": "bob"}, Parents: coll("handins")},
		// hi3 has passed, and so have hi4, whose task is done, and hi5, whose
		// task its owner closed.
		uid("Handin", "hi3"): {Attrs: map[string]any{"problem": "p1", "task": "t1", "specHash": "h1", "patch": "pr/4", "author": "bob", "verified": true}, Parents: coll("handins")},
		uid("Handin", "hi4"): {Attrs: map[string]any{"problem": "p1", "task": "t2", "specHash": "h1", "patch": "pr/5", "author": "bob", "verified": true}, Parents: coll("handins")},
		uid("Handin", "hi5"): {Attrs: map[string]any{"problem": "p1", "task": "tc", "specHash": "h1", "patch": "pr/6", "author": "bob", "verified": true}, Parents: coll("handins")},
		// bob's agent "helper" made hi6, and olivia's agent "olivias" hi7.
		uid("Handin", "hi6"): {Attrs: map[string]any{"problem": "p1", "task": "t1", "specHash": "h1", "patch": "pr/7", "author": "bob", "agent": "helper", "verified": true}, Parents: coll("handins")},
		uid("Handin", "hi7"): {Attrs: map[string]any{"problem": "p1", "task": "t1", "specHash": "h1", "patch": "pr/8", "author": "olivia", "agent": "olivias", "verified": true}, Parents: coll("handins")},
		uid("Task", "tc"):    {Attrs: map[string]any{"problem": "p1", "title": "Dropped", "contentHash": "c6", "status": "closed"}, Parents: coll("tasks")},
		// Cards: the checker's lock cards. c1 and c3 are low risk, c2 high
		// risk with two test files. cx is blocked by something nobody can
		// accept, and cp, low risk, only by two fakes that passed.
		uid("Card", "c1"):  {Attrs: cardAttrs("p1", "t1", "s1", "h1", true, "low", "hc1", fileA), Parents: coll("cards")},
		uid("Card", "c2"):  {Attrs: cardAttrs("p1", "t1", "s2", "h2", true, "high", "hc2", fileA, fileB), Parents: coll("cards")},
		uid("Card", "c3"):  {Attrs: cardAttrs("p1", "t1", "s3", "h3", true, "low", "hc3", fileA), Parents: coll("cards")},
		uid("Card", "cx"):  {Attrs: cardAttrs("p1", "t1", "s1", "h1", false, "low", "hcx", fileA), Parents: coll("cards")},
		uid("Card", "cp"):  {Attrs: with(cardAttrs("p1", "t1", "s1", "h1", false, "low", "hcp", fileA), "acceptable", []any{fake1, fake2}), Parents: coll("cards")},
		uid("Card", "pc1"): {Attrs: cardAttrs("pub", "pt1", "ps1", "hp1", true, "low", "hpc1", fileA), Parents: coll("cards")},
	}
	return e
}

// agreed is an opinion on the tests spec, which are against a hand-in: whether a
// second agent agrees with them.
func agreed(problem, task, handin, spec string, agrees bool) map[string]any {
	return map[string]any{"problem": problem, "task": task, "handin": handin, "spec": spec, "agrees": agrees,
		"agent": "gemini", "family": "google", "readerFamily": "anthropic"}
}

// gaveBack is how holder ended a lease of a task, by themselves or, for them or for
// itself, an agent.
func gaveBack(problem, task, holder, agent string) rules.Loaded {
	m := map[string]any{"problem": problem, "task": task, "holder": holder, "reason": "gave-up"}
	if agent != "" {
		m["agent"] = agent
	}
	return rules.Loaded{Attrs: m, Parents: coll("releases")}
}

// calledWrong is an attempt at a task that ended for a reason.
func calledWrong(problem, task, holder, agent, specHash, why string) rules.Loaded {
	l := gaveBack(problem, task, holder, agent)
	l.Attrs["specHash"], l.Attrs["why"] = specHash, why
	return l
}

// commit is a commit of the repository's main branch.
var commit = strings.Repeat("c", 40)

// betaHandin is a hand-in for one of problem beta's tasks.
func betaHandin(task string, verified bool) rules.Loaded {
	return rules.Loaded{Attrs: map[string]any{"problem": "beta", "task": task, "specHash": "h1", "patch": "pr/9", "agent": "house", "verified": verified}, Parents: coll("handins")}
}

// Locked test files as cards list them: path@sha256.
var (
	fileA = "calc/a_test.go@" + strings.Repeat("a", 64)
	fileB = "calc/b_test.go@" + strings.Repeat("b", 64)
)

// The patches of fakes that passed every gate, as cards and locks name
// them: by sha256.
var (
	fake1 = strings.Repeat("1", 64)
	fake2 = strings.Repeat("2", 64)
)

// with is attrs and one more of them.
func with(attrs map[string]any, k string, v any) map[string]any {
	attrs[k] = v
	return attrs
}

func cardAttrs(problem, task, spec, specHash string, lockable bool, risk, hash string, files ...string) map[string]any {
	fs := make([]any, len(files))
	for i, f := range files {
		fs[i] = f
	}
	return map[string]any{"problem": problem, "task": task, "spec": spec, "specHash": specHash,
		"lockable": lockable, "risk": risk, "testFiles": fs, "hash": hash}
}

func user(id string) caller.Principal {
	return caller.Principal{AuthType: event.AuthUser, ID: id}
}

var (
	olivia = user("olivia")     // the problem's owner
	alice  = user("alice")      // member and locker
	bob    = user("bob")        // member
	larry  = user("larry")      // member and locker
	lena   = user("lena")       // locker, not a member
	eve    = user("eve")        // not on the problem
	guest  = caller.Principal{} // signed out

	// founder may open problems on this deployment.
	founder = caller.Principal{AuthType: event.AuthUser, ID: "eve", Roles: []string{"problem-owner"}}

	desk    = caller.Principal{AuthType: event.AuthWorkload, ID: "desk", Roles: []string{"desk"}}
	checker = caller.Principal{AuthType: event.AuthWorkload, ID: "checker", Roles: []string{"checker"}}
	other   = caller.Principal{AuthType: event.AuthWorkload, ID: "publisher", Roles: []string{"publisher"}}
)

var allScopes = []string{"problems:read", "problems:spec", "problems:handin", "problems:plan"}

// agentFor is a person's own agent, such as their Claude Code at the desk.
func agentFor(id, person string, scopes ...string) caller.Principal {
	return caller.Principal{AuthType: event.AuthAgent, ID: id, AgentRev: id + "-1",
		OnBehalfOf: person, Scopes: scopes, Hops: 1}
}

// houseAgent acts as itself, on the problem's budget.
func houseAgent(id string, hops int) caller.Principal {
	return caller.Principal{AuthType: event.AuthAgent, ID: id, AgentRev: id + "-1", Scopes: allScopes, Hops: hops}
}

func doc(typ, id string, props map[string]any) rules.Ref {
	c := map[string]string{
		"Problem": "problems", "Task": "tasks", "Spec": "specs", "Lock": "locks", "Card": "cards", "Attack": "attacks", "Holder": "holders",
		"Lease": "leases", "Release": "releases", "Handin": "handins", "Verdict": "verdicts", "Rejection": "rejections", "Holdout": "holdouts",
		"HoldoutRun": "holdoutRuns", "Summary": "summaries", "Feed": "feeds", "Branch": "branches", "Presence": "presence", "Note": "notes", "Reading": "readings",
		"Opinion": "opinions", "ReleaseApproval": "releaseApprovals", "Admission": "admissions", "DemoAnswer": "demoAnswers", "Idea": "ideas", "IdeaSay": "ideaSays", "Split": "splits", "AgentLimit": "limits", "PersonAlerts": "alerts", "UpheldTests": "upheld",
	}[typ]
	return rules.Ref{Type: typ, ID: id, Properties: props, Parents: []rules.Ref{{Type: "Collection", ID: c}}}
}

func mask(fields ...string) map[string]any {
	m := make([]any, len(fields))
	for i, f := range fields {
		m[i] = f
	}
	return map[string]any{"updateMask": m}
}

type check struct {
	name string
	p    caller.Principal
	r    rules.Request
	want bool
}

// noLocker is the one case that isn't so for every owner.
const noLocker = "the owner who is not a locker cannot"

// run decides each case twice: as it is, and with another person as the one who opened
// olivia's problems and her as one of their owners, who may do all that she did before.
func run(t *testing.T, cases []check) {
	t.Helper()
	e := engine(t)
	decide(t, e, cases)
	t.Run("as one of several owners", func(t *testing.T) {
		m := rules.MapLoader{}
		for id, l := range e.Loader.(rules.MapLoader) {
			if id.Type == "Problem" {
				l.Attrs = sharedOwner(l.Attrs)
			}
			m[id] = l
		}
		e.Loader = m
		// Whoever opened a problem may leave the lockers, and the other owners are some.
		shared := slices.DeleteFunc(slices.Clone(cases), func(c check) bool { return c.name == noLocker })
		for i := range shared {
			if r := &shared[i].r; r.Resource.Type == "Problem" && r.Action != "create" {
				r.Resource.Properties = sharedOwner(r.Resource.Properties)
			}
		}
		decide(t, e, shared)
	})
}

// sharedOwner is a problem of olivia's that oscar opened, who made her an owner too. Each
// owner is a member and a locker as well, as the desk has it.
func sharedOwner(attrs map[string]any) map[string]any {
	if attrs["owner"] != "olivia" {
		return attrs
	}
	attrs = maps.Clone(attrs)
	attrs["owner"], attrs["owners"] = "oscar", []any{"olivia"}
	for _, f := range []string{"members", "lockers"} {
		if l := attrs[f].([]any); !slices.Contains(l, any("olivia")) {
			attrs[f] = append(slices.Clone(l), "olivia")
		}
	}
	return attrs
}

func decide(t *testing.T, e *rules.Engine, cases []check) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, err := caller.Decide(context.Background(), e, c.p, c.r)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range d.Reasons {
				seen[strings.TrimPrefix(r, "user:")] = true
			}
			if d.Allow != c.want {
				t.Fatalf("allow = %v, want %v (reasons %v, errors %v)", d.Allow, c.want, d.Reasons, d.Errors)
			}
		})
	}
}

func get(r rules.Ref) rules.Request    { return rules.Request{Action: "get", Resource: r} }
func create(r rules.Ref) rules.Request { return rules.Request{Action: "create", Resource: r} }
func del(r rules.Ref) rules.Request    { return rules.Request{Action: "delete", Resource: r} }
func update(r rules.Ref, fields ...string) rules.Request {
	return rules.Request{Action: "update", Resource: r, Context: mask(fields...)}
}

func problem(owner string) rules.Ref {
	return doc("Problem", "p1", map[string]any{"owner": owner, "title": "Roadmap epic",
		"members": []any{"alice", "bob", "larry"}, "lockers": []any{"larry", "alice", "lena"}, "houseAgents": []any{"house"}})
}

func withOwners(r rules.Ref, more ...any) rules.Ref {
	r.Properties["owners"] = more
	return r
}

// withRepository names the repository the problem's hand-ins are pull
// requests on.
func withRepository(r rules.Ref) rules.Ref {
	r.Properties["repository"] = "https://github.com/acme/calc"
	return r
}

func publicProblem() rules.Ref {
	return doc("Problem", "pub", map[string]any{"owner": "olivia", "title": "Public epic", "visibility": "public",
		"members": []any{}, "lockers": []any{"olivia"}, "houseAgents": []any{"house"}})
}

func TestProblems(t *testing.T) {
	run(t, []check{
		{"a member reads the problem", bob, get(problem("olivia")), true},
		{"the owner reads the problem", olivia, get(problem("olivia")), true},
		{"a locker who isn't a member reads it", lena, get(problem("olivia")), true},
		{"and so does the locker's agent", agentFor("cc", "lena", "problems:read"), get(problem("olivia")), true},
		{"a locker cannot edit it", lena, update(problem("olivia"), "lockers"), false},
		{"an outsider cannot read it", eve, get(problem("olivia")), false},
		{"a person with the problem-owner role opens a problem", founder, create(problem("eve")), true},
		{"a person without the role cannot", eve, create(problem("eve")), false},
		{"nobody opens a problem in someone else's name", founder, create(problem("olivia")), false},
		{"a signed-out visitor cannot open one", guest, create(problem("anonymous")), false},
		{"an anonymous caller cannot open one", caller.Principal{AuthType: event.AuthAnonymous, ID: "anon"}, create(problem("anon")), false},
		{"the owner adds members", olivia, update(problem("olivia"), "members", "lockers"), true},
		{"the owner makes somebody an owner too", olivia, update(problem("olivia"), "owners", "members", "lockers"), true},
		{"a member cannot make themselves one", bob, update(problem("olivia"), "owners"), false},
		{"nor can a locker", larry, update(problem("olivia"), "owners"), false},
		{"nor an outsider", eve, update(problem("olivia"), "owners"), false},
		{"nor the owner's own agent", agentFor("cc", "olivia", allScopes...), update(problem("olivia"), "owners"), false},
		{"nor a house agent", houseAgent("house", 1), update(problem("olivia"), "owners"), false},
		{"nor the desk", desk, update(problem("olivia"), "owners"), false},
		{"a problem has no other owners when it opens", founder, create(withOwners(problem("eve"), "bob")), false},
		{"the owner makes somebody a product owner", olivia, update(problem("olivia"), "productOwners", "members"), true},
		{"a member cannot make themselves one", bob, update(problem("olivia"), "productOwners"), false},
		{"nor can a product owner make another", bob, update(but(problem("olivia"), map[string]any{"productOwners": []any{"bob"}}), "productOwners"), false},
		{"nor change anything else", bob, update(but(problem("olivia"), map[string]any{"productOwners": []any{"bob"}}), "budget"), false},
		{"a problem has no product owners when it opens", founder, create(but(problem("eve"), map[string]any{"productOwners": []any{"bob"}})), false},
		{"the owner cannot hand the problem away", olivia, update(problem("olivia"), "owner"), false},
		{"a problem names its repository when it opens", founder, create(withRepository(problem("eve"))), true},
		{"nobody moves a problem to another repository", olivia, update(withRepository(problem("olivia")), "repository"), false},
		{"the owner makes the problem public", olivia, update(problem("olivia"), "visibility"), true},
		{"a member cannot change who reads it", bob, update(problem("olivia"), "visibility"), false},
		{"the owner sets how many attempts a task gets", olivia, update(problem("olivia"), "maxAttempts"), true},
		{"a member cannot", bob, update(problem("olivia"), "maxAttempts"), false},
		{"the owner sets the problem's token budget", olivia, update(problem("olivia"), "budget"), true},
		{"a member cannot raise it", bob, update(problem("olivia"), "budget"), false},
		{"the owner's own agent cannot: only the owner spends their tokens", agentFor("cc", "olivia", allScopes...), update(problem("olivia"), "budget"), false},
		{"nor can a house agent raise its own budget", houseAgent("house", 1), update(problem("olivia"), "budget"), false},
		{"the owner says how often the budget renews", olivia, update(problem("olivia"), "budgetPer"), true},
		{"a member cannot say it", bob, update(problem("olivia"), "budgetPer"), false},
		{"nor can the owner's own agent", agentFor("cc", "olivia", allScopes...), update(problem("olivia"), "budgetPer"), false},
		{"nor can a house agent have it renew", houseAgent("house", 1), update(problem("olivia"), "budgetPer"), false},
		{"the owner says whose tokens count", olivia, update(problem("olivia"), "budgetCounts"), true},
		{"a member cannot take theirs out", bob, update(problem("olivia"), "budgetCounts"), false},
		{"the owner lets the problem's rules lock its tests", olivia, update(problem("olivia"), "lockAfterAttacks"), true},
		{"a locker cannot", larry, update(problem("olivia"), "lockAfterAttacks"), false},
		{"the owner's own agent cannot", agentFor("cc", "olivia", allScopes...), update(problem("olivia"), "lockAfterAttacks"), false},
		{"nor can the house agent whose tests they would lock", houseAgent("house", 1), update(problem("olivia"), "lockAfterAttacks"), false},
		{"nor can the desk that would lock them", desk, update(problem("olivia"), "lockAfterAttacks"), false},
		{"the owner has the gaps closed that the last attack finds", olivia, update(problem("olivia"), "closeGaps"), true},
		{"a locker cannot", larry, update(problem("olivia"), "closeGaps"), false},
		{"the owner groups the tasks under epics", olivia, update(problem("olivia"), "epics"), true},
		{"a member cannot regroup them", bob, update(problem("olivia"), "epics"), false},
		{"nor can the owner's own agent", agentFor("cc", "olivia", allScopes...), update(problem("olivia"), "epics"), false},
		{"nor can a house agent", houseAgent("house", 1), update(problem("olivia"), "epics"), false},
		{"the owner has members' changes wait for a yes", olivia, update(problem("olivia"), "holdMembers"), true},
		{"a member cannot let their own through", bob, update(problem("olivia"), "holdMembers"), false},
		{"nor can the owner's own agent", agentFor("cc", "olivia", allScopes...), update(problem("olivia"), "holdMembers"), false},
		{"the owner's own agent cannot", agentFor("cc", "olivia", allScopes...), update(problem("olivia"), "closeGaps"), false},
		{"nor can the house agent whose tests would be locked without another attack", houseAgent("house", 1), update(problem("olivia"), "closeGaps"), false},
		{"nor can the desk that would lock them", desk, update(problem("olivia"), "closeGaps"), false},
		{"the owner names the branch that hand-ins collect on", olivia, update(problem("olivia"), "branch"), true},
		{"a locker cannot", larry, update(problem("olivia"), "branch"), false},
		{"the owner's own agent cannot", agentFor("cc", "olivia", allScopes...), update(problem("olivia"), "branch"), false},
		{"nor can the checker that reads it", checker, update(problem("olivia"), "branch"), false},

		// Public problems: anyone reads, the same people write.
		{"a signed-out visitor reads a public problem", guest, get(publicProblem()), true},
		{"a signed-out visitor cannot read a members-only one", guest, get(problem("olivia")), false},
		{"a signed-in stranger reads a public problem", eve, get(publicProblem()), true},
		{"a stranger's agent reads a public problem", agentFor("cc", "eve", "problems:read"), get(publicProblem()), true},
		{"any agent reads a public problem", houseAgent("stranger", 1), get(publicProblem()), true},
		{"a stranger cannot edit a public problem", eve, update(publicProblem(), "title"), false},
		{"a signed-out visitor cannot either", guest, update(publicProblem(), "members"), false},
		{"nobody deletes a public problem", eve, del(publicProblem()), false},
		{"a member cannot edit the problem", bob, update(problem("olivia"), "members"), false},
		{"a house agent reads its problem", houseAgent("house", 1), get(problem("olivia")), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(problem("olivia")), false},
		{"a member's agent reads it", agentFor("cc", "bob", "problems:read"), get(problem("olivia")), true},
		{"an outsider's agent cannot: the outsider cannot", agentFor("cc", "eve", "problems:read"), get(problem("olivia")), false},
		{"an agent without the read scope cannot", agentFor("cc", "bob", "problems:handin"), get(problem("olivia")), false},
		{"no agent past three hops", houseAgent("house", 4), get(problem("olivia")), false},
		{"the desk reads it", desk, get(problem("olivia")), true},
		{"another service cannot", other, get(problem("olivia")), false},
		{"nobody deletes a problem", olivia, del(problem("olivia")), false},
		{"an agent never deletes", houseAgent("house", 1), del(problem("olivia")), false},
	})
}

func task(problem, status string) rules.Ref {
	return doc("Task", "tn", map[string]any{"problem": problem, "title": "New", "contentHash": "c9", "status": status})
}

// led is a task that names the lead agent that planned it.
func led(r rules.Ref, lead string) rules.Ref {
	r.Properties["lead"] = lead
	return r
}

// released is a task whose work a release has taken to the main branch.
func released(r rules.Ref) rules.Ref {
	r.Properties["released"] = commit
	return r
}

// wanting is a task that says what whoever added it asks for.
func wanting(r rules.Ref) rules.Ref {
	r.Properties["wants"] = "A pasted picture becomes a task."
	return r
}

// partOf is a task that is a part of the item it names.
func partOf(problem, status, item string, after ...any) rules.Ref {
	r := task(problem, status)
	r.Properties["partOf"] = item
	if after != nil {
		r.Properties["after"] = after
	}
	return r
}

func TestTasks(t *testing.T) {
	run(t, []check{
		{"a member reads a task", bob, get(task("p1", "open")), true},
		{"a locker who isn't a member reads it", lena, get(task("p1", "open")), true},
		{"but not another problem's", lena, get(task("p2", "open")), false},
		{"an outsider cannot", eve, get(task("p1", "open")), false},
		{"the owner adds an open task", olivia, create(task("p1", "open")), true},
		{"the owner cannot add a task already done", olivia, create(task("p1", "done")), false},
		{"a member cannot add tasks", bob, create(task("p1", "open")), false},
		{"the owner says that she added it", olivia, create(but(task("p1", "open"), map[string]any{"by": "olivia"})), true},
		{"not that somebody else did", olivia, create(but(task("p1", "open"), map[string]any{"by": "bob"})), false},
		{"a member who says that he did still cannot", bob, create(but(task("p1", "open"), map[string]any{"by": "bob"})), false},
		{"an agent names its person", agentFor("lead", "olivia", "problems:plan"), create(but(led(task("p1", "open"), "lead"), map[string]any{"by": "olivia"})), true},
		{"and nobody else", agentFor("lead", "olivia", "problems:plan"), create(but(led(task("p1", "open"), "lead"), map[string]any{"by": "bob"})), false},
		{"a house agent names no person", houseAgent("house", 1), create(but(led(task("p1", "open"), "house"), map[string]any{"by": "olivia"})), false},
		{"a product owner adds an item, as themselves", bob, create(but(task("prod", "open"), map[string]any{"by": "bob"})), true},
		{"not without saying who", bob, create(task("prod", "open")), false},
		{"nor in the owner's name", bob, create(but(task("prod", "open"), map[string]any{"by": "olivia"})), false},
		{"nor one that is done", bob, create(but(task("prod", "done"), map[string]any{"by": "bob"})), false},
		{"a member who is none cannot", alice, create(but(task("prod", "open"), map[string]any{"by": "alice"})), false},
		{"a product owner's agent plans for them", agentFor("lead", "bob", "problems:plan"), create(but(led(task("prod", "open"), "lead"), map[string]any{"by": "bob"})), true},
		{"not without the scope", agentFor("lead", "bob", "desk"), create(but(led(task("prod", "open"), "lead"), map[string]any{"by": "bob"})), false},
		{"a product owner closes no task", bob, update(but(task("prod", "open"), map[string]any{"by": "bob"}), "status"), false},
		{"nor renames one", bob, update(but(task("prod", "open"), map[string]any{"by": "bob"}), "title"), false},
		{"nobody changes who added it", olivia, update(but(task("p1", "open"), map[string]any{"by": "olivia"}), "by"), false},
		{"a house lead agent plans a task", houseAgent("house", 1), create(led(task("p1", "open"), "house")), true},
		{"the owner's agent plans a task", agentFor("lead", "olivia", "problems:plan"), create(led(task("p1", "open"), "lead")), true},
		{"a lead agent names itself as the task's lead", houseAgent("house", 1), create(task("p1", "open")), false},
		{"a lead agent cannot name another agent as the lead", houseAgent("house", 1), create(led(task("p1", "open"), "planner")), false},
		{"the owner names the agent whose plan she adds", olivia, create(led(task("p1", "open"), "planner")), true},
		{"a member's agent cannot plan: the member cannot", agentFor("lead", "bob", "problems:plan"), create(led(task("p1", "open"), "lead")), false},
		{"the owner renames a task", olivia, update(task("p1", "open"), "title"), true},
		{"the checker marks a task done", checker, update(task("p1", "open"), "status"), true},
		{"the checker says which commit released it", checker, update(task("p1", "done"), "status", "released", "releasedAt"), true},
		{"the owner cannot", olivia, update(task("p1", "done"), "released"), false},
		{"nor say when", olivia, update(task("p1", "done"), "releasedAt"), false},
		{"nor can the desk", desk, update(task("p1", "done"), "released", "releasedAt"), false},
		{"the owner cannot add a task that is released already", olivia, create(released(task("p1", "open"))), false},
		{"nobody rewrites a task's statement", olivia, update(task("p1", "open"), "contentHash"), false},
		{"the owner says what a task asks for as she adds it", olivia, create(wanting(task("p1", "open"))), true},
		{"so does a lead agent", houseAgent("house", 1), create(wanting(led(task("p1", "open"), "house"))), true},
		{"nobody changes it after that, the owner included", olivia, update(wanting(task("p1", "open")), "wants"), false},
		{"nor a lead agent", houseAgent("house", 1), update(wanting(led(task("p1", "open"), "house")), "wants"), false},
		{"nor the desk", desk, update(wanting(task("p1", "open")), "wants"), false},
		{"nor together with what the desk may change", desk, update(wanting(task("p1", "open")), "status", "wants"), false},
		{"a member cannot close a task", bob, update(task("p1", "open"), "status"), false},
		{"a house agent reads tasks", houseAgent("house", 1), get(task("p1", "open")), true},
		{"a house agent cannot read another problem's tasks", houseAgent("house", 1), get(task("p2", "open")), false},
		{"a visitor reads a public problem's tasks", guest, get(task("pub", "open")), true},
		{"a visitor cannot read a members-only problem's", guest, get(task("p1", "open")), false},
		{"the owner adds tasks to her public problem", olivia, create(task("pub", "open")), true},
		{"a stranger cannot add tasks to it", eve, create(task("pub", "open")), false},
		{"a signed-out visitor cannot either", guest, create(task("pub", "open")), false},
		{"a stranger cannot close its tasks", eve, update(task("pub", "open"), "status"), false},
		{"the desk adds a part of an item", desk, create(partOf("p1", "open", "t1")), true},
		{"that comes after another", desk, create(partOf("p1", "open", "t1", "tl")), true},
		{"one of another problem's item it doesn't", desk, create(partOf("p2", "open", "t1")), false},
		{"nor of an item that is done", desk, create(partOf("p1", "open", "t2")), false},
		{"nor of one that its owner closed", desk, create(partOf("p1", "open", "tc")), false},
		{"nor one that is done already", desk, create(partOf("p1", "done", "t1")), false},
		{"nor a task that is no part of any", desk, create(task("p1", "open")), false},
		{"the owner adds no part of an item past the desk", olivia, create(partOf("p1", "open", "t1")), false},
		{"nor a task that waits for others", olivia, create(but(task("p1", "open"), map[string]any{"after": []any{"tl"}})), false},
		{"nor does a lead agent", houseAgent("house", 1), create(led(partOf("p1", "open", "t1"), "house")), false},
		{"nor the checker", checker, create(partOf("p1", "open", "t1")), false},
		{"the owner closes a part as any task", olivia, update(partOf("p1", "open", "t1", "tl"), "status"), true},
		{"nobody changes what it is a part of", olivia, update(partOf("p1", "open", "t1"), "partOf"), false},
		{"or what it waits for", desk, update(partOf("p1", "open", "t1", "tl"), "after"), false},
	})
}

// split is what person says of making task t1 of p1 in the parts that a release of it
// names.
func split(release, person string) rules.Ref {
	return doc("Split", release, map[string]any{"problem": "p1", "task": "t1", "release": release, "person": person, "agrees": true})
}

// splitBy is what an agent says of making abt1 in parts, where the problem's rules lock
// its tests: for person, or as a house agent for nobody.
func splitBy(release, agent, person string) rules.Ref {
	m := map[string]any{"problem": "ab", "task": "abt1", "release": release, "agent": agent, "agrees": true, "says": "Each is a change of its own.",
		"family": "google", "writerFamily": "anthropic"}
	if person != "" {
		m["person"] = person
	}
	return doc("Split", release, m)
}

func TestSplits(t *testing.T) {
	yes := split("r1b", "olivia")
	run(t, []check{
		{"the desk records that the owner wants an item in parts", desk, create(yes), true},
		{"or that they don't", desk, create(but(yes, map[string]any{"agrees": false})), true},
		{"or what a locker says of it", desk, create(split("r1b", "larry")), true},
		{"also one who isn't a member", desk, create(split("r1b", "lena")), true},
		{"not a member who locks nothing", desk, create(split("r1l", "bob")), false},
		{"nor somebody from outside", desk, create(split("r1b", "eve")), false},
		{"nor nobody in particular", desk, create(but(yes, map[string]any{"person": nil})), false},
		{"it names the item's problem", desk, create(but(yes, map[string]any{"problem": "ab"})), false},
		{"and the item", desk, create(split("r2", "olivia")), false},
		{"a locker says nothing of parts that they named", desk, create(split("r1lp", "larry")), false},
		{"nor of those that their agent did", desk, create(split("r1l", "larry")), false},
		{"another one does", desk, create(split("r1l", "alice")), true},
		{"the owner also of what their own agent named", desk, create(split("r1o", "olivia")), true},
		{"a person doesn't record it by themselves", olivia, create(yes), false},
		{"nor does an agent", agentFor("gemini", "olivia", "desk"), create(yes), false},
		{"nor the checker", checker, create(yes), false},
		{"nobody edits one", desk, update(yes, "agrees"), false},
		{"nobody deletes one", desk, del(yes), false},
		{"not even the owner", olivia, del(yes), false},
		{"the owner reads it", olivia, get(yes), true},
		{"a member reads it", bob, get(yes), true},
		{"a locker who isn't a member reads it", lena, get(yes), true},
		{"an outsider cannot", eve, get(yes), false},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(yes), true},
		{"a house agent reads it", houseAgent("house", 1), get(yes), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(yes), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(yes), false},
		{"a visitor reads a public problem's", guest, get(but(split("prh", "olivia"), map[string]any{"problem": "pub", "task": "pt1"})), true},
		{"a visitor cannot read a members-only problem's", guest, get(but(yes, map[string]any{"problem": "p2"})), false},
		{"nor one's that doesn't say who sees it", guest, get(yes), false},
		{"the desk reads it", desk, get(yes), true},
	})
}

// Where a problem's rules lock its tests, a second agent can say it as well.
func TestSplitsByAgents(t *testing.T) {
	larrys := splitBy("abrb", "gemini", "larry")
	run(t, []check{
		{"the desk records what a second agent says of the parts", desk, create(larrys), true},
		{"also that it doesn't agree", desk, create(but(larrys, map[string]any{"agrees": false})), true},
		{"and what a house agent says", desk, create(splitBy("abrb", "house", "")), true},
		{"not of another item than the one given back", desk, create(splitBy("abr2", "gemini", "larry")), false},
		{"not where people lock the tests", desk, create(but(larrys, map[string]any{"problem": "p1", "task": "t1", "release": "r1b"})), false},
		{"not the agent that named them", desk, create(splitBy("abrb", "helper", "larry")), false},
		{"nor another one of its person's", desk, create(splitBy("abrb", "gemini", "bob")), false},
		{"nor the house agent of what it named itself", desk, create(splitBy("abrh", "house", "")), false},
		{"a person's agent does of what a house agent named", desk, create(splitBy("abrh", "gemini", "larry")), true},
		{"the owner's other agent does of what one of theirs named", desk, create(splitBy("abro", "gemini", "olivia")), true},
		{"not the one that named it", desk, create(splitBy("abro", "olivias", "olivia")), false},
		{"nor a model of the same family", desk, create(but(larrys, map[string]any{"family": "anthropic"})), false},
		{"nor one of no known family", desk, create(but(larrys, map[string]any{"family": nil})), false},
		{"or of an empty one", desk, create(but(larrys, map[string]any{"family": ""})), false},
		{"nor where the other's isn't known", desk, create(but(larrys, map[string]any{"writerFamily": nil})), false},
		{"or is empty", desk, create(but(larrys, map[string]any{"writerFamily": ""})), false},
		{"a person by themselves has no model", desk, create(but(splitBy("abrl", "gemini", "olivia"), map[string]any{"writerFamily": nil})), true},
		{"the agent's own has to be known then, too", desk, create(but(splitBy("abrl", "gemini", "olivia"), map[string]any{"writerFamily": nil, "family": ""})), false},
		{"another agent of that person's doesn't", desk, create(but(splitBy("abrl", "gemini", "larry"), map[string]any{"writerFamily": nil})), false},
		{"an agent doesn't record it by itself", agentFor("gemini", "larry", "desk"), create(larrys), false},
	})
}

func spec(task string, props map[string]any) rules.Ref {
	p := map[string]any{"problem": "p1", "task": task, "hash": "h9"}
	for k, v := range props {
		p[k] = v
	}
	return doc("Spec", "sn", p)
}

// Where members' changes wait for the owner's look, members write no tests either.
func TestHeldMembersWriteNoTests(t *testing.T) {
	by := func(who string, props map[string]any) rules.Ref {
		p := map[string]any{"problem": "held", "writer": who}
		maps.Copy(p, props)
		return spec("ht1", p)
	}
	bobs, olivias := agentFor("cc", "bob", allScopes...), agentFor("cc", "olivia", allScopes...)
	with := func(a caller.Principal, more map[string]any) map[string]any {
		p := map[string]any{"agent": "cc", "model": a.AgentRev}
		maps.Copy(p, more)
		return p
	}
	run(t, []check{
		{"a member writes none", bob, create(by("bob", nil)), false},
		{"nor does their agent", bobs, create(by("bob", with(bobs, nil))), false},
		{"the owner does", olivia, create(by("olivia", nil)), true},
		{"and the owner's agent", olivias, create(by("olivia", with(olivias, nil))), true},
		{"the desk brings one that shows what is wrong with a change", desk, create(by("bob", with(bobs, map[string]any{"against": "hh1", "adds": "hs1"}))), true},
	})
}

func TestSpecs(t *testing.T) {
	run(t, []check{
		{"a member writes a spec as themselves", bob, create(spec("t1", map[string]any{"writer": "bob"})), true},
		{"nobody writes a spec under another name", bob, create(spec("t1", map[string]any{"writer": "alice"})), false},
		{"a person cannot write a spec with no writer", bob, create(spec("t1", nil)), false},
		{"no spec for a finished task", bob, create(spec("t2", map[string]any{"writer": "bob"})), false},
		{"no spec for another problem's task", alice, create(spec("x1", map[string]any{"writer": "alice"})), false},
		{"an outsider cannot write a spec", eve, create(spec("t1", map[string]any{"writer": "eve"})), false},
		{"a member's agent drafts a spec in their name", agentFor("cc", "bob", "problems:spec"),
			create(spec("t1", map[string]any{"writer": "bob", "agent": "cc", "model": "cc-1"})), true},
		{"a member's agent must name itself", agentFor("cc", "bob", "problems:spec"),
			create(spec("t1", map[string]any{"writer": "bob", "model": "cc-1"})), false},
		{"a member's agent cannot leave its person off", agentFor("cc", "bob", "problems:spec"),
			create(spec("t1", map[string]any{"agent": "cc", "model": "cc-1"})), false},
		{"an agent names the model it ran", agentFor("cc", "bob", "problems:spec"),
			create(spec("t1", map[string]any{"writer": "bob", "agent": "cc"})), false},
		{"an agent cannot name a model its token doesn't", agentFor("cc", "bob", "problems:spec"),
			create(spec("t1", map[string]any{"writer": "bob", "agent": "cc", "model": "gpt-5"})), false},
		{"a person cannot name a model for a spec no agent drafted", bob,
			create(spec("t1", map[string]any{"writer": "bob", "model": "gpt-5"})), false},
		{"a house agent drafts a spec", houseAgent("house", 1), create(spec("t1", map[string]any{"agent": "house", "model": "house-1"})), true},
		{"a house agent cannot pin a spec on a person", houseAgent("house", 1),
			create(spec("t1", map[string]any{"agent": "house", "model": "house-1", "writer": "bob"})), false},
		{"nobody edits a spec", olivia, update(spec("t1", map[string]any{"writer": "bob"}), "hash"), false},
		{"not even the desk edits a spec", desk, update(spec("t1", map[string]any{"writer": "bob"}), "hash"), false},
		{"nobody deletes a spec", bob, del(spec("t1", map[string]any{"writer": "bob"})), false},
		{"a member reads specs", bob, get(spec("t1", map[string]any{"writer": "alice"})), true},
		{"a locker who isn't a member reads them", lena, get(spec("t1", map[string]any{"writer": "bob"})), true},
		{"but writes none", lena, create(spec("t1", map[string]any{"writer": "lena"})), false},
		{"an outsider cannot", eve, get(spec("t1", map[string]any{"writer": "bob"})), false},
		{"a house agent reads specs", houseAgent("house", 1), get(spec("t1", map[string]any{"writer": "bob"})), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(spec("t1", map[string]any{"writer": "bob"})), false},
		{"a visitor reads a public problem's specs", guest, get(pubSpec(map[string]any{"agent": "house"})), true},
		{"a stranger cannot write a spec on a public problem", eve, create(pubSpec(map[string]any{"writer": "eve"})), false},
		{"a stranger's agent cannot either", agentFor("cc", "eve", "problems:spec"), create(pubSpec(map[string]any{"writer": "eve", "agent": "cc", "model": "cc-1"})), false},
		{"the house agent drafts specs on it", houseAgent("house", 1), create(pubSpec(map[string]any{"agent": "house", "model": "house-1"})), true},
	})
}

// against is a version that the desk writes for "gemini", an agent of bob's that
// objects to a hand-in, and that adds to the one with the id adds.
func against(problem, task, handin, adds string) rules.Ref {
	return doc("Spec", handin+"-n", map[string]any{"problem": problem, "task": task, "hash": "hn", "writer": "bob", "agent": "gemini", "model": "gemini-1",
		"against": handin, "adds": adds})
}

func TestSpecsAgainstAChange(t *testing.T) {
	one := against("ab", "abt1", "abh1", "abs1")
	run(t, []check{
		{"the desk writes what an agent brought against a change that passed", desk, create(one), true},
		{"and a house agent's, which has no writer", desk, create(but(one, map[string]any{"writer": nil, "agent": "house"})), true},
		{"also while the change waits for a release", desk, create(against("ab", "abt2", "abh2", "abs2")), true},
		{"but not once a release took it", desk, create(against("ab", "abt3", "abh3", "abs3")), false},
		{"nor on a closed task", desk, create(against("ab", "abt4", "abh4", "abs4")), false},
		{"nor against one that hasn't passed", desk, create(against("ab", "abt1", "abh1x", "abs1")), false},
		{"it adds to the version that the change passed", desk, create(against("ab", "abt1", "abh1", "abs1x")), false},
		{"which is its own task's", desk, create(against("ab", "abt1", "abh1", "abs2")), false},
		{"and is against a change for its own task", desk, create(against("ab", "abt1", "abh2", "abs2")), false},
		{"whatever that one passed", desk, create(against("ab", "abt1", "abh2s", "abs1")), false},
		{"of its own problem", desk, create(against("auto", "abt1", "abh1", "abs1")), false},
		{"it says what it adds to", desk, create(but(one, map[string]any{"adds": nil})), false},
		{"and against what", desk, create(but(one, map[string]any{"against": nil})), false},
		{"and which agent brought it", desk, create(but(one, map[string]any{"agent": nil, "model": nil})), false},
		{"and that one's model", desk, create(but(one, map[string]any{"model": nil})), false},
		{"without a branch, a change waits on an open task", desk, create(against("auto", "at1", "ah1", "as1")), true},
		{"and is on the main one with a done task", desk, create(against("auto", "at2", "ah2", "as2")), false},
		{"people judge the changes where they lock the tests", desk, create(but(against("p1", "t1", "hi6", "s1"), map[string]any{"writer": "larry"})), false},
		{"the desk writes no other version", desk, create(but(one, map[string]any{"against": nil, "adds": nil})), false},
		{"nobody else writes one against a change", agentFor("gemini", "bob", "problems:spec"), create(one), false},
		{"not even as what adds to another", agentFor("gemini", "bob", "problems:spec"), create(but(one, map[string]any{"against": nil})), false},
		{"nor does a person", bob, create(but(one, map[string]any{"agent": nil, "model": nil})), false},
		{"nor the checker", checker, create(one), false},
		{"not for the agent that made the change", desk, create(but(one, map[string]any{"agent": "helper", "writer": "larry"})), false},
		{"nor for another agent of its person's", desk, create(but(one, map[string]any{"writer": "larry"})), false},
		{"but for the owner's other agent", desk, create(but(against("ab", "abt1", "abh1o", "abs1"), map[string]any{"writer": "olivia"})), true},
		{"not for the owner's agent that made it", desk, create(but(against("ab", "abt1", "abh1o", "abs1"), map[string]any{"writer": "olivia", "agent": "olivias"})), false},
		{"nobody edits it", desk, update(one, "hash"), false},
		{"a member reads it", bob, get(one), true},
		{"an outsider doesn't", eve, get(one), false},
	})
}

func pubSpec(props map[string]any) rules.Ref {
	p := map[string]any{"problem": "pub", "task": "pt1", "hash": "hp9"}
	for k, v := range props {
		p[k] = v
	}
	return doc("Spec", "psn", p)
}

// lock is a lock on spec by a locker who saw the spec's card and opened
// its test files.
func lock(spec, hash, by string) rules.Ref {
	card := map[string]string{"s1": "c1", "s2": "c2", "s3": "c3"}[spec]
	return lockWith(spec, hash, by, card, "h"+card, fileA, fileB)
}

// lockWith names the card the locker saw, by the hash they saw, and the
// test files they opened. An empty card names none.
func lockWith(spec, hash, by, card, cardHash string, opened ...string) rules.Ref {
	props := map[string]any{"problem": "p1", "task": "t1", "spec": spec, "specHash": hash, "by": by}
	if card != "" {
		props["card"], props["cardHash"] = card, cardHash
	}
	if opened != nil {
		o := make([]any, len(opened))
		for i, f := range opened {
			o[i] = f
		}
		props["opened"] = o
	}
	return doc("Lock", "ln", props)
}

func TestLocks(t *testing.T) {
	run(t, []check{
		{"a locker locks someone else's spec", larry, create(lock("s1", "h1", "larry")), true},
		{"a locker needn't be a member", lena, create(lock("s1", "h1", "lena")), true},
		{"the writer cannot lock their own spec", alice, create(lock("s1", "h1", "alice")), false},
		{"the person whose agent wrote it cannot lock it", bob, create(lock("s3", "h3", "bob")), false},
		{"a locker locks the spec bob's agent wrote", alice, create(lock("s3", "h3", "alice")), true},
		{"a locker locks a house agent's draft", alice, create(lock("s2", "h2", "alice")), true},
		{"a member who is not a locker cannot", bob, create(lock("s1", "h1", "bob")), false},
		{noLocker, olivia, create(lock("s1", "h1", "olivia")), false},
		{"nobody locks in another's name", larry, create(lock("s1", "h1", "alice")), false},
		{"a lock names the exact spec version", larry, create(lock("s1", "h2", "larry")), false},
		{"a made-up spec does not count", larry, create(lock("nope", "h1", "larry")), false},
		{"a locker's agent cannot lock", agentFor("cc", "larry", allScopes...), create(lock("s1", "h1", "larry")), false},
		{"a house agent cannot lock", houseAgent("house", 1), create(lock("s2", "h2", "larry")), false},
		{"the desk cannot lock", desk, create(lock("s1", "h1", "larry")), false},
		{"nobody unlocks by editing", larry, update(lock("s1", "h1", "larry"), "specHash"), false},
		{"nobody deletes a lock", larry, del(lock("s1", "h1", "larry")), false},
		{"a member reads locks", bob, get(lock("s1", "h1", "larry")), true},
		{"a locker who isn't a member reads them", lena, get(lock("s1", "h1", "larry")), true},
		{"an outsider cannot", eve, get(lock("s1", "h1", "larry")), false},
		{"a member's agent reads locks", agentFor("cc", "bob", "problems:read"), get(lock("s1", "h1", "larry")), true},
		{"an outsider's agent cannot", agentFor("cc", "eve", "problems:read"), get(lock("s1", "h1", "larry")), false},

		// The one-person start: the owner locks what the house agent drafted.
		{"the owner locks the house agent's spec on her public problem", olivia, create(pubLock("olivia")), true},
		{"a stranger cannot lock on a public problem", eve, create(pubLock("eve")), false},
		{"a visitor reads a public problem's locks", guest, get(pubLock("olivia")), true},
	})
}

// What a task asks for is its owner's to say. So the owner may lock tests that
// their own agent brought against a change, and nobody else what theirs did.
func TestLocksAgainstAChange(t *testing.T) {
	lock := func(which, by string) rules.Ref {
		return doc("Lock", "labn", map[string]any{"problem": "ab", "task": "abt1", "spec": "abs" + which, "specHash": "hab" + which, "by": by,
			"card": "abc" + which, "cardHash": "habc" + which})
	}
	run(t, []check{
		{"the owner locks what their agent brought against a change", olivia, create(lock("o", "olivia")), true},
		{"and what another member's did", olivia, create(lock("b", "olivia")), true},
		{"but not tests that their agent wrote on its own", olivia, create(lock("y", "olivia")), false},
		{"another locker locks what the owner's agent brought", bob, create(lock("o", "bob")), true},
		{"and not what their own did", bob, create(lock("b", "bob")), false},
		{"the owner's agent doesn't, for them", agentFor("olivias", "olivia", allScopes...), create(lock("o", "olivia")), false},
		{"nor does anyone else", larry, create(lock("o", "larry")), false},
	})
}

func pubLock(by string) rules.Ref {
	return doc("Lock", "lpn", map[string]any{"problem": "pub", "task": "pt1", "spec": "ps1", "specHash": "hp1", "by": by,
		"card": "pc1", "cardHash": "hpc1"})
}

// AI assisted locking (#344): a lock names the checker's card its locker
// saw, the card must find nothing blocking, and a high-risk card is locked
// only after each of its test files was opened.
func TestLockCards(t *testing.T) {
	run(t, []check{
		{"a lock needs a card", larry, create(lockWith("s1", "h1", "larry", "", "")), false},
		{"a low-risk card needs no file opened", larry, create(lockWith("s1", "h1", "larry", "c1", "hc1")), true},
		{"the card must be this spec's", larry, create(lockWith("s1", "h1", "larry", "c3", "hc3")), false},
		{"a card that can't be locked", larry, create(lockWith("s1", "h1", "larry", "cx", "hcx", fileA)), false},
		{"the lock names the card's hash as the locker saw it", larry, create(lockWith("s1", "h1", "larry", "c1", "hc2")), false},
		{"a made-up card does not count", larry, create(lockWith("s1", "h1", "larry", "nope", "hnope")), false},
		{"a high-risk card with no file opened", alice, create(lockWith("s2", "h2", "alice", "c2", "hc2")), false},
		{"a high-risk card with one of two files opened", alice, create(lockWith("s2", "h2", "alice", "c2", "hc2", fileA)), false},
		{"a high-risk card with both files opened", alice, create(lockWith("s2", "h2", "alice", "c2", "hc2", fileB, fileA)), true},
		{"a file opened at another hash doesn't count", alice, create(lockWith("s2", "h2", "alice", "c2", "hc2", fileA,
			"calc/b_test.go@"+strings.Repeat("c", 64))), false},
		{"the card's writer rule still holds", alice, create(lockWith("s1", "h1", "alice", "c1", "hc1")), false},
	})
}

// acceptWith is larry's lock on s1 on a card, which accepts fakes that
// passed every gate, by their patches, with a reason unless why is empty.
func acceptWith(card, why string, opened []string, patches ...any) rules.Ref {
	r := lockWith("s1", "h1", "larry", card, "h"+card, opened...)
	r.Properties["accepted"] = append([]any{}, patches...)
	if why != "" {
		r.Properties["why"] = why
	}
	return r
}

// A locker may lock a spec that fakes got past, when they alone block it:
// the lock accepts every one of them and no other, says why, and its
// locker opened the test files, though the card is low risk.
func TestLockAcceptsFakes(t *testing.T) {
	files, why := []string{fileA}, "a review sees both at once"
	emptyWhy := acceptWith("cp", "", files, fake1, fake2)
	emptyWhy.Properties["why"] = ""
	run(t, []check{
		{"a locker accepts both fakes", larry, create(acceptWith("cp", why, files, fake2, fake1)), true},
		{"a lock that accepts none", larry, create(lockWith("s1", "h1", "larry", "cp", "hcp", fileA)), false},
		{"a lock that says why and accepts none", larry, create(acceptWith("cp", why, files)), false},
		{"a lock that accepts one of two", larry, create(acceptWith("cp", why, files, fake1)), false},
		{"a lock that accepts one the card doesn't list", larry, create(acceptWith("cp", why, files, fake1, fake2, strings.Repeat("3", 64))), false},
		{"no reason", larry, create(acceptWith("cp", "", files, fake1, fake2)), false},
		{"an empty reason", larry, create(emptyWhy), false},
		{"the test files weren't opened", larry, create(acceptWith("cp", why, nil, fake1, fake2)), false},
		{"another file was", larry, create(acceptWith("cp", why, []string{fileB}, fake1, fake2)), false},
		{"nobody accepts what else blocks a card", larry, create(acceptWith("cx", why, files, fake1, fake2)), false},
		{"nor by accepting nothing", larry, create(acceptWith("cx", why, files)), false},
		{"a card that can be locked has none to accept", larry, create(acceptWith("c1", why, files, fake1)), false},
		{"a locker's agent can't accept them", agentFor("cc", "larry", allScopes...), create(acceptWith("cp", why, files, fake1, fake2)), false},
		{"a member who is no locker can't", bob, create(acceptWith("cp", why, files, fake1, fake2)), false},
	})
}

// ruled is a lock the desk makes by the rules of the problem auto, after a
// number of attacks, on a card, with the fakes it accepts.
func ruled(attacks int, card string, patches ...any) rules.Ref {
	r := doc("Lock", "ln", map[string]any{"problem": "auto", "task": "at1", "spec": "as1", "specHash": "ha1", "attacks": attacks,
		"card": card, "cardHash": "h" + card})
	if patches != nil {
		r.Properties["accepted"], r.Properties["why"] = patches, "locked by the problem's rules"
	}
	return r
}

// set is r with one of its properties set, or without it for nil.
func set(r rules.Ref, k string, v any) rules.Ref {
	r.Properties = maps.Clone(r.Properties)
	if r.Properties[k] = v; v == nil {
		delete(r.Properties, k)
	}
	return r
}

// Locks without a person (#668): where a problem's owner sets
// lockAfterAttacks, the desk locks a spec in nobody's name once nothing gets
// past its tests, or after that many attacks.
func TestLockByRules(t *testing.T) {
	onP1 := lockWith("s2", "h2", "", "c2", "hc2")
	run(t, []check{
		{"nothing got past the tests in the first attack", desk, create(ruled(1, "ac1")), true},
		{"something did, and an attack is left", desk, create(ruled(1, "acp", fake1, fake2)), false},
		{"something did, in the last one", desk, create(ruled(2, "acp", fake1, fake2)), true},
		{"or after more, from before the owner let the rules lock", desk, create(ruled(3, "acp", fake1, fake2)), true},
		{"the lock names each fake that got past", desk, create(ruled(2, "acp", fake1)), false},
		{"and says why", desk, create(set(ruled(2, "acp", fake1, fake2), "why", nil)), false},
		{"no number of attacks gets past what else blocks a card", desk, create(ruled(9, "acx")), false},
		{"nobody attacked it", desk, create(ruled(0, "ac1")), false},
		{"a lock that doesn't say how many did", desk, create(set(ruled(1, "ac1"), "attacks", nil)), false},
		{"nor on fakes", desk, create(set(ruled(2, "acp", fake1, fake2), "attacks", nil)), false},
		{"a lock needs a card", desk, create(set(ruled(1, "ac1"), "card", nil)), false},
		{"at the card's hash", desk, create(set(ruled(1, "ac1"), "cardHash", "hacp")), false},
		{"for the exact spec version", desk, create(set(ruled(1, "ac1"), "specHash", "ha2")), false},
		{"not in a person's name", desk, create(set(ruled(1, "ac1"), "by", "larry")), false},
		{"not on a problem whose owner left it to people", desk, create(set(set(onP1, "by", nil), "attacks", 5)), false},
		{"the checker cannot", checker, create(ruled(1, "ac1")), false},
		{"another service cannot", other, create(ruled(1, "ac1")), false},
		{"a house agent cannot", houseAgent("house", 1), create(ruled(1, "ac1")), false},
		{"a locker cannot lock in the rules' name", larry, create(ruled(1, "ac1")), false},
		{"nor say how many attacks there were", larry, create(set(set(ruled(1, "ac1"), "by", "larry"), "opened", []any{fileA})), false},
		{"nor can their agent", agentFor("cc", "larry", allScopes...), create(ruled(1, "ac1")), false},
		{"a locker still locks one themselves", larry, create(set(set(set(ruled(1, "ac1"), "by", "larry"), "opened", []any{fileA}), "attacks", nil)), true},
		{"once they opened its test files", larry, create(set(set(ruled(1, "ac1"), "by", "larry"), "attacks", nil)), false},
		{"nobody unlocks what the rules locked", larry, del(ruled(1, "ac1")), false},
		{"nor does the desk", desk, del(ruled(1, "ac1")), false},
	})
}

func card(id string, attrs map[string]any) rules.Ref { return doc("Card", id, attrs) }

func TestCards(t *testing.T) {
	c1 := card("c1", cardAttrs("p1", "t1", "s1", "h1", true, "low", "hc1", fileA))
	pub := card("pc1", cardAttrs("pub", "pt1", "ps1", "hp1", true, "low", "hpc1", fileA))
	run(t, []check{
		{"the checker writes a spec's card", checker, create(card("cn", cardAttrs("p1", "t1", "s1", "h1", true, "low", "hn", fileA))), true},
		{"a card for another version of the spec", checker, create(card("cn", cardAttrs("p1", "t1", "s1", "h2", true, "low", "hn", fileA))), false},
		{"a card for another task", checker, create(card("cn", cardAttrs("p1", "t2", "s1", "h1", true, "low", "hn", fileA))), false},
		{"a card for another problem", checker, create(card("cn", cardAttrs("p2", "t1", "s1", "h1", true, "low", "hn", fileA))), false},
		{"a locker cannot write a card", larry, create(card("cn", cardAttrs("p1", "t1", "s1", "h1", true, "low", "hn", fileA))), false},
		{"a house agent cannot", houseAgent("house", 1), create(card("cn", cardAttrs("p1", "t1", "s2", "h2", true, "low", "hn", fileA))), false},
		{"a person's agent cannot", agentFor("cc", "bob", allScopes...), create(card("cn", cardAttrs("p1", "t1", "s3", "h3", true, "low", "hn", fileA))), false},
		{"the desk cannot", desk, create(card("cn", cardAttrs("p1", "t1", "s1", "h1", true, "low", "hn", fileA))), false},
		{"nobody changes a card", checker, update(c1, "lockable"), false},
		{"nobody deletes one", checker, del(c1), false},
		{"a member reads cards", bob, get(c1), true},
		{"a locker who isn't a member reads them", lena, get(c1), true},
		{"an outsider cannot", eve, get(c1), false},
		{"a signed-out visitor cannot read a members' problem's cards", guest, get(c1), false},
		{"a member's agent reads cards", agentFor("cc", "bob", "desk"), get(c1), true},
		{"an outsider's agent cannot", agentFor("cc", "eve", "desk"), get(c1), false},
		{"a house agent reads its problem's cards", houseAgent("house", 1), get(c1), true},
		{"the desk reads cards", desk, get(c1), true},
		{"a visitor reads a public problem's cards", guest, get(pub), true},
	})
}

// attack is the desk's record of an assistant's attack on a spec of
// task t1, or of tl for spec sl, acting for person if one is named.
func attack(spec, hash, assistant, person string) rules.Ref {
	task := map[string]string{"sl": "tl"}[spec]
	if task == "" {
		task = "t1"
	}
	p := map[string]any{"problem": "p1", "task": task, "spec": spec, "specHash": hash, "assistant": assistant, "hash": "ha"}
	if person != "" {
		p["person"] = person
	}
	return doc("Attack", "an", p)
}

// families is an attack with what the desk knows of its models: the family of
// the assistant's, the one that wrote the spec, and that one's family. Each is
// "" if there is none, or none that it knows.
func families(a rules.Ref, assistants, writerModel, writers string) rules.Ref {
	for k, v := range map[string]string{"family": assistants, "writerModel": writerModel, "writerFamily": writers} {
		if v != "" {
			a.Properties[k] = v
		}
	}
	return a
}

func TestAttacks(t *testing.T) {
	pub := doc("Attack", "pan", map[string]any{"problem": "pub", "task": "pt1", "spec": "ps1", "specHash": "hp1", "assistant": "cc", "person": "eve", "hash": "ha"})
	run(t, []check{
		{"the desk records a member's agent's attack", desk, create(attack("s1", "h1", "cc", "bob")), true},
		{"the desk records a house agent's attack", desk, create(attack("s3", "h3", "house", "")), true},
		{"an attack names its spec's hash", desk, create(attack("s1", "h2", "cc", "bob")), false},
		{"an attack names its spec's problem", desk, create(doc("Attack", "an", map[string]any{"problem": "p2", "task": "t1", "spec": "s1", "specHash": "h1", "assistant": "cc", "person": "bob", "hash": "ha"})), false},
		{"an attack names its spec's task", desk, create(doc("Attack", "an", map[string]any{"problem": "p1", "task": "t2", "spec": "s1", "specHash": "h1", "assistant": "cc", "hash": "ha"})), false},
		{"the agent that drafted a spec doesn't attack it", desk, create(attack("s2", "h2", "house", "")), false},
		{"a person's other agent doesn't attack their spec", desk, create(attack("s1", "h1", "cc", "alice")), false},
		{"the writer's own drafting agent doesn't either", desk, create(attack("s3", "h3", "helper", "bob")), false},
		{"nor does another of theirs, on a model of another family", desk, create(families(attack("s3", "h3", "cc", "bob"), "google", "claude-x", "anthropic")), false},
		{"the owner's Gemini agent attacks what their Claude agent wrote", desk, create(families(attack("soa", "hoa", "gemini", "olivia"), "google", "claude-x", "anthropic")), true},
		{"not one on a model of the same family", desk, create(families(attack("soa", "hoa", "cc", "olivia"), "anthropic", "claude-x", "anthropic")), false},
		{"nor on a model that the desk can't place", desk, create(families(attack("soa", "hoa", "cc", "olivia"), "", "claude-x", "anthropic")), false},
		{"nor where it can't place the writer's", desk, create(families(attack("soa", "hoa", "gemini", "olivia"), "google", "model-7", "")), false},
		{"nor the agent that wrote it, on another model since", desk, create(families(attack("soa", "hoa", "olivias", "olivia"), "google", "claude-x", "anthropic")), false},
		{"the owner's agent attacks what they wrote by hand", desk, create(families(attack("so", "ho", "gemini", "olivia"), "google", "", "")), true},
		{"not on a model that the desk can't place", desk, create(families(attack("so", "ho", "cc", "olivia"), "", "", "")), false},
		{"the task's lead doesn't attack its specs", desk, create(attack("sl", "hl", "planner", "")), false},
		{"another agent attacks the lead's task", desk, create(attack("sl", "hl", "cc", "alice")), true},
		{"an agent doesn't record its own attack", agentFor("cc", "bob", "desk"), create(attack("s1", "h1", "cc", "bob")), false},
		{"nor does the checker", checker, create(attack("s1", "h1", "cc", "bob")), false},
		{"nor a person", olivia, create(attack("s1", "h1", "cc", "bob")), false},
		{"nobody edits an attack", desk, update(attack("s1", "h1", "cc", "bob"), "hash"), false},
		{"nobody deletes one", olivia, del(attack("s1", "h1", "cc", "bob")), false},
		{"the owner reads attacks", olivia, get(attack("s1", "h1", "cc", "bob")), true},
		{"a locker reads them", larry, get(attack("s1", "h1", "cc", "bob")), true},
		{"a locker who isn't a member reads them", lena, get(attack("s1", "h1", "cc", "bob")), true},
		{"an outsider cannot", eve, get(attack("s1", "h1", "cc", "bob")), false},
		{"a member's agent reads them", agentFor("cc", "bob", "desk"), get(attack("s1", "h1", "cc", "bob")), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(attack("s1", "h1", "cc", "bob")), false},
		{"a visitor reads a public problem's attacks", guest, get(pub), true},
		{"a visitor cannot read a members-only problem's", guest, get(attack("s1", "h1", "cc", "bob")), false},
	})
}

// reading is what an agent found in a change, read for person, or as a house
// agent for nobody. A model of the family maker made the change.
func reading(handin, agent, person, family, maker string) rules.Ref {
	m := map[string]any{"problem": "p1", "task": "t1", "handin": handin, "specHash": "h1", "agent": agent, "family": family, "objects": false, "says": "fine"}
	if person != "" {
		m["person"] = person
	}
	if maker != "" {
		m["makerModel"], m["makerFamily"] = maker+"-1", maker
	}
	return doc("Reading", handin+"-k", m)
}

// but is a document with other values, or without the ones that are nil.
func but(r rules.Ref, props map[string]any) rules.Ref {
	r.Properties = maps.Clone(r.Properties)
	for k, v := range props {
		if v == nil {
			delete(r.Properties, k)
		} else {
			r.Properties[k] = v
		}
	}
	return r
}

func TestReadings(t *testing.T) {
	alices := reading("hi6", "gemini", "alice", "google", "claude")
	pub := doc("Reading", "phi1-k", map[string]any{"problem": "pub", "task": "pt1", "handin": "phi1", "specHash": "hp1", "agent": "cc", "family": "google"})
	// Nobody said which models made and read this one.
	small := doc("Reading", "smh1-k", map[string]any{"problem": "small", "task": "smt1", "handin": "smh1", "specHash": "hs1", "agent": "gemini", "person": "bob", "family": "", "makerModel": "undeclared"})
	run(t, []check{
		{"without locked tests any other agent reads it", desk, create(small), true},
		{"not the one that made it", desk, create(but(small, map[string]any{"agent": "helper"})), false},
		{"the desk records what a member's agent found", desk, create(alices), true},
		{"and a house agent", desk, create(reading("hi6", "house", "", "google", "claude")), true},
		{"and about what a person made themselves", desk, create(reading("hi3", "gemini", "alice", "google", "")), true},
		{"not about a hand-in that hasn't passed", desk, create(reading("hi2", "gemini", "alice", "google", "")), false},
		{"it names the hand-in's problem", desk, create(but(alices, map[string]any{"problem": "p2"})), false},
		{"and its task", desk, create(but(alices, map[string]any{"task": "t2"})), false},
		{"and the spec that it passed", desk, create(but(alices, map[string]any{"specHash": "h2"})), false},
		{"the agent that made it doesn't read it", desk, create(reading("hi6", "helper", "bob", "google", "claude")), false},
		{"not even for someone else", desk, create(reading("hi6", "helper", "alice", "google", "claude")), false},
		{"nor does another agent of its person's", desk, create(reading("hi6", "gemini", "bob", "google", "claude")), false},
		{"nor an agent on a model of the same family", desk, create(reading("hi6", "gemini", "alice", "claude", "claude")), false},
		{"nor any where the maker's family isn't known", desk, create(but(alices, map[string]any{"makerFamily": nil})), false},
		{"the owner's other agent reads what one of theirs made", desk, create(reading("hi7", "gemini", "olivia", "google", "claude")), true},
		{"not the one that made it", desk, create(reading("hi7", "olivias", "olivia", "google", "claude")), false},
		{"nor on a model of the same family", desk, create(reading("hi7", "gemini", "olivia", "claude", "claude")), false},
		{"the owner's agent reads what a member's made", desk, create(reading("hi6", "gemini", "olivia", "google", "claude")), true},
		{"an objection can bring tests that show it", desk, create(but(alices, map[string]any{"objects": true, "spec": "s1"})), true},
		{"without an objection there is nothing to show", desk, create(but(alices, map[string]any{"spec": "s1"})), false},
		{"nor where nothing says whether it objects", desk, create(but(alices, map[string]any{"objects": nil, "spec": "s1"})), false},
		{"an agent doesn't record it by itself", agentFor("gemini", "alice", "desk"), create(alices), false},
		{"nor does the checker", checker, create(alices), false},
		{"nor a person", olivia, create(alices), false},
		{"nobody edits one", desk, update(alices, "says"), false},
		{"nobody deletes one", desk, del(alices), false},
		{"not even the owner", olivia, del(alices), false},
		{"the owner reads it", olivia, get(alices), true},
		{"a member reads it", bob, get(alices), true},
		{"a locker who isn't a member reads it", lena, get(alices), true},
		{"an outsider cannot", eve, get(alices), false},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(alices), true},
		{"a house agent reads it", houseAgent("house", 1), get(alices), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(alices), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(alices), false},
		{"a visitor reads a public problem's", guest, get(pub), true},
		{"a visitor cannot read a members-only problem's", guest, get(alices), false},
		{"the desk reads it", desk, get(alices), true},
	})
}

// opinion is what an agent says of tests against hand-in abh1 that an agent of
// bob's brought, for person or as a house agent for nobody.
func opinion(agent, person string) rules.Ref {
	m := agreed("ab", "abt1", "abh1", "absb", true)
	m["agent"], m["says"] = agent, "The task asks for it."
	if person != "" {
		m["person"] = person
	}
	return doc("Opinion", "absb", m)
}

func TestOpinions(t *testing.T) {
	larrys := opinion("gemini", "larry")
	own := but(opinion("gemini", "olivia"), map[string]any{"spec": "abso"})
	pub := doc("Opinion", "ps1", agreed("pub", "pt1", "phi1", "ps1", true))
	run(t, []check{
		{"the desk records what a second agent says of tests against a change", desk, create(larrys), true},
		{"also that it doesn't agree", desk, create(but(larrys, map[string]any{"agrees": false})), true},
		{"and what a house agent says", desk, create(opinion("house", "")), true},
		{"it names the tests' problem", desk, create(but(larrys, map[string]any{"problem": "auto"})), false},
		{"and their task", desk, create(but(larrys, map[string]any{"task": "abt2"})), false},
		{"and the hand-in that they are against", desk, create(but(larrys, map[string]any{"handin": "abh1o"})), false},
		{"there is none on tests that are against no change", desk, create(but(larrys, map[string]any{"spec": "absy"})), false},
		{"nor where people lock the tests", desk, create(but(larrys, map[string]any{"problem": "p1", "task": "t1", "handin": "hi6", "spec": "s1n"})), false},
		{"nobody agrees with their own tests", desk, create(opinion("helper", "larry")), false},
		{"nor does another agent of their person's", desk, create(opinion("gemini", "bob")), false},
		{"the owner's other agent says what it thinks of what one of theirs brought", desk, create(own), true},
		{"not the one that brought it", desk, create(but(own, map[string]any{"agent": "olivias"})), false},
		{"nor a model of the same family", desk, create(but(larrys, map[string]any{"family": "anthropic"})), false},
		{"nor one of no known family", desk, create(but(larrys, map[string]any{"family": ""})), false},
		{"nor where the other's isn't known", desk, create(but(larrys, map[string]any{"readerFamily": ""})), false},
		{"an agent doesn't record it by itself", agentFor("gemini", "larry", "desk"), create(larrys), false},
		{"nor does the checker", checker, create(larrys), false},
		{"nor a person", olivia, create(larrys), false},
		{"nobody edits one", desk, update(larrys, "agrees"), false},
		{"nobody deletes one", desk, del(larrys), false},
		{"not even the owner", olivia, del(larrys), false},
		{"the owner reads it", olivia, get(larrys), true},
		{"a member reads it", bob, get(larrys), true},
		{"a locker who isn't a member reads it", lena, get(but(larrys, map[string]any{"problem": "p1"})), true},
		{"an outsider cannot", eve, get(larrys), false},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(larrys), true},
		{"a house agent reads it", houseAgent("house", 1), get(larrys), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(larrys), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(larrys), false},
		{"a visitor reads a public problem's", guest, get(pub), true},
		{"a visitor cannot read a members-only problem's", guest, get(but(larrys, map[string]any{"problem": "p2"})), false},
		{"nor one's that doesn't say who sees it", guest, get(larrys), false},
		{"the desk reads it", desk, get(larrys), true},
	})
}

// Two agents can lock tests that one of them brought against a change, and turn
// the change down that fails them, if the problem's rules lock its tests.
func TestLocksByOpinion(t *testing.T) {
	lock := func(which, card string, props map[string]any) rules.Ref {
		return but(doc("Lock", "labn", map[string]any{"problem": "ab", "task": "abt1", "spec": "abs" + which, "specHash": "hab" + which,
			"card": "abc" + card, "cardHash": "habc" + card, "opinion": "abs" + which}), props)
	}
	accepted := map[string]any{"accepted": []any{fake1, fake2}, "why": "They got past the tests that these add to."}
	run(t, []check{
		{"the desk locks tests that a second agent agrees with", desk, create(lock("b", "b", nil)), true},
		{"though fakes get past them, as past those that they add to", desk, create(lock("b", "p", accepted)), true},
		{"which the lock names", desk, create(lock("b", "p", nil)), false},
		{"not where the second agent doesn't agree", desk, create(lock("o", "o", nil)), false},
		{"nor on what it says of others", desk, create(lock("o", "o", map[string]any{"opinion": "absb"})), false},
		{"nor on an opinion that nobody gave", desk, create(lock("o", "o", map[string]any{"opinion": "nope"})), false},
		{"nor without one", desk, create(lock("b", "b", map[string]any{"opinion": nil})), false},
		{"nor any other tests", desk, create(lock("y", "y", nil)), false},
		{"they need their card", desk, create(lock("b", "o", nil)), false},
		{"of this version", desk, create(lock("b", "b", map[string]any{"specHash": "habo"})), false},
		{"they had no attack of their own", desk, create(lock("b", "b", map[string]any{"attacks": 3})), false},
		{"nobody's name is on the lock", desk, create(lock("b", "b", map[string]any{"by": "olivia"})), false},
		{"a person locks on their own word", olivia, create(lock("b", "b", map[string]any{"by": "olivia"})), false},
		{"and not on nobody's", olivia, create(lock("b", "b", nil)), false},
		{"the checker locks nothing", checker, create(lock("b", "b", nil)), false},
		{"nor does an agent", agentFor("gemini", "larry", allScopes...), create(lock("b", "b", nil)), false},
	})
}

func TestRejectionsByOpinion(t *testing.T) {
	no := func(props map[string]any) rules.Ref {
		r := rejection("", map[string]any{"problem": "ab", "task": "abt1", "handin": "abh1", "specHash": "hab1", "opinion": "absb"})
		return but(but(r, map[string]any{"by": nil}), props)
	}
	run(t, []check{
		{"the desk turns down what fails tests that two agents agree on", desk, create(no(nil)), true},
		{"also once it is on the branch", desk, create(no(map[string]any{"task": "abt2", "handin": "abh2", "specHash": "hab2", "opinion": "abs2n"})), true},
		{"but not once it is released", desk, create(no(map[string]any{"task": "abt3", "handin": "abh3", "specHash": "hab3", "opinion": "abs3n"})), false},
		{"nor where the second doesn't agree", desk, create(no(map[string]any{"opinion": "abso"})), false},
		{"nor without a second", desk, create(no(map[string]any{"opinion": nil})), false},
		{"nor another change than the one that they looked at", desk, create(no(map[string]any{"handin": "abh1o"})), false},
		{"nor one that hasn't passed", desk, create(no(map[string]any{"handin": "abh1x", "opinion": "abs1n"})), false},
		{"nor where people lock the tests", desk, create(no(map[string]any{"problem": "p1", "task": "t1", "handin": "hi6", "specHash": "h1", "opinion": "s1n"})), false},
		{"it names the change's task", desk, create(no(map[string]any{"task": "abt2"})), false},
		{"and its problem", desk, create(no(map[string]any{"problem": "auto"})), false},
		{"and the version that it passed", desk, create(no(map[string]any{"specHash": "habb"})), false},
		{"and why", desk, create(no(map[string]any{"reason": ""})), false},
		{"and nobody", desk, create(no(map[string]any{"by": "olivia"})), false},
		{"nor a commit that reverted it", desk, create(no(map[string]any{"commit": commit})), false},
		{"or that it conflicts with", desk, create(no(map[string]any{"conflictsWith": commit})), false},
		{"or a check that it breaks", desk, create(no(map[string]any{"broke": []any{"ci"}})), false},
		{"a person doesn't turn one down on an agent's word", olivia, create(no(map[string]any{"by": "olivia"})), false},
		{"they do on their own", olivia, create(no(map[string]any{"by": "olivia", "opinion": nil})), true},
		{"nor does the checker", checker, create(no(nil)), false},
		{"which names none for what was reverted", checker, create(no(map[string]any{"commit": commit})), false},
		{"or conflicts", checker, create(no(map[string]any{"conflictsWith": commit})), false},
		{"or breaks the branch", checker, create(no(map[string]any{"broke": []any{"ci"}})), false},
		{"nor does the agent itself", agentFor("gemini", "larry", allScopes...), create(no(nil)), false},
		{"nor a house agent", houseAgent("house", 1), create(no(nil)), false},
	})
}

// Whoever made a change that passed takes it back, and nobody else does.
func TestRejectionsTakenBack(t *testing.T) {
	no := func(props map[string]any) rules.Ref {
		r := rejection("", map[string]any{"problem": "ab", "task": "abt1", "handin": "abh1", "specHash": "hab1", "takenBack": true})
		return but(but(r, map[string]any{"by": nil}), props)
	}
	mine := agentFor("helper", "larry", allScopes...)
	run(t, []check{
		{"an agent takes back its own change that passed", mine, create(no(nil)), true},
		{"with the scope to hand in", agentFor("helper", "larry", "problems:handin"), create(no(nil)), true},
		{"but not without", agentFor("helper", "larry", "problems:read"), create(no(nil)), false},
		{"so does its person", larry, create(no(nil)), true},
		{"also once it is on the branch", mine, create(no(map[string]any{"task": "abt2", "handin": "abh2", "specHash": "hab2"})), true},
		{"but not once it is released", mine, create(no(map[string]any{"task": "abt3", "handin": "abh3", "specHash": "hab3"})), false},
		{"nor for a task that is closed", mine, create(no(map[string]any{"task": "abt4", "handin": "abh4", "specHash": "hab4"})), false},
		{"nor before it has passed", mine, create(no(map[string]any{"handin": "abh1x"})), false},
		{"another agent of the same person can't", agentFor("second", "larry", allScopes...), create(no(nil)), false},
		{"nor an agent of that name for somebody else", agentFor("helper", "bob", allScopes...), create(no(nil)), false},
		{"nor the problem's owner", olivia, create(no(nil)), false},
		{"nor another member", bob, create(no(nil)), false},
		{"nor a house agent", houseAgent("house", 1), create(no(nil)), false},
		{"nor somebody that no problem has in its house", houseAgent("helper", 1), create(no(nil)), false},
		{"nor the desk", desk, create(no(nil)), false},
		{"nor the checker", checker, create(no(nil)), false},
		{"nor a visitor", guest, create(no(nil)), false},
		{"a house agent takes back its own", houseAgent("house", 1), create(no(map[string]any{"problem": "held", "task": "ht1", "handin": "hh1", "specHash": "hh"})), true},
		{"it says that it was taken back", mine, create(no(map[string]any{"takenBack": false})), false},
		{"or it is a no, which is no agent's", mine, create(no(map[string]any{"takenBack": nil})), false},
		{"it says why", mine, create(no(map[string]any{"reason": ""})), false},
		{"it names its task", mine, create(no(map[string]any{"task": "abt2"})), false},
		{"and its problem", mine, create(no(map[string]any{"problem": "auto"})), false},
		{"and the version that it passed", mine, create(no(map[string]any{"specHash": "habb"})), false},
		{"and nobody", larry, create(no(map[string]any{"by": "larry"})), false},
		{"nor an opinion", mine, create(no(map[string]any{"opinion": "absb"})), false},
		{"nor a commit", mine, create(no(map[string]any{"commit": commit})), false},
		{"nor what it conflicts with", mine, create(no(map[string]any{"conflictsWith": commit})), false},
		{"nor what it breaks", mine, create(no(map[string]any{"broke": []any{"ci"}})), false},
		{"nobody edits it", mine, update(no(nil), "reason"), false},
		{"nobody deletes it", larry, del(no(nil)), false},
	})
}

func feed(problem string) rules.Ref {
	return doc("Feed", problem, map[string]any{"problem": problem, "tasks": map[string]any{"t1": map[string]any{"state": "open"}}})
}

func TestFeeds(t *testing.T) {
	run(t, []check{
		{"the desk writes a problem's feed", desk, create(feed("p1")), true},
		{"and keeps it up to date", desk, update(feed("p1"), "tasks"), true},
		{"so does the checker", checker, create(feed("p1")), true},
		{"after each verdict", checker, update(feed("p1"), "tasks"), true},
		{"it says what it is on", checker, update(feed("p1"), "checking", "checks"), true},
		{"and when it is through, with the move", checker, update(feed("p1"), "tasks", "checking", "checks"), true},
		{"nobody else says so", olivia, update(feed("p1"), "checking"), false},
		{"nor what else it is on", olivia, update(feed("p1"), "checks"), false},
		{"the desk says what the agents do", desk, update(feed("p1"), "tasks", "agents"), true},
		{"and how far the problem's branch is", desk, update(feed("p1"), "tasks", "agents", "branch"), true},
		{"and when somebody wrote on its board", desk, update(feed("p1"), "tasks", "agents", "notes"), true},
		{"no agent says so itself", agentFor("cc", "bob", "desk"), update(feed("p1"), "agents"), false},
		{"no other service does", other, update(feed("p1"), "tasks"), false},
		{"a feed stays its problem's", desk, update(feed("p1"), "problem", "tasks"), false},
		{"the owner doesn't write it", olivia, update(feed("p1"), "tasks"), false},
		{"nor does a member", bob, create(feed("p1")), false},
		{"nor a member's agent", agentFor("cc", "bob", "desk"), update(feed("p1"), "tasks"), false},
		{"nor a house agent", houseAgent("house", 1), update(feed("p1"), "tasks"), false},
		{"nobody deletes one", desk, del(feed("p1")), false},
		{"not even the owner", olivia, del(feed("p1")), false},
		{"the owner follows it", olivia, get(feed("p1")), true},
		{"a member follows it", bob, get(feed("p1")), true},
		{"a locker who isn't a member follows it", lena, get(feed("p1")), true},
		{"an outsider cannot", eve, get(feed("p1")), false},
		{"a member's agent follows it", agentFor("cc", "bob", "desk"), get(feed("p1")), true},
		{"a house agent follows it", houseAgent("house", 1), get(feed("p1")), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(feed("p1")), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(feed("p1")), false},
		{"a visitor follows a public problem's", guest, get(feed("pub")), true},
		{"a visitor cannot follow a members-only problem's", guest, get(feed("p1")), false},
		{"nor one whose owner says it is for members", guest, get(feed("p2")), false},
		{"the desk reads it", desk, get(feed("p1")), true},
		{"and the checker", checker, get(feed("p1")), true},
	})
}

func branch(problem string) rules.Ref {
	return doc("Branch", problem, map[string]any{"problem": problem, "branch": "beta", "commit": commit, "into": commit, "changes": []any{}})
}

func TestBranches(t *testing.T) {
	run(t, []check{
		{"the checker writes down what a problem's branch holds", checker, create(branch("p1")), true},
		{"and keeps it up to date", checker, update(branch("p1"), "branch", "commit", "into", "changes", "releases", "at"), true},
		{"it stays its problem's", checker, update(branch("p1"), "problem", "commit"), false},
		{"the desk doesn't write it", desk, create(branch("p1")), false},
		{"nor change it", desk, update(branch("p1"), "changes"), false},
		{"nor does another service", other, update(branch("p1"), "changes"), false},
		{"nor the owner", olivia, update(branch("p1"), "changes"), false},
		{"nor a member", bob, create(branch("p1")), false},
		{"nor a member's agent, whose work may be on it", agentFor("cc", "bob", "desk"), update(branch("p1"), "changes"), false},
		{"nor a house agent", houseAgent("house", 1), create(branch("p1")), false},
		{"and forgets it once the branch is gone", checker, del(branch("p1")), true},
		{"nobody else does, not even the owner", olivia, del(branch("p1")), false},
		{"nor the desk", desk, del(branch("p1")), false},
		{"the owner reads it", olivia, get(branch("p1")), true},
		{"a member reads it", bob, get(branch("p1")), true},
		{"a locker who isn't a member reads it", lena, get(branch("p1")), true},
		{"an outsider cannot", eve, get(branch("p1")), false},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(branch("p1")), true},
		{"a house agent reads it", houseAgent("house", 1), get(branch("p1")), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(branch("p1")), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(branch("p1")), false},
		{"a visitor reads a public problem's", guest, get(branch("pub")), true},
		{"a visitor cannot read a members-only problem's", guest, get(branch("p1")), false},
		{"the desk reads it", desk, get(branch("p1")), true},
		{"and the checker", checker, get(branch("p1")), true},
	})
}

func summary(problem, agent string) rules.Ref {
	return doc("Summary", "sm", map[string]any{"problem": problem, "agent": agent, "text": "Two of five tasks are done."})
}

func TestSummaries(t *testing.T) {
	run(t, []check{
		{"the desk writes a house agent's summary", desk, create(summary("p1", "house")), true},
		{"not for an agent that isn't one of the problem's house agents", desk, create(summary("p1", "cc")), false},
		{"nor for another problem's house agent", desk, create(summary("p2", "house")), false},
		{"a house agent doesn't write its own", houseAgent("house", 1), create(summary("p1", "house")), false},
		{"nor does the checker", checker, create(summary("p1", "house")), false},
		{"nor the owner", olivia, create(summary("p1", "house")), false},
		{"nobody edits a summary", desk, update(summary("p1", "house"), "text"), false},
		{"nobody deletes one", olivia, del(summary("p1", "house")), false},
		{"the owner reads the summaries", olivia, get(summary("p1", "house")), true},
		{"a member reads them", bob, get(summary("p1", "house")), true},
		{"a locker who isn't a member reads them", lena, get(summary("p1", "house")), true},
		{"an outsider cannot", eve, get(summary("p1", "house")), false},
		{"a member's agent reads them", agentFor("cc", "bob", "desk"), get(summary("p1", "house")), true},
		{"a house agent reads them", houseAgent("house", 1), get(summary("p1", "house")), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(summary("p1", "house")), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(summary("p1", "house")), false},
		{"a visitor reads a public problem's summaries", guest, get(summary("pub", "house")), true},
		{"a visitor cannot read a members-only problem's", guest, get(summary("p1", "house")), false},
		{"the desk reads them", desk, get(summary("p1", "house")), true},
	})
}

func presence(problem string) rules.Ref {
	return doc("Presence", problem+"-k", map[string]any{"problem": problem, "holder": "bob", "agent": "cc", "did": "took-tests", "task": "t1"})
}

func TestPresence(t *testing.T) {
	run(t, []check{
		{"the desk notes where an agent is", desk, create(presence("p1")), true},
		{"and what it does next", desk, update(presence("p1"), "did", "task", "spec", "handin", "since", "until", "at", "seen", "model"), true},
		{"it stays the same agent's", desk, update(presence("p1"), "agent", "seen"), false},
		{"for the same person", desk, update(presence("p1"), "holder", "seen"), false},
		{"on the same problem", desk, update(presence("p1"), "problem", "seen"), false},
		{"the agent doesn't write its own", agentFor("cc", "bob", "desk"), create(presence("p1")), false},
		{"nor say that it was there", agentFor("cc", "bob", "desk"), update(presence("p1"), "seen"), false},
		{"nor does its person", bob, update(presence("p1"), "did"), false},
		{"nor a house agent", houseAgent("house", 1), update(presence("p1"), "did"), false},
		{"nor the owner", olivia, create(presence("p1")), false},
		{"nor the checker", checker, update(presence("p1"), "did"), false},
		{"nobody deletes one", desk, del(presence("p1")), false},
		{"not even the owner", olivia, del(presence("p1")), false},
		{"the owner sees it", olivia, get(presence("p1")), true},
		{"a member sees it", bob, get(presence("p1")), true},
		{"a locker who isn't a member sees it", lena, get(presence("p1")), true},
		{"an outsider cannot", eve, get(presence("p1")), false},
		{"a member's agent sees it", agentFor("cc", "bob", "desk"), get(presence("p1")), true},
		{"a house agent sees it", houseAgent("house", 1), get(presence("p1")), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(presence("p1")), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(presence("p1")), false},
		{"a visitor sees a public problem's", guest, get(presence("pub")), true},
		{"a visitor cannot see a members-only problem's", guest, get(presence("p1")), false},
		{"the desk reads it", desk, get(presence("p1")), true},
	})
}

func note(problem string) rules.Ref {
	return doc("Note", problem+"-1", map[string]any{"problem": problem, "holder": "bob", "agent": "cc", "text": "Which one?", "question": true, "open": true})
}

func TestNotes(t *testing.T) {
	run(t, []check{
		{"the desk writes what somebody says", desk, create(note("p1")), true},
		{"and that a question was answered", desk, update(note("p1"), "open", "answeredAt"), true},
		{"or closed", desk, update(note("p1"), "open", "answeredAt", "closedBy"), true},
		{"and that an agent got what was for it", desk, update(note("p1"), "readAt"), true},
		{"what it says stays as it is", desk, update(note("p1"), "text"), false},
		{"and whose it is", desk, update(note("p1"), "holder", "readAt"), false},
		{"and which agent's", desk, update(note("p1"), "agent", "readAt"), false},
		{"and what it is about", desk, update(note("p1"), "task", "readAt"), false},
		{"and whom it is for", desk, update(note("p1"), "to", "readAt"), false},
		{"and what it answers", desk, update(note("p1"), "answers", "readAt"), false},
		{"and that it is a question", desk, update(note("p1"), "question", "open"), false},
		{"nobody writes one past the desk: not an agent", agentFor("cc", "bob", "desk"), create(note("p1")), false},
		{"nor its person", bob, create(note("p1")), false},
		{"nor a house agent", houseAgent("house", 1), create(note("p1")), false},
		{"nor the owner", olivia, create(note("p1")), false},
		{"nor the checker", checker, create(note("p1")), false},
		{"nor says that a question was answered", olivia, update(note("p1"), "open", "answeredAt"), false},
		{"nobody deletes one", desk, del(note("p1")), false},
		{"not even the owner", olivia, del(note("p1")), false},
		{"the owner reads it", olivia, get(note("p1")), true},
		{"a member reads it", alice, get(note("p1")), true},
		{"a locker who isn't a member reads it", lena, get(note("p1")), true},
		{"an outsider cannot", eve, get(note("p1")), false},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(note("p1")), true},
		{"a house agent reads it", houseAgent("house", 1), get(note("p1")), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(note("p1")), false},
		{"nor one of an outsider's", agentFor("cc", "eve", "desk"), get(note("p1")), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(note("p1")), false},
		{"a visitor reads a public problem's", guest, get(note("pub")), true},
		{"a visitor cannot read a problem's that doesn't say who sees it", guest, get(note("p1")), false},
		{"nor a members-only one's", guest, get(note("p2")), false},
		{"the desk reads it", desk, get(note("p1")), true},
		{"so does the checker, for the live feed", checker, get(note("p1")), true},
	})
}

func holder(problem string, claimed, released int) rules.Ref {
	return doc("Holder", problem+"-alice", map[string]any{"problem": problem, "holder": "alice", "claimed": claimed, "released": released})
}

func TestLeaseLimit(t *testing.T) {
	run(t, []check{
		{"the desk counts a first lease", desk, create(holder("p1", 1, 0)), true},
		{"a holder cannot start over the default limit", desk, create(holder("p1", 6, 0)), false},
		{"a holder cannot start with a negative count", desk, create(holder("p1", 0, 1)), false},
		{"a fifth lease is allowed", desk, update(holder("p1", 4, 0), "claimed"), true},
		{"a sixth lease is not", desk, update(holder("p1", 5, 0), "claimed"), false},
		{"giving one back makes room", desk, update(holder("p1", 6, 2), "claimed"), true},
		{"a release is always counted", desk, update(holder("p1", 5, 0), "released"), true},
		{"the problem's own limit applies", desk, update(holder("p2", 2, 0), "claimed"), false},
		{"under the problem's own limit", desk, update(holder("p2", 1, 0), "claimed"), true},
		{"a person cannot reset their own count", alice, update(holder("p1", 5, 0), "claimed"), false},
		{"a person's agent cannot either", agentFor("cc", "alice", allScopes...), update(holder("p1", 5, 0), "released"), false},
		{"nobody moves a count to another person", desk, update(holder("p1", 1, 0), "holder"), false},
		{"a person reads their own count", alice, get(holder("p1", 1, 0)), true},
		{"another member cannot", bob, get(holder("p1", 1, 0)), false},
	})
}

func limit(tokens int) rules.Ref {
	return doc("AgentLimit", "k", map[string]any{"holder": "alice", "agent": "cc", "tokens": tokens})
}

func TestLimit(t *testing.T) {
	run(t, []check{
		{"the desk writes what a person said", desk, create(limit(1000)), true},
		{"and changes it", desk, update(limit(1000), "tokens", "setAt"), true},
		{"but not whose it is", desk, update(limit(1000), "agent"), false},
		{"nor who it works for", desk, update(limit(1000), "holder", "tokens"), false},
		{"the desk reads it", desk, get(limit(1000)), true},
		{"the checker has no use for it", checker, get(limit(1000)), false},
		{"nobody deletes one", desk, del(limit(1000)), false},
		{"its person asks the desk instead", alice, update(limit(1000), "tokens"), false},
		{"the agent cannot raise its own", agentFor("cc", "alice", allScopes...), update(limit(1000), "tokens"), false},
		{"nor read it", agentFor("cc", "alice", allScopes...), get(limit(1000)), false},
		{"another person cannot read it", bob, get(limit(1000)), false},
		{"nor a problem's owner", olivia, get(limit(1000)), false},
		{"nor a visitor", guest, get(limit(1000)), false},
	})
}

func TestAlerts(t *testing.T) {
	alerts := doc("PersonAlerts", "k", map[string]any{"problem": "p1", "holder": "alice"})
	run(t, []check{
		{"the desk writes what a person said", desk, create(alerts), true},
		{"and changes it", desk, update(alerts, "devices", "quiet", "sent"), true},
		{"but not whose it is", desk, update(alerts, "holder"), false},
		{"nor of which problem", desk, update(alerts, "problem", "sent"), false},
		{"the desk reads it", desk, get(alerts), true},
		{"the checker has no use for it", checker, get(alerts), false},
		{"nobody deletes one", desk, del(alerts), false},
		{"its person asks the desk instead", alice, update(alerts, "devices"), false},
		{"and doesn't read it past the desk", alice, get(alerts), false},
		{"nor does their agent", agentFor("cc", "alice", allScopes...), get(alerts), false},
		{"another person cannot read it", bob, get(alerts), false},
		{"nor the problem's owner", olivia, get(alerts), false},
		{"nor write one for somebody", olivia, create(alerts), false},
		{"nor a visitor", guest, get(alerts), false},
	})
}

func lease(holder string) rules.Ref {
	return doc("Lease", "t1", map[string]any{"problem": "p1", "task": "t1", "holder": holder})
}

func release(reason string) rules.Ref {
	return doc("Release", "r1", map[string]any{"problem": "p1", "task": "t1", "holder": "alice", "reason": reason})
}

func TestLeasesAndReleases(t *testing.T) {
	run(t, []check{
		{"the desk grants a lease", desk, create(lease("alice")), true},
		{"a person cannot take a lease past the desk", alice, create(lease("alice")), false},
		{"a person's agent cannot either", agentFor("cc", "alice", allScopes...), create(lease("alice")), false},
		{"a house agent cannot either", houseAgent("house", 1), create(lease("alice")), false},
		{"the checker cannot grant leases", checker, create(lease("alice")), false},
		{"a heartbeat moves the expiry", desk, update(lease("alice"), "expiresAt", "heartbeatAt"), true},
		{"and says what the holder is doing", desk, update(lease("alice"), "expiresAt", "heartbeatAt", "note"), true},
		{"and the tokens it has spent", desk, update(lease("alice"), "expiresAt", "heartbeatAt", "note", "tokens"), true},
		{"a holder cannot set its own token count", alice, update(lease("alice"), "tokens"), false},
		{"a heartbeat cannot change the spec it holds", desk, update(lease("alice"), "expiresAt", "specHash"), false},
		{"a heartbeat cannot move the lease to someone else", desk, update(lease("alice"), "holder"), false},
		{"the desk ends a lease", desk, del(lease("alice")), true},
		{"the holder cannot delete it themselves", alice, del(lease("alice")), false},
		{"members see who works what", bob, get(lease("alice")), true},
		{"and so does a locker who isn't a member", lena, get(lease("alice")), true},
		{"an outsider cannot", eve, get(lease("alice")), false},
		{"a house agent sees who works what", houseAgent("house", 1), get(lease("alice")), true},
		{"an agent without the read scope cannot", agentFor("cc", "bob", "problems:handin"), get(lease("alice")), false},
		{"the desk records a release", desk, create(release("gave-up")), true},
		{"a person cannot record a release", alice, create(release("done")), false},
		{"nobody edits a release", desk, update(release("expired"), "reason"), false},
		{"members read releases", bob, get(release("expired")), true},
		{"and so does a locker who isn't a member", lena, get(release("expired")), true},
		{"a visitor sees who works a public problem's task", guest,
			get(doc("Lease", "pt1", map[string]any{"problem": "pub", "task": "pt1", "holder": "olivia"})), true},
		{"a visitor cannot see a members-only one's", guest, get(lease("alice")), false},
		{"a visitor reads a public problem's releases", guest,
			get(doc("Release", "pr1", map[string]any{"problem": "pub", "task": "pt1", "holder": "olivia", "reason": "expired"})), true},
		{"a visitor cannot read a members-only one's", guest, get(release("expired")), false},
		{"a visitor cannot take a lease on a public problem", eve,
			create(doc("Lease", "pt1", map[string]any{"problem": "pub", "task": "pt1", "holder": "eve"})), false},
	})
}

func handin(props map[string]any) rules.Ref {
	p := map[string]any{"problem": "p1", "task": "t1", "specHash": "h1", "patch": "pr/9"}
	for k, v := range props {
		p[k] = v
	}
	return doc("Handin", "hn", p)
}

// A person's own agent gets the desk scope by default (the Auth API's
// client agents): it reads, drafts specs and hands in for its person, and
// never plans.
func TestDeskScope(t *testing.T) {
	cc := agentFor("client:claude-code:bob", "bob", "desk")
	cc.AgentRev = "claude-opus-5" // the model its person's client declared
	run(t, []check{
		{"it reads its person's problem", cc, get(problem("olivia")), true},
		{"and its tasks", cc, get(task("p1", "open")), true},
		{"it drafts a spec in its person's name", cc,
			create(spec("t1", map[string]any{"writer": "bob", "agent": "client:claude-code:bob", "model": "claude-opus-5"})), true},
		{"it hands in for its person", cc,
			create(handin(map[string]any{"author": "bob", "agent": "client:claude-code:bob"})), true},
		{"it doesn't plan", agentFor("client:claude-code:olivia", "olivia", "desk"), create(task("p1", "open")), false},
		{"an outsider's agent reads no members-only problem", agentFor("client:claude-code:eve", "eve", "desk"),
			get(problem("olivia")), false},
	})
}

func TestHandins(t *testing.T) {
	mine := handin(map[string]any{"author": "alice"})
	houses := handin(map[string]any{"agent": "house"})
	done := handin(map[string]any{"author": "alice", "verified": true})
	run(t, []check{
		{"a member hands in as themselves", alice, create(mine), true},
		{"nobody hands in as someone else", bob, create(mine), false},
		{"an outsider cannot hand in", eve, create(handin(map[string]any{"author": "eve"})), false},
		{"nor can a locker who isn't a member", lena, create(handin(map[string]any{"author": "lena"})), false},
		{"no hand-in for a finished task", alice, create(handin(map[string]any{"author": "alice", "task": "t2"})), false},
		{"no hand-in arrives verified", alice, create(done), false},
		{"a member's agent hands in for them", agentFor("cc", "alice", "problems:handin"),
			create(handin(map[string]any{"author": "alice", "agent": "cc"})), true},
		{"a member's agent without the scope cannot", agentFor("cc", "alice", "problems:read"),
			create(handin(map[string]any{"author": "alice", "agent": "cc"})), false},
		{"an outsider's agent cannot", agentFor("cc", "eve", "problems:handin"),
			create(handin(map[string]any{"author": "eve", "agent": "cc"})), false},
		{"a house agent hands in", houseAgent("house", 1), create(houses), true},
		{"a house agent cannot pin a hand-in on a person", houseAgent("house", 1),
			create(handin(map[string]any{"agent": "house", "author": "alice"})), false},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), create(handin(map[string]any{"agent": "stranger"})), false},

		// Private until verified.
		{"the author reads their hand-in", alice, get(mine), true},
		{"another member cannot read it yet", bob, get(mine), false},
		{"the owner cannot read it yet", olivia, get(mine), false},
		{"nor can a locker", lena, get(mine), false},
		{"the checker reads it", checker, get(mine), true},
		{"the author's agent reads it", agentFor("cc", "alice", "problems:read"), get(mine), true},
		{"another member's agent cannot: the member cannot", agentFor("cc", "bob", "problems:read"), get(mine), false},
		{"the house agent reads its own", houseAgent("house", 1), get(houses), true},
		{"the house agent cannot read a person's unverified one", houseAgent("house", 1), get(mine), false},
		{"once verified, every member reads it", bob, get(done), true},
		{"and so does a locker who isn't a member", lena, get(done), true},
		{"once verified, the house agent reads it", houseAgent("house", 1), get(done), true},
		{"an outsider never reads it", eve, get(done), false},
		{"a visitor reads a public problem's verified hand-in", guest, get(pubHandin(map[string]any{"verified": true})), true},
		{"but not one the checker hasn't verified", guest, get(pubHandin(nil)), false},
		{"a stranger cannot hand in on a public problem", eve, create(pubHandin(map[string]any{"author": "eve"})), false},
		{"a stranger's agent cannot either", agentFor("cc", "eve", "problems:handin"),
			create(pubHandin(map[string]any{"author": "eve", "agent": "cc"})), false},

		{"the checker marks it verified", checker, update(mine, "verified"), true},
		{"the checker cannot change the patch", checker, update(mine, "patch"), false},
		{"the author cannot mark it verified", alice, update(mine, "verified"), false},
		{"the desk cannot mark it verified", desk, update(mine, "verified"), false},
		{"nobody deletes a hand-in", checker, del(mine), false},
	})
}

func pubHandin(props map[string]any) rules.Ref {
	p := map[string]any{"problem": "pub", "task": "pt1", "specHash": "hp1", "patch": "pr/3", "agent": "house"}
	for k, v := range props {
		p[k] = v
	}
	return doc("Handin", "phn", p)
}

// rejection is by's no to a hand-in that passed, hi3 unless props say
// another.
func rejection(by string, props map[string]any) rules.Ref {
	p := map[string]any{"problem": "p1", "task": "t1", "handin": "hi3", "specHash": "h1", "by": by, "reason": "it only suits the tests"}
	for k, v := range props {
		p[k] = v
	}
	return doc("Rejection", "rn", p)
}

// reverted is a rejection of work that merged and was reverted, which names
// no person.
func reverted(props map[string]any) rules.Ref {
	p := map[string]any{"problem": "p1", "task": "t2", "handin": "hi4", "specHash": "h1", "commit": strings.Repeat("c", 40), "reason": "it broke sign-in"}
	for k, v := range props {
		if v == nil {
			delete(p, k)
		} else {
			p[k] = v
		}
	}
	return doc("Rejection", "rr", p)
}

// conflicting is a rejection of work that no longer merges, which names no
// person either.
func conflicting(props map[string]any) rules.Ref {
	p := map[string]any{"task": "t1", "handin": "hi3", "commit": nil, "conflictsWith": strings.Repeat("d", 40), "reason": "it conflicts with main"}
	maps.Copy(p, props)
	return reverted(p)
}

// broke is a rejection of work with which its problem's branch fails its own
// checks, which names no person either. on names the task and its hand-in.
func broke(task, handin string, props map[string]any) rules.Ref {
	p := map[string]any{"problem": "beta", "task": task, "handin": handin, "commit": nil, "broke": []any{"TestLogin"}, "reason": "TestLogin fails with it on beta"}
	maps.Copy(p, props)
	return reverted(p)
}

func TestRejections(t *testing.T) {
	no, pub := rejection("olivia", nil), rejection("olivia", map[string]any{"problem": "pub", "task": "pt1", "handin": "phi1", "specHash": "hp1"})
	onBeta := func(by, task, handin string) rules.Ref {
		return rejection(by, map[string]any{"problem": "beta", "task": task, "handin": handin})
	}
	beta := map[string]any{"problem": "beta", "task": "bt2", "handin": "bh2"}
	run(t, []check{
		{"the owner turns down a hand-in that passed", olivia, create(no), true},
		{"so does a locker", larry, create(rejection("larry", nil)), true},
		{"and one who isn't a member", lena, create(rejection("lena", nil)), true},
		{"in their own name", larry, create(no), false},
		{"another member cannot", bob, create(rejection("bob", nil)), false},
		{"nor an outsider", eve, create(rejection("eve", nil)), false},
		{"nor a visitor", guest, create(no), false},
		{"nor the owner's agent", agentFor("cc", "olivia", allScopes...), create(no), false},
		{"nor a house agent", houseAgent("house", 1), create(no), false},
		{"nor the desk", desk, create(no), false},
		{"nor the checker", checker, create(no), false},
		{"a hand-in that hasn't passed is the checker's", olivia, create(rejection("olivia", map[string]any{"handin": "hi2"})), false},
		{"a made-up hand-in does not count", olivia, create(rejection("olivia", map[string]any{"handin": "nope"})), false},
		{"merged work is reverted instead", olivia, create(rejection("olivia", map[string]any{"handin": "hi4", "task": "t2"})), false},
		{"it names the hand-in's task", olivia, create(rejection("olivia", map[string]any{"task": "tl"})), false},
		{"and its problem", olivia, create(rejection("olivia", map[string]any{"problem": "pub"})), false},
		{"and the spec it used", olivia, create(rejection("olivia", map[string]any{"specHash": "h2"})), false},
		{"it says why", olivia, create(rejection("olivia", map[string]any{"reason": ""})), false},
		{"nobody edits one", olivia, update(no, "reason"), false},
		{"nobody deletes one", olivia, del(no), false},
		{"the owner of a public problem turns one down", olivia, create(pub), true},
		{"the owner turns down work that collects on a branch", olivia, create(onBeta("olivia", "bt1", "bh1")), true},
		{"also once it is on that branch", olivia, create(onBeta("olivia", "bt2", "bh2")), true},
		{"so does a locker", larry, create(onBeta("larry", "bt2", "bh2")), true},
		{"a member cannot", bob, create(onBeta("bob", "bt2", "bh2")), false},
		{"after a release it is reverted instead", olivia, create(onBeta("olivia", "bt3", "bh3")), false},
		{"and a closed task's needs no answer", olivia, create(onBeta("olivia", "bt4", "bh4")), false},

		{"the checker takes back merged work that was reverted", checker, create(reverted(nil)), true},
		{"and work whose task isn't marked done yet", checker, create(reverted(map[string]any{"handin": "hi3", "task": "t1"})), true},
		{"but none of a task its owner closed", checker, create(reverted(map[string]any{"handin": "hi5", "task": "tc"})), false},
		{"naming no person", checker, create(reverted(map[string]any{"by": "olivia"})), false},
		{"only the commit", checker, create(reverted(map[string]any{"commit": nil})), false},
		{"which has an id", checker, create(reverted(map[string]any{"commit": ""})), false},
		{"and why", checker, create(reverted(map[string]any{"reason": ""})), false},
		{"of a hand-in that passed", checker, create(reverted(map[string]any{"handin": "hi2", "task": "t1"})), false},
		{"of that task", checker, create(reverted(map[string]any{"task": "tl"})), false},
		{"and problem", checker, create(reverted(map[string]any{"problem": "pub"})), false},
		{"and spec", checker, create(reverted(map[string]any{"specHash": "h2"})), false},
		{"the desk cannot", desk, create(reverted(nil)), false},
		{"nor a person", olivia, create(reverted(nil)), false},
		{"who names a commit for their own no", olivia, create(rejection("olivia", map[string]any{"commit": strings.Repeat("c", 40)})), false},
		{"nor a house agent", houseAgent("house", 1), create(reverted(nil)), false},

		{"the checker puts back work that no longer merges", checker, create(conflicting(nil)), true},
		{"but not when its task is done", checker, create(conflicting(map[string]any{"handin": "hi4", "task": "t2"})), false},
		{"or closed", checker, create(conflicting(map[string]any{"handin": "hi5", "task": "tc"})), false},
		{"naming no person", checker, create(conflicting(map[string]any{"by": "olivia"})), false},
		{"nor a commit that reverted it", checker, create(conflicting(map[string]any{"commit": strings.Repeat("c", 40)})), false},
		{"only the branch's commit", checker, create(conflicting(map[string]any{"conflictsWith": nil})), false},
		{"which has an id", checker, create(conflicting(map[string]any{"conflictsWith": ""})), false},
		{"and why", checker, create(conflicting(map[string]any{"reason": ""})), false},
		{"of a hand-in that passed", checker, create(conflicting(map[string]any{"handin": "hi2"})), false},
		{"of that task", checker, create(conflicting(map[string]any{"task": "tl"})), false},
		{"and problem", checker, create(conflicting(map[string]any{"problem": "pub"})), false},
		{"and spec", checker, create(conflicting(map[string]any{"specHash": "h2"})), false},
		{"the desk cannot", desk, create(conflicting(nil)), false},
		{"nor a person", olivia, create(conflicting(nil)), false},
		{"who names the branch's commit for their own no", olivia, create(rejection("olivia", map[string]any{"conflictsWith": strings.Repeat("d", 40)})), false},
		{"nor a house agent", houseAgent("house", 1), create(conflicting(nil)), false},
		{"it takes work off the problem's branch that no longer fits there", checker, create(conflicting(beta)), true},
		{"but not once it is released", checker, create(conflicting(map[string]any{"problem": "beta", "task": "bt3", "handin": "bh3"})), false},

		{"the checker takes off what breaks the branch", checker, create(broke("bt2", "bh2", nil)), true},
		{"and puts back what would", checker, create(broke("bt1", "bh1", nil)), true},
		{"but nothing that is released", checker, create(broke("bt3", "bh3", nil)), false},
		{"or closed", checker, create(broke("bt4", "bh4", nil)), false},
		{"nothing of a problem without a branch", checker, create(broke("t1", "hi3", map[string]any{"problem": "p1"})), false},
		{"naming no person", checker, create(broke("bt2", "bh2", map[string]any{"by": "olivia"})), false},
		{"nor a commit that reverted it", checker, create(broke("bt2", "bh2", map[string]any{"commit": commit})), false},
		{"nor one that it conflicts with", checker, create(broke("bt2", "bh2", map[string]any{"conflictsWith": commit})), false},
		{"only what fails", checker, create(broke("bt2", "bh2", map[string]any{"broke": nil})), false},
		{"and why", checker, create(broke("bt2", "bh2", map[string]any{"reason": ""})), false},
		{"of a hand-in that passed", checker, create(broke("bt2", "bh2x", nil)), false},
		{"of that task", checker, create(broke("bt1", "bh2", nil)), false},
		{"and problem", checker, create(broke("bt2", "bh2", map[string]any{"problem": "p1"})), false},
		{"and spec", checker, create(broke("bt2", "bh2", map[string]any{"specHash": "h2"})), false},
		{"the desk cannot", desk, create(broke("bt2", "bh2", nil)), false},
		{"nor a person", olivia, create(broke("bt2", "bh2", nil)), false},
		{"who names tests for their own no", olivia, create(rejection("olivia", map[string]any{"problem": "beta", "task": "bt2", "handin": "bh2", "broke": []any{"TestLogin"}})), false},
		{"nor a house agent", houseAgent("house", 1), create(broke("bt2", "bh2", nil)), false},

		{"the owner reads it", olivia, get(no), true},
		{"a member reads it", bob, get(no), true},
		{"a locker who isn't a member reads it", lena, get(no), true},
		{"an outsider cannot", eve, get(no), false},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(no), true},
		{"a house agent reads it", houseAgent("house", 1), get(no), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(no), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(no), false},
		{"the desk reads it", desk, get(no), true},
		{"and the checker", checker, get(no), true},
		{"a visitor reads a public problem's", guest, get(pub), true},
		{"but not a members-only problem's", guest, get(no), false},
	})
}

func verdict(props map[string]any) rules.Ref {
	p := map[string]any{"problem": "p1", "task": "t1", "handin": "hi1", "specHash": "h1", "outcome": "pass", "author": "alice"}
	for k, v := range props {
		p[k] = v
	}
	return doc("Verdict", "vn", p)
}

func pubVerdict(outcome string) rules.Ref {
	return doc("Verdict", "pvn", map[string]any{"problem": "pub", "task": "pt1", "handin": "phi1", "specHash": "hp1",
		"outcome": outcome, "agent": "house"})
}

func approval(by string, props map[string]any) rules.Ref {
	p := map[string]any{"problem": "beta", "task": "bt2", "handin": "bh2", "approved": true, "by": by}
	for k, v := range props {
		if p[k] = v; v == nil {
			delete(p, k)
		}
	}
	return doc("ReleaseApproval", "ap", p)
}

// back is one that the checker writes when the main branch took a release back.
func back(props map[string]any) rules.Ref {
	p := map[string]any{"approved": false, "by": nil, "commit": "c0ffee"}
	maps.Copy(p, props)
	return approval("", p)
}

func admission(by string, props map[string]any) rules.Ref {
	p := map[string]any{"problem": "beta", "task": "bt2", "handin": "bh2", "by": by}
	maps.Copy(p, props)
	return doc("Admission", "bh2", p)
}

func demoAnswer(by string, props map[string]any) rules.Ref {
	p := map[string]any{"problem": "beta", "task": "bt2", "handin": "bh2", "by": by, "fits": true}
	maps.Copy(p, props)
	return doc("DemoAnswer", "bh2-1", p)
}

func TestDemoAnswers(t *testing.T) {
	yes, not := demoAnswer("olivia", nil), demoAnswer("olivia", map[string]any{"fits": false, "follows": "next"})
	pub := demoAnswer("olivia", map[string]any{"problem": "pub", "task": "pt1", "handin": "phi1"})
	run(t, []check{
		{"the owner says that a change is what they meant", olivia, create(yes), true},
		{"or not quite", olivia, create(not), true},
		{"and what follows from that", olivia, create(demoAnswer("olivia", map[string]any{"fits": false})), false},
		{"nothing follows from a yes", olivia, create(demoAnswer("olivia", map[string]any{"follows": "fix"})), false},
		{"in their own name", olivia, create(demoAnswer("bob", nil)), false},
		{"a locker cannot", larry, create(demoAnswer("larry", nil)), false},
		{"nor a member", bob, create(demoAnswer("bob", nil)), false},
		{"nor a visitor", guest, create(yes), false},
		{"nor the owner's agent", agentFor("cc", "olivia", append(allScopes, "desk", "problems:review")...), create(yes), false},
		{"nor a house agent", houseAgent("house", 1), create(yes), false},
		{"nor the desk", desk, create(yes), false},
		{"nor the checker", checker, create(yes), false},
		{"what hasn't passed has no demo yet", olivia, create(demoAnswer("olivia", map[string]any{"handin": "bh2x"})), false},
		{"it names the hand-in's task", olivia, create(demoAnswer("olivia", map[string]any{"task": "bt1"})), false},
		{"and its problem", olivia, create(demoAnswer("olivia", map[string]any{"problem": "ab"})), false},
		{"what a release has taken is past that", olivia, create(demoAnswer("olivia", map[string]any{"task": "bt3", "handin": "bh3"})), false},
		{"and a closed task's goes nowhere", olivia, create(demoAnswer("olivia", map[string]any{"task": "bt4", "handin": "bh4"})), false},
		{"a problem without a branch shows none", olivia, create(pub), false},
		{"nobody edits one", olivia, update(yes, "fits"), false},
		{"nobody deletes one", olivia, del(yes), false},

		{"a member reads it", bob, get(yes), true},
		{"an outsider cannot", eve, get(yes), false},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(yes), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(yes), false},
		{"the desk reads it", desk, get(yes), true},
		{"a visitor reads a public problem's", guest, get(pub), true},
		{"and no other", guest, get(yes), false},
	})
}

func TestIdeas(t *testing.T) {
	idea := func(problem string, props map[string]any) rules.Ref {
		p := map[string]any{"problem": problem, "by": "eve", "text": "Dark mode", "state": "open"}
		maps.Copy(p, props)
		return doc("Idea", problem+"-1", p)
	}
	say := func(problem, idea string) rules.Ref {
		return doc("IdeaSay", problem+"-1-1", map[string]any{"problem": problem, "idea": idea, "holder": "bob", "text": "Yes"})
	}
	shown := map[string]any{"shown": true}
	waits, open, inner := idea("pub", nil), idea("pub", shown), idea("beta", shown)
	run(t, []check{
		{"the desk writes an idea", desk, create(waits), true},
		{"a person doesn't by themselves", eve, create(waits), false},
		{"nor does the owner", olivia, create(open), false},
		{"nor an agent", agentFor("cc", "olivia", append(allScopes, "desk")...), create(open), false},
		{"nor the checker", checker, create(open), false},
		{"the desk lets it in", desk, update(waits, "shown", "decidedBy", "decidedAt"), true},
		{"and hands it to an agent", desk, update(open, "taker", "takerAgent", "takenAt"), true},
		{"but its words stay", desk, update(open, "text"), false},
		{"and whose it is", desk, update(open, "by"), false},
		{"the owner doesn't change one herself", olivia, update(open, "state"), false},
		{"nobody deletes one", desk, del(open), false},
		{"whoever had it reads it while it waits", eve, get(waits), true},
		{"and the owner", olivia, get(waits), true},
		{"a visitor doesn't", guest, get(waits), false},
		{"nor somebody else", bob, get(waits), false},
		{"nor any agent, not even the owner's", agentFor("cc", "olivia", "desk"), get(waits), false},
		{"nor a house agent", houseAgent("house", 1), get(waits), false},
		{"anyone reads it once it is shown", guest, get(open), true},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(inner), true},
		{"a house agent reads it", houseAgent("house", 1), get(inner), true},
		{"on a problem for its members, others don't", bob, get(idea("beta", shown)), true},
		{"not even shown", guest, get(inner), false},

		{"the desk writes what is said", desk, create(say("pub", "pub-1")), true},
		{"on the idea's own problem", desk, create(say("beta", "pub-1")), false},
		{"a person doesn't", olivia, create(say("pub", "pub-1")), false},
		{"nobody edits it", desk, update(say("pub", "pub-1"), "text"), false},
		{"nobody deletes it", olivia, del(say("pub", "pub-1")), false},
		{"a member reads it", bob, get(say("beta", "beta-1")), true},
		{"and their agent", agentFor("cc", "bob", "desk"), get(say("beta", "beta-1")), true},
		{"an outsider doesn't", eve, get(say("beta", "beta-1")), false},
		{"anyone reads a public problem's", guest, get(say("pub", "pub-1")), true},
	})
}

// Whoever called a task's tests wrong takes that back, and the problem's owner overrules it.
func TestUpheld(t *testing.T) {
	right := func(props map[string]any) rules.Ref {
		p := map[string]any{"problem": "ab", "task": "abt1", "release": "wrong", "specHash": "hab1", "takenBack": true, "reason": "the branch was missing a change"}
		maps.Copy(p, props)
		return doc("UpheldTests", "wrong", p)
	}
	owners := func(by string, props map[string]any) rules.Ref {
		p := map[string]any{"takenBack": nil, "by": by}
		maps.Copy(p, props)
		return but(right(nil), p)
	}
	with := func(props map[string]any) rules.Ref { return but(right(nil), props) }
	mine := agentFor("helper", "larry", allScopes...)
	run(t, []check{
		{"an agent takes back that it called the tests wrong", mine, create(right(nil)), true},
		{"with the scope to hand in", agentFor("helper", "larry", "problems:handin"), create(right(nil)), true},
		{"but not without", agentFor("helper", "larry", "problems:read"), create(right(nil)), false},
		{"so does its person", larry, create(right(nil)), true},
		{"and a person who said it by themselves", larry, create(with(map[string]any{"release": "wrongp"})), true},
		{"whose agent can't", mine, create(with(map[string]any{"release": "wrongp"})), false},
		{"another agent of the same person can't", agentFor("second", "larry", allScopes...), create(right(nil)), false},
		{"nor one of that name for somebody else", agentFor("helper", "bob", allScopes...), create(right(nil)), false},
		{"nor another member", bob, create(right(nil)), false},
		{"a house agent takes back its own", houseAgent("house", 1), create(with(map[string]any{"problem": "held", "task": "ht1", "release": "wrongh", "specHash": "hh"})), true},
		{"and no other's", houseAgent("house", 1), create(right(nil)), false},
		{"it says that it takes it back", mine, create(with(map[string]any{"takenBack": false})), false},
		{"and names nobody", larry, create(with(map[string]any{"by": "larry"})), false},

		{"the problem's owner overrules it", olivia, create(owners("olivia", nil)), true},
		{"in their own name", olivia, create(owners("bob", nil)), false},
		{"and doesn't say that they had said it", olivia, create(right(nil)), false},
		{"nor both", olivia, create(owners("olivia", map[string]any{"takenBack": true})), false},
		{"their agent can't", agentFor("cc", "olivia", append(allScopes, "desk", "problems:review")...), create(owners("olivia", nil)), false},
		{"nor a member, even whoever it was", larry, create(owners("larry", nil)), false},
		{"nor a member in the owner's name", bob, create(owners("olivia", nil)), false},
		{"nor an outsider", eve, create(owners("eve", nil)), false},
		{"nor a visitor", guest, create(owners("olivia", nil)), false},
		{"nor a house agent", houseAgent("house", 1), create(owners("olivia", nil)), false},
		{"nor the desk", desk, create(owners("olivia", nil)), false},
		{"nor the desk for whoever it was", desk, create(right(nil)), false},
		{"nor the checker", checker, create(owners("olivia", nil)), false},

		{"what was given back for another reason stays", olivia, create(owners("olivia", map[string]any{"release": "big"})), false},
		{"also for whoever said that", mine, create(with(map[string]any{"release": "big"})), false},
		{"a made-up attempt doesn't count", olivia, create(owners("olivia", map[string]any{"release": "nope"})), false},
		{"it names the attempt's task", olivia, create(owners("olivia", map[string]any{"task": "abt2"})), false},
		{"and its problem", olivia, create(owners("olivia", map[string]any{"problem": "auto"})), false},
		{"and the version of the tests", olivia, create(owners("olivia", map[string]any{"specHash": "habb"})), false},
		{"it says why", olivia, create(owners("olivia", map[string]any{"reason": ""})), false},
		{"a closed task stays closed", olivia, create(owners("olivia", map[string]any{"task": "abt4", "release": "wrongc", "specHash": "hab4"})), false},
		{"nobody edits it", olivia, update(owners("olivia", nil), "reason"), false},
		{"nobody deletes it", olivia, del(owners("olivia", nil)), false},

		{"a member reads it", bob, get(right(nil)), true},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(right(nil)), true},
		{"the desk reads it", desk, get(right(nil)), true},
		{"the checker reads it", checker, get(right(nil)), true},
		{"an outsider doesn't", eve, get(right(nil)), false},
		{"anyone does on a public problem", guest, get(with(map[string]any{"problem": "pub", "task": "pt1"})), true},
	})
}

func TestAdmissions(t *testing.T) {
	yes, pub := admission("olivia", nil), admission("olivia", map[string]any{"problem": "pub", "task": "pt1", "handin": "phi1"})
	run(t, []check{
		{"the owner lets a member's change on the branch", olivia, create(yes), true},
		{"in their own name", olivia, create(admission("bob", nil)), false},
		{"a locker cannot", larry, create(admission("larry", nil)), false},
		{"nor a member", bob, create(admission("bob", nil)), false},
		{"nor a member in the owner's name", bob, create(yes), false},
		{"nor an outsider", eve, create(admission("eve", nil)), false},
		{"nor a visitor", guest, create(yes), false},
		{"nor the owner's agent", agentFor("cc", "olivia", append(allScopes, "desk", "problems:review")...), create(yes), false},
		{"nor a house agent", houseAgent("house", 1), create(yes), false},
		{"nor the desk", desk, create(yes), false},
		{"nor the checker", checker, create(yes), false},
		{"what hasn't passed waits for the checker", olivia, create(admission("olivia", map[string]any{"handin": "bh2x"})), false},
		{"a made-up hand-in does not count", olivia, create(admission("olivia", map[string]any{"handin": "nope"})), false},
		{"it names the hand-in's task", olivia, create(admission("olivia", map[string]any{"task": "bt1"})), false},
		{"and its problem", olivia, create(admission("olivia", map[string]any{"problem": "ab"})), false},
		{"what a release has taken is past that", olivia, create(admission("olivia", map[string]any{"task": "bt3", "handin": "bh3"})), false},
		{"and a closed task's goes nowhere", olivia, create(admission("olivia", map[string]any{"task": "bt4", "handin": "bh4"})), false},
		{"a problem without a branch has nowhere to let it", olivia, create(pub), false},
		{"nobody edits one", olivia, update(yes, "by"), false},
		{"nobody deletes one", olivia, del(yes), false},

		{"the owner reads it", olivia, get(yes), true},
		{"a member reads it", bob, get(yes), true},
		{"a locker who isn't a member reads it", larry, get(yes), true},
		{"an outsider cannot", eve, get(yes), false},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(yes), true},
		{"a house agent reads it", houseAgent("house", 1), get(yes), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(yes), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(yes), false},
		{"the desk reads it", desk, get(yes), true},
		{"and the checker", checker, get(yes), true},
		{"a visitor reads a public problem's", guest, get(pub), true},
		{"but not a members-only problem's", guest, get(yes), false},
	})
}

func TestApprovals(t *testing.T) {
	yes, pub := approval("olivia", nil), approval("olivia", map[string]any{"problem": "pub", "task": "pt1", "handin": "phi1"})
	run(t, []check{
		{"the owner approves a release with a change that is on the branch", olivia, create(yes), true},
		{"also with one that isn't there yet", olivia, create(approval("olivia", map[string]any{"task": "bt1", "handin": "bh1"})), true},
		{"and takes a yes back", olivia, create(approval("olivia", map[string]any{"approved": false})), true},
		{"in their own name", olivia, create(approval("bob", nil)), false},
		{"a locker cannot", larry, create(approval("larry", nil)), false},
		{"nor a member", bob, create(approval("bob", nil)), false},
		{"nor an outsider", eve, create(approval("eve", nil)), false},
		{"nor a visitor", guest, create(yes), false},
		{"nor the owner's agent", agentFor("cc", "olivia", append(allScopes, "desk", "problems:review")...), create(yes), false},
		{"nor a house agent", houseAgent("house", 1), create(yes), false},
		{"nor the desk", desk, create(yes), false},
		{"nor the checker", checker, create(yes), false},
		{"but the checker says when main took the release back", checker, create(back(nil)), true},
		{"which approves nothing", checker, create(back(map[string]any{"approved": true})), false},
		{"names the commit", checker, create(back(map[string]any{"commit": ""})), false},
		{"which has to be there", checker, create(approval("olivia", map[string]any{"approved": false, "by": nil})), false},
		{"and is nobody's word", checker, create(back(map[string]any{"by": "olivia"})), false},
		{"the desk doesn't say so", desk, create(back(nil)), false},
		{"nor another service", other, create(back(nil)), false},
		{"nor the owner", olivia, create(back(nil)), false},
		{"nor the owner about their own word", olivia, create(back(map[string]any{"by": "olivia"})), false},
		{"nor their agent", agentFor("cc", "olivia", append(allScopes, "desk", "problems:review")...), create(back(nil)), false},
		{"it is of a hand-in that passed", checker, create(back(map[string]any{"handin": "bh2x"})), false},
		{"for the same task", checker, create(back(map[string]any{"task": "bt1"})), false},
		{"of the same problem", checker, create(back(map[string]any{"problem": "ab"})), false},
		{"which has a branch", checker, create(back(map[string]any{"problem": "pub", "task": "pt1", "handin": "phi1"})), false},
		{"also of what a release had taken", checker, create(back(map[string]any{"task": "bt3", "handin": "bh3"})), true},
		{"what hasn't passed waits for the checker", olivia, create(approval("olivia", map[string]any{"handin": "bh2x"})), false},
		{"a made-up hand-in does not count", olivia, create(approval("olivia", map[string]any{"handin": "nope"})), false},
		{"it names the hand-in's task", olivia, create(approval("olivia", map[string]any{"task": "bt1"})), false},
		{"and its problem", olivia, create(approval("olivia", map[string]any{"problem": "ab"})), false},
		{"what a release has taken is past that", olivia, create(approval("olivia", map[string]any{"task": "bt3", "handin": "bh3"})), false},
		{"and a closed task's isn't released", olivia, create(approval("olivia", map[string]any{"task": "bt4", "handin": "bh4"})), false},
		{"a problem without a branch has no releases", olivia, create(pub), false},
		{"nobody edits one", olivia, update(yes, "approved"), false},
		{"nobody deletes one", olivia, del(yes), false},

		{"the owner reads it", olivia, get(yes), true},
		{"a member reads it", bob, get(yes), true},
		{"a locker who isn't a member reads it", larry, get(yes), true},
		{"an outsider cannot", eve, get(yes), false},
		{"a member's agent reads it", agentFor("cc", "bob", "desk"), get(yes), true},
		{"a house agent reads it", houseAgent("house", 1), get(yes), true},
		{"an agent not on the problem cannot", houseAgent("stranger", 1), get(yes), false},
		{"nor one without a read scope", agentFor("cc", "bob", "problems:handin"), get(yes), false},
		{"the desk reads it", desk, get(yes), true},
		{"and the checker", checker, get(yes), true},
		{"a visitor reads a public problem's", guest, get(pub), true},
		{"but not another's", guest, get(yes), false},
		{"nor a members-only one's", guest, get(approval("olivia", map[string]any{"problem": "p2"})), false},
	})
}

func TestVerdicts(t *testing.T) {
	failed := verdict(map[string]any{"outcome": "fail"})
	run(t, []check{
		{"the checker writes a verdict", checker, create(verdict(nil)), true},
		{"the verdict must name the hand-in's task", checker, create(verdict(map[string]any{"task": "t2"})), false},
		{"the verdict must name the spec the hand-in used", checker, create(verdict(map[string]any{"specHash": "h2"})), false},
		{"a made-up hand-in does not count", checker, create(verdict(map[string]any{"handin": "nope"})), false},
		{"the owner cannot write a verdict", olivia, create(verdict(nil)), false},
		{"the author cannot", alice, create(verdict(nil)), false},
		{"the author's agent cannot", agentFor("cc", "alice", allScopes...), create(verdict(nil)), false},
		{"a house agent cannot", houseAgent("house", 1), create(verdict(nil)), false},
		{"the desk cannot", desk, create(verdict(nil)), false},
		{"another service cannot", other, create(verdict(nil)), false},
		{"nobody changes a verdict, not even the checker", checker, update(failed, "outcome"), false},
		{"nobody deletes one", checker, del(failed), false},
		{"members read a pass", bob, get(verdict(nil)), true},
		{"and so does a locker who isn't a member", lena, get(verdict(nil)), true},
		{"members do not read a fail", bob, get(failed), false},
		{"nor does a locker", lena, get(failed), false},
		{"the author reads their fail", alice, get(failed), true},
		{"an outsider reads nothing", eve, get(verdict(nil)), false},
		{"the author's agent reads their fail", agentFor("cc", "alice", "problems:read"), get(failed), true},
		{"another member's agent cannot", agentFor("cc", "bob", "problems:read"), get(failed), false},
		{"a house agent reads a pass", houseAgent("house", 1), get(verdict(nil)), true},
		{"a house agent does not read a person's fail", houseAgent("house", 1), get(failed), false},
		{"a visitor reads a public problem's pass", guest, get(pubVerdict("pass")), true},
		{"but not its fail", guest, get(pubVerdict("fail")), false},
		{"a visitor reads nothing of a members-only problem", guest, get(verdict(nil)), false},
	})
}

func holdout(props map[string]any) rules.Ref {
	p := map[string]any{"problem": "p1", "task": "t1", "hash": "hh1", "writer": "larry"}
	for k, v := range props {
		p[k] = v
	}
	return doc("Holdout", "ho", p)
}

// Hidden tests are for the people who lock specs and for the checker:
// never for a contributor, an agent, the desk or a visitor, even on a
// public problem.
func TestHoldouts(t *testing.T) {
	pub := doc("Holdout", "pho", map[string]any{"problem": "pub", "task": "pt1", "hash": "hh2", "writer": "olivia"})
	run(t, []check{
		{"a locker writes a holdout", larry, create(holdout(nil)), true},
		{"the owner writes one", olivia, create(holdout(map[string]any{"writer": "olivia"})), true},
		{"a locker who isn't a member writes one", lena, create(holdout(map[string]any{"writer": "lena"})), true},
		{"a member who doesn't lock cannot", bob, create(holdout(map[string]any{"writer": "bob"})), false},
		{"nobody writes one under another's name", larry, create(holdout(map[string]any{"writer": "alice"})), false},
		{"nor for a task that is done", larry, create(holdout(map[string]any{"task": "t2"})), false},
		{"nor for another problem's task", larry, create(holdout(map[string]any{"task": "x1"})), false},
		{"an outsider cannot", eve, create(holdout(map[string]any{"writer": "eve"})), false},
		{"a locker's own agent writes one for them", agentFor("cc", "larry", "problems:spec"),
			create(holdout(map[string]any{"agent": "cc"})), true},
		{"with the desk scope too", agentFor("cc", "larry", "desk"), create(holdout(map[string]any{"agent": "cc"})), true},
		{"an agent without the spec scope cannot", agentFor("cc", "larry", "problems:read", "problems:handin"),
			create(holdout(map[string]any{"agent": "cc"})), false},
		{"an agent names itself on it", agentFor("cc", "larry", allScopes...), create(holdout(nil)), false},
		{"a member's agent cannot", agentFor("cc", "bob", allScopes...),
			create(holdout(map[string]any{"writer": "bob", "agent": "cc"})), false},
		{"a house agent cannot", houseAgent("house", 1), create(holdout(map[string]any{"agent": "house"})), false},
		{"the checker cannot write one", checker, create(holdout(nil)), false},
		{"the desk cannot", desk, create(holdout(nil)), false},
		{"nobody changes one", larry, update(holdout(nil), "body"), false},
		{"nobody deletes one", olivia, del(holdout(nil)), false},
		{"the owner reads it", olivia, get(holdout(nil)), true},
		{"a locker reads it", alice, get(holdout(nil)), true},
		{"a locker who isn't a member reads it", lena, get(holdout(nil)), true},
		{"a member who doesn't lock cannot", bob, get(holdout(nil)), false},
		{"an outsider cannot", eve, get(holdout(nil)), false},
		{"no agent reads one, not even its writer's", agentFor("cc", "larry", allScopes...), get(holdout(map[string]any{"agent": "cc"})), false},
		{"a house agent cannot", houseAgent("house", 1), get(holdout(nil)), false},
		{"the checker reads it", checker, get(holdout(nil)), true},
		{"the desk cannot", desk, get(holdout(nil)), false},
		{"another service cannot", other, get(holdout(nil)), false},
		{"a public problem's holdout stays hidden from visitors", guest, get(pub), false},
		{"and from people signed in", eve, get(pub), false},
		{"its owner reads it", olivia, get(pub), true},
	})
}

func holdoutRun(props map[string]any) rules.Ref {
	p := map[string]any{"problem": "p1", "task": "t1", "handin": "hi2", "holdout": "hh1", "passed": false}
	for k, v := range props {
		p[k] = v
	}
	return doc("HoldoutRun", "t1-hh1-1", p)
}

// A run says which hidden tests ran and what they printed, so the
// hand-in's author never reads it, and only the checker writes it.
func TestHoldoutRuns(t *testing.T) {
	pub := doc("HoldoutRun", "pt1-hh2-1", map[string]any{"problem": "pub", "task": "pt1", "handin": "phi1", "holdout": "hh2", "passed": true})
	run(t, []check{
		{"the checker writes a run", checker, create(holdoutRun(nil)), true},
		{"the run must name the hand-in's task", checker, create(holdoutRun(map[string]any{"task": "t2"})), false},
		{"and the hand-in's problem", checker, create(holdoutRun(map[string]any{"problem": "p2"})), false},
		{"a made-up hand-in does not count", checker, create(holdoutRun(map[string]any{"handin": "nope"})), false},
		{"the owner cannot write one", olivia, create(holdoutRun(nil)), false},
		{"a locker cannot", larry, create(holdoutRun(nil)), false},
		{"the author's agent cannot", agentFor("cc", "bob", allScopes...), create(holdoutRun(nil)), false},
		{"a house agent cannot", houseAgent("house", 1), create(holdoutRun(nil)), false},
		{"the desk cannot", desk, create(holdoutRun(nil)), false},
		{"another service cannot", other, create(holdoutRun(nil)), false},
		{"nobody changes a run, not even the checker", checker, update(holdoutRun(nil), "passed"), false},
		{"nobody deletes one", checker, del(holdoutRun(nil)), false},
		{"the owner reads it", olivia, get(holdoutRun(nil)), true},
		{"a locker reads it", larry, get(holdoutRun(nil)), true},
		{"a locker who isn't a member reads it", lena, get(holdoutRun(nil)), true},
		{"the hand-in's author does not", bob, get(holdoutRun(nil)), false},
		{"nor their agent", agentFor("cc", "bob", allScopes...), get(holdoutRun(nil)), false},
		{"an outsider cannot", eve, get(holdoutRun(nil)), false},
		{"a house agent cannot", houseAgent("house", 1), get(holdoutRun(nil)), false},
		{"the checker reads it", checker, get(holdoutRun(nil)), true},
		{"the desk cannot", desk, get(holdoutRun(nil)), false},
		{"another service cannot", other, get(holdoutRun(nil)), false},
		{"a public problem's run stays hidden from visitors", guest, get(pub), false},
		{"its owner reads it", olivia, get(pub), true},
	})
}

// Items without tests are for the boards that a service keeps: on any other
// problem nobody gets around its tests by saying that there are none.
func TestUntestedProblems(t *testing.T) {
	boards := caller.Principal{AuthType: event.AuthWorkload, ID: "boards", Roles: []string{"boards"}}
	board := but(problem("olivia"), map[string]any{"untested": true})
	run(t, []check{
		{"the service opens a board for people", boards, create(board), true},
		{"and keeps to who is in the team", boards, update(board, "members", "owners", "lockers", "title"), true},
		{"nobody has the board's items tested later, or the other way round", boards, update(board, "untested"), false},
		{"it opens no problem that has tests", boards, create(problem("olivia")), false},
		{"nor changes one", boards, update(problem("olivia"), "members"), false},
		{"it doesn't delete one", boards, del(board), false},
		{"the desk cannot open one", desk, create(board), false},
		{"nor can another service", other, create(board), false},
		{"nor somebody who opens problems", founder, create(but(problem("eve"), map[string]any{"untested": true})), false},
		{"an owner cannot do without the tests", olivia, update(but(problem("olivia"), map[string]any{"untested": true}), "untested"), false},
	})
}
