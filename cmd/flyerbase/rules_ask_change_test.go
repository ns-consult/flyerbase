package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// These tests go on from those in rules_ask_test.go, and use what is there to make up words,
// rulesets and files.

// askChangeFlag is a flag with its value, in any of the ways that flags are written.
func askChangeFlag(name, value string) []string {
	return [][]string{{"-" + name, value}, {"--" + name, value}, {"-" + name + "=" + value}, {"--" + name + "=" + value}}[rand.IntN(4)]
}

// askChangeArgs is a whole question, with its flags in any order.
func askChangeArgs(dir, file string, flags [][]string, who, action, what string) []string {
	flags = append(slices.Clone(flags), askChangeFlag("entities", file))
	rand.Shuffle(len(flags), func(i, j int) { flags[i], flags[j] = flags[j], flags[i] })
	return append(slices.Concat(flags...), dir, who, action, what)
}

// askChangeCheck asks, and wants this answer, by just these policies out of all.
func askChangeCheck(t *testing.T, args []string, want bool, by, all []string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if err := rulesCmd(append([]string{"ask"}, args...), &stdout, &stderr); err != nil {
		t.Errorf("flyerbase rules ask %q: %v, want an answer: yes: %v, by %q\n%s%s", args, err, want, by, stdout.String(), stderr.String())
		return
	}
	printed := stdout.String()
	m := askRulesAnswer.FindStringSubmatch(printed)
	if m == nil || strings.EqualFold(m[1], "yes") != want || stderr.Len() > 0 {
		t.Errorf("flyerbase rules ask %q: the answer is %q, want yes: %v, by %q, and nothing else\n%s", args, printed, want, by, stderr.String())
	}
	for _, p := range all {
		if got := strings.Contains(printed, p); got != slices.Contains(by, p) {
			t.Errorf("flyerbase rules ask %q: the answer names policy %q: %v, want just %q:\n%s", args, p, got, by, printed)
		}
	}
	if none := strings.Contains(strings.ToLower(printed), "no policy allows"); none != (!want && len(by) == 0) {
		t.Errorf("flyerbase rules ask %q: the answer says that no policy allows it: %v, and %q decide it:\n%s", args, none, by, printed)
	}
}

// askChangeFields is these fields as -fields has them: in any order, some of them twice, by a
// path to something in them, in backticks, and in one flag or more.
func askChangeFields(fields []string) [][]string {
	var paths []string
	for _, f := range fields {
		for range 1 + rand.IntN(5)/4 {
			path := f
			if strings.ContainsAny(f, "`\\. :é") || f[0] < 'A' || rand.IntN(6) == 0 {
				path = "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(f) + "`"
			}
			for range max(0, rand.IntN(6)-3) {
				path += "." + []string{askRulesWord("x"), "`" + askRulesWord("y.") + "`"}[rand.IntN(2)]
			}
			paths = append(paths, path)
		}
	}
	rand.Shuffle(len(paths), func(i, j int) { paths[i], paths[j] = paths[j], paths[i] })
	var flags [][]string
	for len(paths) > 0 {
		n := len(paths)
		if rand.IntN(3) == 0 {
			n = 1 + rand.IntN(n)
		}
		flags = append(flags, askChangeFlag("fields", strings.Join(paths[:n], ",")))
		paths = paths[n:]
	}
	return flags
}

func askChangeJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if rand.IntN(2) == 0 {
		var out bytes.Buffer
		if err := json.Indent(&out, b, "", "  "); err != nil {
			t.Fatal(err)
		}
		return " " + out.String() + "\n"
	}
	return string(b)
}

// askChangeWorld is a made-up ruleset about notices, whose fields are not for everybody.
type askChangeWorld struct {
	dir, person, team, shelf, notice string
	crew, board                      string   // a team and a shelf
	fields                           []string // those of a notice, with some that the schema doesn't know
	text                             []string // of them, those that its author may change
	state, owner, odd                string   // of them, those that rules name one by one
	author, desk, boss, frozen, same string   // policies
	oddly, fresh, mine               string
	all                              []string

	people  []askChangePerson
	notices []askChangeNotice
	refs    []askRulesRef
}

type askChangePerson struct {
	ref          askRulesRef
	inCrew, boss bool
}

type askChangeNotice struct {
	ref     askRulesRef
	owner   string
	frozen  bool
	onBoard bool
}

// newAskChangeWorld makes one up. Its odd field is one of five kinds.
func newAskChangeWorld(t *testing.T, kind int) *askChangeWorld {
	t.Helper()
	word := askRulesWord
	w := &askChangeWorld{person: word("P"), team: word("T"), shelf: word("S"), notice: word("N"), crew: askRulesID(), board: askRulesID(),
		state: word("state") + "At", owner: word("owner"), odd: []string{word("odd.") + ".b", word("ein é "), word("7"), word("a:") + "`", word(`back\`)}[kind],
		author: word("author-"), desk: word("desk "), boss: word("boss_"), frozen: word("frozen-"), same: word("state/only-"), oddly: word("ödd-"),
		fresh: word("fresh-"), mine: word("mine-")}
	w.all = []string{w.author, w.desk, w.boss, w.frozen, w.same, w.oddly, w.fresh, w.mine}
	for range 2 + rand.IntN(4) {
		w.text = append(w.text, word("text")+word("Of_"))
	}
	w.fields = slices.Concat(w.text, []string{w.state, w.owner, w.odd, word("locked"), word("unheard-of")})
	locked := w.fields[len(w.fields)-2]
	schema := fmt.Sprintf(`
entity %[1]s in [%[1]s];
entity %[2]s in [%[1]s] = { boss: Bool };
entity %[3]s;
entity %[4]s in [%[3]s] = { %[5]q: %[2]s, %[6]q: Bool, %[7]q?: String };
type Asked = { now: datetime, updateMask?: Set<String>, limit?: Long };
action write;
action get, list appliesTo { principal: [%[2]s], resource: [%[4]s], context: Asked };
action create, update, delete in [write] appliesTo { principal: [%[2]s], resource: [%[4]s], context: Asked };
`, w.team, w.person, w.shelf, w.notice, w.owner, locked, w.state)
	quoted := make([]string, len(w.text))
	for i, f := range w.text {
		quoted[i] = fmt.Sprintf("%q", f)
	}
	policies := fmt.Sprintf(`
@id(%[1]q) permit (principal, action == Action::"update", resource)
when { resource[%[9]q] == principal && context has updateMask && [%[10]s].containsAll(context.updateMask) };
@id(%[2]q) permit (principal in %[11]s::%[12]q, action in Action::"write", resource)
when { context has updateMask && !context.updateMask.contains(%[9]q) };
@id(%[3]q) permit (principal, action in [Action::"update", Action::"get"], resource) when { principal.boss };
@id(%[4]q) forbid (principal, action == Action::"update", resource)
when { resource[%[13]q] } unless { context has updateMask && [%[14]q].containsAll(context.updateMask) };
@id(%[5]q) permit (principal, action == Action::"update", resource in %[15]s::%[16]q) when { context has updateMask && context["updateMask"] == [%[14]q] };
@id(%[6]q) forbid (principal, action in Action::"write", resource) when { context has updateMask && context.updateMask.contains(%[17]s) };
@id(%[7]q) permit (principal, action == Action::"create", resource) when { !(context has updateMask) && resource[%[9]q] == principal && !resource[%[13]q] };
@id(%[8]q) permit (principal, action in [Action::"delete", Action::"list"], resource) when { resource[%[9]q] == principal && !(context has updateMask) };
`, w.author, w.desk, w.boss, w.frozen, w.same, w.oddly, w.fresh, w.mine, w.owner, strings.Join(quoted, ", "), w.team, w.crew,
		locked, w.state, w.shelf, w.board, askChangeJSONText(w.odd))
	w.dir = askRulesDir(t, schema, map[string]string{word("p"): policies})

	inner := askRulesRef{Type: w.team, ID: askRulesID(), Parents: []askRulesRef{{Type: w.team, ID: w.crew}}}
	other := askRulesID() + "s"
	w.refs = []askRulesRef{{Type: w.team, ID: w.crew}, inner, {Type: w.shelf, ID: w.board}, {Type: w.shelf, ID: other}}
	for i := range 4 + rand.IntN(3) {
		p := askChangePerson{inCrew: i%3 == 1, boss: i == 2}
		p.ref = askRulesRef{Type: w.person, ID: askRulesID(), Properties: map[string]any{"boss": p.boss}}
		if p.inCrew {
			p.ref.Parents = []askRulesRef{{Type: w.team, ID: []string{w.crew, inner.ID}[rand.IntN(2)]}}
		}
		w.people, w.refs = append(w.people, p), append(w.refs, p.ref)
	}
	for i := range 5 {
		n := askChangeNotice{owner: w.people[rand.IntN(len(w.people))].ref.ID, frozen: i%3 == 0, onBoard: i%2 == 0}
		n.ref = askRulesRef{Type: w.notice, ID: askRulesID(), Properties: map[string]any{w.owner: n.owner, locked: n.frozen, w.state: word(""), w.odd: 1.5}}
		if n.onBoard {
			n.ref.Parents = []askRulesRef{{Type: w.shelf, ID: other}, {Type: w.shelf, ID: w.board}}
			rand.Shuffle(2, func(i, j int) { n.ref.Parents[i], n.ref.Parents[j] = n.ref.Parents[j], n.ref.Parents[i] })
		}
		w.notices, w.refs = append(w.notices, n), append(w.refs, n.ref)
	}
	return w
}

// askChangeJSONText is s as a policy has it: Go would write some characters in other ways.
func askChangeJSONText(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// answer is what the rules say of p's change to these fields of n.
func (w *askChangeWorld) answer(p askChangePerson, n askChangeNotice, fields []string) (bool, []string) {
	only := func(some ...string) bool {
		return !slices.ContainsFunc(fields, func(f string) bool { return !slices.Contains(some, f) })
	}
	var allow, forbid []string
	add := func(to *[]string, when bool, policy string) {
		if when {
			*to = append(*to, policy)
		}
	}
	add(&allow, n.owner == p.ref.ID && only(w.text...), w.author)
	add(&allow, p.inCrew && !slices.Contains(fields, w.owner), w.desk)
	add(&allow, p.boss, w.boss)
	add(&allow, n.onBoard && only(w.state), w.same)
	add(&forbid, n.frozen && !only(w.state), w.frozen)
	add(&forbid, slices.Contains(fields, w.odd), w.oddly)
	if len(forbid) > 0 {
		return false, forbid
	}
	return len(allow) > 0, allow
}

// Who may change a document may still not change each of its fields: the answer is about those
// that the question names.
func TestAskChangeFields(t *testing.T) {
	for kind := range 5 {
		w := newAskChangeWorld(t, kind)
		file := askRulesFile(t, w.refs)
		said := map[string]bool{}
		for _, p := range w.people {
			for _, n := range w.notices {
				sets := [][]string{{w.state}, {w.owner}, {w.text[0]}, w.text, {w.odd}, {w.state, w.text[1]}, append([]string{w.owner}, w.text...)}
				for range 3 {
					some := slices.Clone(w.fields)
					rand.Shuffle(len(some), func(i, j int) { some[i], some[j] = some[j], some[i] })
					sets = append(sets, some[:1+rand.IntN(len(some))])
				}
				for _, fields := range sets {
					yes, by := w.answer(p, n, fields)
					askChangeCheck(t, askChangeArgs(w.dir, file, askChangeFields(fields), p.ref.arg(), "update", n.ref.arg()), yes, by, w.all)
					for _, b := range by {
						said[b] = true
					}
				}
				if t.Failed() {
					t.Fatalf("%s is in the crew: %v, and a boss: %v. %s is of %q, frozen: %v, on the board: %v. The odd field is %q",
						p.ref.arg(), p.inCrew, p.boss, n.ref.arg(), n.owner, n.frozen, n.onBoard, w.odd)
				}
			}
		}
		if len(said) < 3 {
			t.Errorf("the questions reach too few of the rules: %v", said)
		}
	}
}

// askChangeServer is what the engine decides on the request that the Data API makes of a
// change: it hands the document over with the request, and everything else is read.
func askChangeServer(t *testing.T, dir string, refs []askRulesRef, who askRulesRef, action string, doc askRulesRef, fields []string) (rules.Decision, error) {
	t.Helper()
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(append(slices.Clone(refs), doc))
	if err != nil {
		t.Fatal(err)
	}
	var plain []rules.Ref // with the types that JSON has
	if err := json.Unmarshal(raw, &plain); err != nil {
		t.Fatal(err)
	}
	loader := rules.MapLoader{}
	for _, r := range plain[:len(refs)] {
		var parents []types.EntityUID
		for _, p := range r.Parents {
			parents = append(parents, types.NewEntityUID(types.EntityType(p.Type), types.String(p.ID)))
		}
		loader[types.NewEntityUID(types.EntityType(r.Type), types.String(r.ID))] = rules.Loaded{Attrs: r.Properties, Parents: parents}
	}
	req := rules.Request{Subject: rules.Ref{Type: who.Type, ID: who.ID}, Action: action, Resource: plain[len(refs)]}
	if req.Resource.Properties == nil {
		req.Resource.Properties = map[string]any{}
	}
	if action == "update" {
		mask := []any{}
		for _, f := range fields {
			mask = append(mask, f)
		}
		req.Context = map[string]any{"updateMask": mask}
	}
	e := rules.New(rs)
	e.Loader = loader
	return e.Evaluate(context.Background(), req)
}

// A document that isn't there yet is asked about by its fields. What it points to, and who
// asks, is in the file. If the file has a document there already, that one plays no part, but
// for where it is.
func TestAskChangeNewDocument(t *testing.T) {
	word := askRulesWord
	const schema = `
entity Team;
entity Person in [Team] = { level: Long, pinned?: Doc };
entity Folder in [Folder] = { keeper?: Person };
entity Doc in [Folder] = { owner?: Person, size?: Long, open?: Bool, folder?: Folder, readers?: Set<Person>, info?: { by?: Person, at?: datetime }, next?: Doc, lastEditedBy_2?: Person };
type Asked = { now: datetime, updateMask?: Set<String> };
action create, update, get appliesTo { principal: Person, resource: Doc, context: Asked };`
	var names []string
	policies := ""
	for i, p := range []string{
		`permit (principal, action == Action::"create", resource) when { resource has owner && resource.owner == principal };`,
		`permit (principal, action == Action::"create", resource) when { resource has owner && resource.owner in Team::"crew" };`,
		`permit (principal, action, resource) when { resource has size && resource.size == 9007199254740992 };`,
		`permit (principal, action, resource) when { resource has folder && resource.folder has keeper && resource.folder.keeper == principal };`,
		`permit (principal, action, resource) when { resource has readers && resource.readers.contains(principal) };`,
		`permit (principal, action, resource) when { resource has info && resource.info has by && resource.info.by.level > 5 };`,
		`permit (principal, action, resource) when { resource has info && resource.info has at && resource.info.at < context.now };`,
		`permit (principal, action, resource in Folder::"top");`,
		`permit (principal, action, resource) when { principal has pinned && principal.pinned has open && principal.pinned.open };`,
		`permit (principal, action, resource) when { resource has next && resource.next has next && resource.next.next has next &&
		   resource.next.next.next has next && resource.next.next.next.next has owner && resource.next.next.next.next.owner == principal };`,
		`permit (principal, action, resource) when { resource has next && resource.next has next && resource.next.next has next && resource.next.next.next has next &&
		   resource.next.next.next.next has next && resource.next.next.next.next.next has owner && resource.next.next.next.next.next.owner == principal };`,
		`permit (principal, action == Action::"create", resource) when { context has updateMask };`,
		`permit (principal, action, resource) when { resource has lastEditedBy_2 && resource.lastEditedBy_2 == principal };`,
		`forbid (principal, action, resource) when { resource has size && resource.size > 9007199254740992 };`,
		`forbid (principal, action == Action::"create", resource) when { resource has open && resource.open && !(resource has owner) };`,
	} {
		names = append(names, word(fmt.Sprintf("rule-%d-", i)))
		policies += fmt.Sprintf("@id(%q) %s\n", names[i], p)
	}
	dir := askRulesDir(t, schema, map[string]string{word("p"): policies})

	me := askRulesRef{Type: "Person", ID: askRulesPlainID(), Properties: map[string]any{"level": 1}}
	chief := askRulesRef{Type: "Person", ID: askRulesPlainID(), Properties: map[string]any{"level": 6 + rand.IntN(9)}, Parents: []askRulesRef{{Type: "Team", ID: "crew"}}}
	mine := askRulesRef{Type: "Folder", ID: askRulesPlainID(), Properties: map[string]any{"keeper": me.ID}}
	refs := []askRulesRef{me, chief, mine, {Type: "Team", ID: "crew"}, {Type: "Folder", ID: "top"}, {Type: "Folder", ID: "low", Parents: []askRulesRef{{Type: "Folder", ID: "top"}}}}
	chain := make([]askRulesRef, 6) // each points to the next one, and the last is mine
	for i := range chain {
		chain[i] = askRulesRef{Type: "Doc", ID: askRulesPlainID(), Properties: map[string]any{}}
	}
	for i := range chain[1:] {
		chain[i].Properties["next"] = chain[i+1].ID
	}
	chain[5].Properties["owner"] = me.ID
	refs = append(refs, chain...)
	pinned := askRulesPlainID() // no such document, yet
	fan := askRulesRef{Type: "Person", ID: askRulesPlainID(), Properties: map[string]any{"level": 2, "pinned": pinned}}
	refs = append(refs, fan)
	inFile := askRulesRef{Type: "Doc", ID: askRulesPlainID(), Properties: map[string]any{"owner": me.ID, "readers": []string{me.ID}, "open": true}}
	low := askRulesRef{Type: "Doc", ID: askRulesPlainID(), Parents: []askRulesRef{{Type: "Folder", ID: mine.ID}, {Type: "Folder", ID: "low"}, {Type: "Folder", ID: askRulesPlainID()}}}
	refs = append(refs, inFile, low)

	object := func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	many := object("lastEditedBy_2", me.ID, "owner", chief.ID+"x")
	for range 20 + rand.IntN(20) {
		many[word("no rule asks for ")] = []any{word("x"), rand.IntN(9), nil, object("lastEditedBy_2", 7)}[rand.IntN(4)]
	}
	for _, c := range []struct {
		name string
		who  askRulesRef
		id   string // "" is one that nobody has
		doc  map[string]any
		by   []int
	}{
		{"mine", me, "", object("owner", me.ID), []int{0}},
		{"by an object", me, "", object("owner", object("type", "Person", "id", me.ID), "no rule asks", []any{1.5, nil}), []int{0}},
		{"somebody else's", me, "", object("owner", chief.ID), []int{1}},
		{"nobody's", me, "", object("owner", askRulesPlainID()), nil},
		{"a null", me, "", object("owner", nil), nil},
		{"no fields", me, "", object(), nil},
		{"a large number", me, "", object("size", 9007199254740992), []int{2}},
		{"too large a number", me, "", object("size", 9007199254740994, "owner", me.ID), []int{13}},
		{"in a folder of mine", me, "", object("folder", mine.ID), []int{3}},
		{"in one that isn't there", me, "", object("folder", askRulesPlainID()), nil},
		{"with readers", me, "", object("readers", []string{chief.ID, me.ID}), []int{4}},
		{"with others as readers", me, "", object("readers", []string{chief.ID}), nil},
		{"a field in a field", me, "", object("info", object("by", chief.ID, "at", "2031-01-02T03:04:05Z")), []int{5}},
		{"a day", me, "", object("info", object("by", me.ID, "at", "2021-01-02T03:04:05+02:00")), []int{6}},
		{"forbidden", me, "", object("open", true, "readers", []string{me.ID}), []int{14}},
		{"several", me, "", object("open", true, "owner", me.ID, "readers", []string{me.ID}), []int{0, 4}},
		{"among many", me, "", many, []int{12}},
		{"far away", me, "", object("next", chain[2].ID), []int{9}},
		{"too far away", me, "", object("next", chain[1].ID), nil},
		{"pinned already", fan, pinned, object("open", true, "owner", me.ID), []int{8}},
		{"pinned already, and closed", fan, pinned, object("open", false, "owner", me.ID), nil},
		{"in the file with other fields", me, inFile.ID, object("size", 3), nil},
		{"in the file with other fields, and mine", me, inFile.ID, object("owner", me.ID), []int{0}},
		{"in the file without fields", me, inFile.ID, object(), nil},
		{"in the file in a folder", me, low.ID, object("size", 3), []int{7}},
		{"in the file in a folder, without fields", me, low.ID, object(), []int{7}},
	} {
		t.Run(c.name, func(t *testing.T) {
			doc := askRulesRef{Type: "Doc", ID: c.id, Properties: c.doc}
			if c.id == "" {
				doc.ID = askRulesID()
			}
			if c.id == low.ID {
				doc.Parents = low.Parents
			}
			var by []string
			for _, i := range c.by {
				by = append(by, names[i])
			}
			d, err := askChangeServer(t, dir, refs, c.who, "create", doc, nil)
			if err != nil || !slices.Equal(d.Reasons, slices.Sorted(slices.Values(by))) {
				t.Fatalf("the engine decides by %q (%v), and this test wants %q", d.Reasons, err, by)
			}
			flags := [][]string{askChangeFlag("document", askChangeJSON(t, c.doc))}
			askChangeCheck(t, askChangeArgs(dir, askRulesFile(t, refs), flags, c.who.arg(), "create", doc.arg()), d.Allow, by, names)
		})
	}

	// From who asks they look no further than without a question about a change: only the document comes with it.
	const far = `
entity Person = { likes?: Doc };
entity Doc = { next?: Doc, open?: Bool };
type Asked = { now: datetime, updateMask?: Set<String> };
action create, update, get appliesTo { principal: Person, resource: Doc, context: Asked };`
	var steps, some []string
	more, open := "", "principal has likes && principal.likes has open && principal.likes.open"
	for i := range 6 {
		steps = append(steps, word(fmt.Sprintf("step-%d-", i)))
		more += fmt.Sprintf("@id(%q) permit (principal, action, resource) when { %s };\n", steps[i], open)
		link := "principal.likes" + strings.Repeat(".next", i)
		open = strings.TrimSuffix(open, fmt.Sprintf("%[1]s has open && %[1]s.open", link)) + fmt.Sprintf("%[1]s has next && %[1]s.next has open && %[1]s.next.open", link)
	}
	farDir := askRulesDir(t, far, map[string]string{word("p"): more})
	liked := []askRulesRef{{Type: "Person", ID: askRulesPlainID(), Properties: map[string]any{}}, {Type: "Doc", ID: askRulesPlainID(), Properties: map[string]any{}}}
	link, name := liked[0].Properties, "likes"
	for range 6 {
		doc := askRulesRef{Type: "Doc", ID: askRulesPlainID(), Properties: map[string]any{"open": true}}
		link[name], link, name = doc.ID, doc.Properties, "next"
		liked = append(liked, doc)
	}
	for _, action := range []string{"create", "update", "get"} {
		d, err := askChangeServer(t, farDir, liked, liked[0], action, liked[1], []string{"open"})
		if err != nil {
			t.Fatal(err)
		}
		if some = d.Reasons; len(some) < 2 || len(some) > 4 {
			t.Fatalf("the engine looks %d steps far from who asks to %s, and this test wants some and not all: %q", len(some), action, some)
		}
		flags := map[string][][]string{"create": {askChangeFlag("document", "{}")}, "update": askChangeFields([]string{"open"})}[action]
		askChangeCheck(t, askChangeArgs(farDir, askRulesFile(t, liked), flags, liked[0].arg(), action, liked[1].arg()), true, some, steps)
	}

	// The rules look just as far from a document whose fields are to change: four steps, and
	// the one that is mine is five away from the first.
	for i, by := range [][]string{nil, {names[9]}, nil} {
		d, err := askChangeServer(t, dir, refs, me, "update", chain[i], []string{"size"})
		if err != nil || !slices.Equal(d.Reasons, by) {
			t.Fatalf("the engine decides by %q (%v), and this test wants %q", d.Reasons, err, by)
		}
		askChangeCheck(t, askChangeArgs(dir, askRulesFile(t, refs), askChangeFields([]string{"size"}), me.arg(), "update", chain[i].arg()), d.Allow, by, names)
	}

	// Without its fields, the question is about the document in the file, as it was before.
	askChangeCheck(t, askChangeArgs(dir, askRulesFile(t, refs), nil, me.arg(), "create", inFile.arg()), true, []string{names[0], names[4]}, names)
	askRulesRefused(t, askChangeArgs(dir, askRulesFile(t, refs), nil, me.arg(), "create", "Doc::"+pinned), pinned)
	// Only a new document may be missing there, and no document is not one without fields.
	askRulesRefused(t, askChangeArgs(dir, askRulesFile(t, refs), askChangeFields([]string{"size"}), me.arg(), "update", "Doc::"+pinned), pinned)
	for _, none := range []string{"null", "", " null\n", "[]"} {
		for _, id := range []string{pinned, inFile.ID} {
			askRulesRefused(t, askChangeArgs(dir, askRulesFile(t, refs), [][]string{askChangeFlag("document", none)}, me.arg(), "create", "Doc::"+id))
		}
	}
}

// Where a rule looks at the fields, a question about an update that doesn't name them has no
// answer, and the error names the rule. Where none does, it is answered as ever.
func TestAskChangeNeedsTheFields(t *testing.T) {
	word := askRulesWord
	const schema = `
entity Team in [Team];
entity Person in [Team] = { level: Long };
entity Robot in [Team] = { level: Long };
entity Shelf in [Shelf];
entity Post in [Shelf] = { owner: Person, updateMask?: Set<String>, note?: String, context?: { updateMask?: Set<String> } };
entity Page in [Shelf] = { owner: Person };
type Asked = { now: datetime, updateMask?: Set<String> };
action write;
action change in [write];
action get, list appliesTo { principal: [Person, Robot], resource: [Post, Page], context: Asked };
action create, delete in [write] appliesTo { principal: [Person, Robot], resource: [Post, Page], context: Asked };
action update in [change] appliesTo { principal: [Person, Robot], resource: [Post, Page], context: Asked };`
	team, shelf, id := askRulesID(), askRulesID(), askRulesID()
	me := askRulesRef{Type: "Person", ID: askRulesPlainID(), Properties: map[string]any{"level": 3}, Parents: []askRulesRef{{Type: "Team", ID: "inner"}, {Type: "Team", ID: "second"}}}
	helper := askRulesRef{Type: "Robot", ID: askRulesPlainID(), Properties: map[string]any{"level": 3}, Parents: []askRulesRef{{Type: "Team", ID: "second"}, {Type: "Team", ID: "inner"}}}
	robot := askRulesRef{Type: "Robot", ID: askRulesPlainID(), Properties: map[string]any{"level": 3}}
	post := askRulesRef{Type: "Post", ID: id, Properties: map[string]any{"owner": me.ID, "updateMask": []string{"title"}, "note": "context.updateMask", "context": map[string]any{"updateMask": []string{"title"}}},
		Parents: []askRulesRef{{Type: "Shelf", ID: "low"}, {Type: "Shelf", ID: "second"}}}
	page := askRulesRef{Type: "Page", ID: id, Properties: map[string]any{"owner": me.ID}}
	refs := []askRulesRef{me, robot, helper, post, page, {Type: "Team", ID: team}, {Type: "Shelf", ID: shelf}, {Type: "Team", ID: "second"}, {Type: "Shelf", ID: "second"},
		{Type: "Team", ID: "inner", Parents: []askRulesRef{{Type: "Team", ID: team}}}, {Type: "Shelf", ID: "low", Parents: []askRulesRef{{Type: "Shelf", ID: shelf}}}}
	file := askRulesFile(t, refs)

	fit, other := word("fits-"), word("other-")
	base := fmt.Sprintf(`@id(%q) permit (principal, action, resource) when { resource.owner == principal };`, other)
	const looks = `when { context has updateMask && context.updateMask.contains("title") };`
	for _, c := range []struct {
		name, policy string
		who, what    askRulesRef
		needs        bool
	}{
		{"everything", `permit (principal, action, resource) ` + looks, me, post, true},
		{"a forbid", `forbid (principal, action, resource) ` + looks, me, post, true},
		{"unless", `forbid (principal, action, resource) unless { context has updateMask && ["title"].containsAll(context.updateMask) };`, me, post, true},
		{"whether there are any", `forbid (principal, action, resource) when { !(context has updateMask) };`, me, post, true},
		{"by its name in quotes", `permit (principal, action, resource) when { context has "updateMask" && context["updateMask"] == ["title"] };`, me, post, true},
		{"deep in it", `permit (principal, action, resource) when { principal.level > 9 } unless { if principal.level > 3 then false else [1, 2].contains(1) && !(context has updateMask && context.updateMask.containsAny(["a"])) };`, me, post, true},
		{"in the last condition", `permit (principal, action, resource) when { principal.level > 1 } when { resource.owner == principal } unless { context has updateMask };`, me, post, true},
		{"the action", `permit (principal, action == Action::"update", resource) ` + looks, me, post, true},
		{"one of the actions", `permit (principal, action in [Action::"get", Action::"update"], resource) ` + looks, me, post, true},
		{"a group of actions", `permit (principal, action in Action::"write", resource) ` + looks, me, post, true},
		{"their team", fmt.Sprintf(`permit (principal in Team::%s, action, resource) `, askChangeJSONText(team)) + looks, me, post, true},
		{"their type and team", fmt.Sprintf(`permit (principal is Person in Team::%s, action, resource) `, askChangeJSONText(team)) + looks, me, post, true},
		{"themselves", fmt.Sprintf(`permit (principal == Person::%q, action, resource) `, me.ID) + looks, me, post, true},
		{"its shelf", fmt.Sprintf(`permit (principal, action, resource in Shelf::%s) `, askChangeJSONText(shelf)) + looks, me, post, true},
		{"its type", `permit (principal, action, resource is Post) ` + looks, me, post, true},
		{"the document", fmt.Sprintf(`permit (principal, action, resource == Post::%s) `, askChangeJSONText(id)) + looks, me, post, true},
		{"of a robot", `permit (principal is Robot, action, resource is Page) ` + looks, robot, page, true},
		{"a group among the actions", `permit (principal, action in [Action::"get", Action::"write"], resource) ` + looks, me, post, true},
		{"the nearest group of actions", `permit (principal, action in [Action::"change"], resource) ` + looks, me, post, true},
		{"in the action itself", `permit (principal, action in Action::"update", resource) ` + looks, me, post, true},
		{"in themselves", fmt.Sprintf(`permit (principal in Person::%q, action, resource) `, me.ID) + looks, me, post, true},
		{"in the document", fmt.Sprintf(`permit (principal, action, resource in Post::%s) `, askChangeJSONText(id)) + looks, me, post, true},
		{"their type, in themselves", fmt.Sprintf(`permit (principal is Person in Person::%q, action, resource) `, me.ID) + looks, me, post, true},
		{"their second team", `permit (principal in Team::"second", action, resource) ` + looks, me, post, true},
		{"their type and second team", `permit (principal is Person in Team::"second", action, resource) ` + looks, me, post, true},
		{"a robot's second team", fmt.Sprintf(`permit (principal in Team::%s, action, resource) `, askChangeJSONText(team)) + looks, helper, page, true},
		{"its second shelf", `permit (principal, action, resource in Shelf::"second") ` + looks, me, post, true},
		{"its type and shelf", fmt.Sprintf(`forbid (principal, action, resource is Post in Shelf::%s) `, askChangeJSONText(shelf)) + looks, me, post, true},
		{"in brackets", `permit (principal, action, resource) when { (context) has updateMask && ((context)).updateMask.contains("title") };`, me, post, true},
		{"over lines", "permit (principal, action, resource) when { context\n// all of them\nhas\n\tupdateMask && context\n. // and\nupdateMask.contains(\"title\") };", me, post, true},
		{"beside the document's own", `permit (principal, action, resource is Post) when { resource has context && resource.context has updateMask && context has updateMask && resource.context.updateMask == context.updateMask };`, me, post, true},

		{"their type, and another team", `permit (principal is Person in Team::"nobody's", action, resource) ` + looks, me, post, false},
		{"their team, and another type", fmt.Sprintf(`forbid (principal is Person in Team::%s, action, resource) `, askChangeJSONText(team)) + looks, helper, post, false},
		{"neither their type nor their team", fmt.Sprintf(`forbid (principal is Person in Team::%s, action, resource) `, askChangeJSONText(team)) + looks, robot, post, false},
		{"their type, and in somebody else", fmt.Sprintf(`forbid (principal is Person in Person::%q, action, resource) `, me.ID+"x") + looks, me, post, false},
		{"its type, and another shelf", `forbid (principal, action, resource is Post in Shelf::"nobody's") ` + looks, me, post, false},
		{"its shelf, and another type", fmt.Sprintf(`forbid (principal, action, resource is Page in Shelf::%s) `, askChangeJSONText(shelf)) + looks, me, post, false},
		{"a field with the context's name", `forbid (principal, action, resource is Post) when { resource has context && resource.context has updateMask && resource.context.updateMask.contains("other") };`, me, post, false},
		{"a field with the context's name, in quotes", `forbid (principal, action, resource is Post) when { resource has "context" && resource["context"] has "updateMask" && (resource["context"])["updateMask"].contains("other") };`, me, post, false},
		{"other actions", `forbid (principal, action in [Action::"get", Action::"list", Action::"create", Action::"delete"], resource) ` + looks, me, post, false},
		{"another team", fmt.Sprintf(`permit (principal in Team::%s, action, resource) `, askChangeJSONText(team)) + looks, robot, post, false},
		{"another type", `permit (principal is Robot, action, resource) ` + looks, me, post, false},
		{"another person", fmt.Sprintf(`permit (principal == Person::%q, action, resource) `, me.ID+"x") + looks, me, post, false},
		{"another shelf", fmt.Sprintf(`forbid (principal, action, resource in Shelf::%s) `, askChangeJSONText(shelf)) + looks, me, page, false},
		{"another kind of document", `forbid (principal, action, resource is Page) ` + looks, me, post, false},
		{"another document", fmt.Sprintf(`forbid (principal, action, resource == Page::%s) `, askChangeJSONText(id)) + looks, me, post, false},
		{"a field of that name", `forbid (principal, action, resource is Post) when { resource has updateMask && resource.updateMask.contains("other") };`, me, post, false},
		{"a word", `forbid (principal, action, resource is Post) when { resource has note && resource.note == "context has updateMask" };`, me, post, false},
		{"another part of the context", `forbid (principal, action, resource) when { context.now < datetime("2020-01-01") };`, me, post, false},
		{"a note about it", "// context.updateMask\n" + `@note("context.updateMask") forbid (principal, action, resource) when { principal.level > 7 };`, me, post, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			policies := []string{base, fmt.Sprintf("@id(%q) %s", fit, c.policy)}
			if i := strings.Index(c.policy, "\n"); strings.HasPrefix(c.policy, "//") {
				policies[1] = c.policy[:i+1] + fmt.Sprintf("@id(%q) %s", fit, c.policy[i+1:])
			}
			rand.Shuffle(2, func(i, j int) { policies[i], policies[j] = policies[j], policies[i] })
			dir := askRulesDir(t, schema, map[string]string{word("a"): policies[0], word("b"): policies[1]})
			// What the rules say if the title changes, or without a word about the fields.
			decided := func(refs []askRulesRef, action string, fields []string) (bool, []string) {
				d, err := askChangeServer(t, dir, refs, c.who, action, c.what, fields)
				if err != nil {
					t.Fatal(err)
				}
				return d.Allow, d.Reasons
			}
			all := []string{fit, other}
			for _, fields := range [][]string{{"title"}, {"body", "title"}, {"body"}} {
				yes, by := decided(refs, "update", fields)
				askChangeCheck(t, askChangeArgs(dir, file, askChangeFields(fields), c.who.arg(), "update", c.what.arg()), yes, by, all)
			}
			args := askChangeArgs(dir, file, nil, c.who.arg(), "update", c.what.arg())
			if c.needs {
				askRulesRefused(t, args, fit, "-fields")
				var stdout, stderr bytes.Buffer
				if err := rulesCmd(append([]string{"ask"}, args...), &stdout, &stderr); err != nil && strings.Contains(stderr.String()+err.Error(), other) {
					t.Errorf("the error names %q, which doesn't look at the fields: %s%v", other, stderr.String(), err)
				}
			} else {
				yes, by := decided(refs, "update", nil)
				askChangeCheck(t, args, yes, by, all)
			}
			// No other question has fields, so no answer waits for them.
			for _, action := range []string{"get", "list", "create", "delete"} {
				yes, by := decided(refs, action, nil)
				askChangeCheck(t, askChangeArgs(dir, file, nil, c.who.arg(), action, c.what.arg()), yes, by, all)
			}
		})
	}

	t.Run("several", func(t *testing.T) {
		first, second, third := word("first-"), word("second-"), word("third-")
		file2 := word("rest-")
		dir := askRulesDir(t, schema, map[string]string{
			word("a"): base + fmt.Sprintf(`@id(%q) permit (principal, action, resource) %s @id(%q) forbid (principal, action, resource is Post) %s`, first, looks, second, looks),
			word("b"): fmt.Sprintf(`@id(%q) forbid (principal, action, resource is Page) %s`, third, looks),
			file2:     `permit (principal, action == Action::"update", resource) ` + looks,
		})
		args := askChangeArgs(dir, file, nil, me.arg(), "update", post.arg())
		askRulesRefused(t, args, first, second, file2+":policy0", "-fields")
		var stdout, stderr bytes.Buffer
		if err := rulesCmd(append([]string{"ask"}, args...), &stdout, &stderr); err != nil && strings.Contains(stderr.String()+err.Error(), third) {
			t.Errorf("the error names %q, which is about other documents: %s%v", third, stderr.String(), err)
		}
	})

	// A schema can say that each update has them, or that none does.
	t.Run("always there", func(t *testing.T) {
		dir := askRulesDir(t, `entity Person; entity Post; action update appliesTo { principal: Person, resource: Post, context: { now: datetime, updateMask: Set<String> } };`,
			map[string]string{"p": fmt.Sprintf(`@id(%q) permit (principal, action, resource) when { context.updateMask.contains("title") };`, fit)})
		bare := askRulesFile(t, []askRulesRef{{Type: "Person", ID: "a"}, {Type: "Post", ID: "p"}})
		askChangeCheck(t, askChangeArgs(dir, bare, askChangeFields([]string{"title"}), "Person::a", "update", "Post::p"), true, []string{fit}, []string{fit})
		askChangeCheck(t, askChangeArgs(dir, bare, askChangeFields([]string{"titles"}), "Person::a", "update", "Post::p"), false, nil, []string{fit})
		askRulesRefused(t, askChangeArgs(dir, bare, nil, "Person::a", "update", "Post::p"), fit, "-fields")
	})
	t.Run("never there", func(t *testing.T) {
		dir := askRulesDir(t, `entity Person; entity Post; action update appliesTo { principal: Person, resource: Post, context: { now: datetime } };`,
			map[string]string{"p": fmt.Sprintf(`@id(%q) permit (principal, action, resource);`, fit)})
		bare := askRulesFile(t, []askRulesRef{{Type: "Person", ID: "a"}, {Type: "Post", ID: "p"}})
		for _, flags := range [][][]string{nil, askChangeFields([]string{"title", "body"})} {
			askChangeCheck(t, askChangeArgs(dir, bare, flags, "Person::a", "update", "Post::p"), true, []string{fit}, []string{fit})
		}
	})
}

// A question that can't be meant so gets an error, and no answer to another question.
func TestAskChangeRefuses(t *testing.T) {
	w := newAskChangeWorld(t, rand.IntN(5))
	boss := w.people[2].ref
	open := askRulesRef{Type: w.notice, ID: askRulesPlainID(), Properties: map[string]any{w.owner: boss.ID, w.fields[len(w.fields)-2]: false}}
	file := askRulesFile(t, append(w.refs, open))
	content := askChangeJSON(t, open.Properties)
	ask := func(action, what string, flags ...[]string) []string {
		return askChangeArgs(w.dir, file, flags, boss.arg(), action, what)
	}
	field := func(value string) []string { return askChangeFlag("fields", value) }
	document := func(value string) []string { return askChangeFlag("document", value) }
	title, nobody := w.text[0], askRulesPlainID()
	askChangeCheck(t, ask("update", open.arg(), field(title)), true, []string{w.author, w.boss}, w.all)
	askChangeCheck(t, ask("create", w.notice+"::"+nobody, document(content)), true, []string{w.fresh}, w.all)

	// Fields are of an update, and a document of a create.
	for _, action := range []string{"get", "list", "create", "delete"} {
		askRulesRefused(t, ask(action, open.arg(), field(title)), "fields")
	}
	for _, action := range []string{"get", "list", "update", "delete"} {
		askRulesRefused(t, ask(action, open.arg(), document(content)), "document")
	}
	for _, action := range []string{"create", "update"} {
		args := ask(action, open.arg(), field(title), document(content))
		askRulesRefused(t, args)
		if err := rulesCmd(append([]string{"ask"}, args...), io.Discard, io.Discard); err != nil && !strings.Contains(err.Error(), "-fields") && !strings.Contains(err.Error(), "-document") {
			t.Errorf("flyerbase rules ask %q: %v, want an error that names a flag", args, err)
		}
	}

	for _, bad := range []string{"", ",", title + ",", "," + title, title + ",," + w.state, title + ", " + w.state, title + ".", "." + title, title + "..x", "`" + title, "``", "7up", "a b", title + ".a b", "é"} {
		askRulesRefused(t, ask("update", open.arg(), field(bad)))
		askRulesRefused(t, ask("update", open.arg(), field(title), field(bad)))
	}
	askRulesRefused(t, ask("update", open.arg(), field(title+",no such-"+nobody)), nobody)
	askRulesRefused(t, ask("update", open.arg(), field("`"+title+","+w.state+"`")))

	// A path is good if it is for the Data API, and then its first field counts.
	paths := []string{"a", "`a`", "a.b", "a.`7.é`", "`a`b", "`a`.", "`a`x.b", "a.7up", "a.é", "a.`b", "a.``", "a.`b`c", "a.b`c`", "`a``b`", "`a\\", "`\\a`", "a\x00", "a.b\x00", "`a\x00`", "a-b", "a.b-c", "a.b\n", "a\t", " a", "a.`\\``", "_a", "a.*", "A"}
	parts := []string{"a", "a", "a", ".", ".", "`", "`", `\`, "7", "_", "-", " ", "é", "\x00", "*"}
	for range 300 {
		path := ""
		for range 1 + rand.IntN(7) {
			path += parts[rand.IntN(len(parts))]
		}
		paths = append(paths, path)
	}
	only := askRulesWord("only-a-")
	plain := askRulesDir(t, `entity Person; entity Post; action update appliesTo { principal: Person, resource: Post, context: { now: datetime, updateMask?: Set<String> } };`,
		map[string]string{"p": fmt.Sprintf(`@id(%q) permit (principal, action, resource) when { context has updateMask && context.updateMask == ["a"] };`, only)})
	both := askRulesFile(t, []askRulesRef{{Type: "Person", ID: "a"}, {Type: "Post", ID: "p"}})
	for _, path := range paths {
		args := askChangeArgs(plain, both, [][]string{field(path)}, "Person::a", "update", "Post::p")
		switch segs, err := query.FieldPath(path); {
		case err != nil:
			askRulesRefused(t, args)
		case segs[0] == "a":
			askChangeCheck(t, args, true, []string{only}, []string{only})
		default:
			askChangeCheck(t, args, false, nil, []string{only})
		}
	}

	for _, bad := range []string{"", " ", "null", "[]", "[" + content + "]", `"x"`, "7", "true", "{", content + content, content + "x", content + "]", strings.TrimRight(content, " \n}"), "{owner: 1}"} {
		askRulesRefused(t, ask("create", w.notice+"::"+nobody, document(bad)))
	}
	askRulesRefused(t, ask("create", w.notice+"::"+nobody, document(content), document(content)))
	askRulesRefused(t, ask("create", w.notice+"::"+nobody, document("{}"), document(content)))
	// A document that no rule could read has no answer, as the Data API refuses it.
	askRulesRefused(t, ask("create", w.notice+"::"+nobody, document("{}")), nobody)
	for name, value := range map[string]any{w.owner: 7, w.state: true, w.fields[len(w.fields)-2]: "yes"} {
		unfit := maps.Clone(open.Properties)
		unfit[name] = value
		askRulesRefused(t, ask("create", w.notice+"::"+nobody, document(askChangeJSON(t, unfit))), nobody, name)
	}

	// The rest of the question has to be known as ever.
	unheard, paper := askRulesPlainID(), askRulesWord("Unheard")
	askRulesRefused(t, ask("update", w.notice+"::"+nobody, field(title)), nobody)
	askRulesRefused(t, ask("create", paper+"::"+nobody, document(content)), paper)
	askRulesRefused(t, ask("create", nobody, document(content)), nobody)
	askRulesRefused(t, askChangeArgs(w.dir, file, [][]string{field(title)}, w.person+"::"+unheard, "update", open.arg()), unheard)
	askRulesRefused(t, askChangeArgs(w.dir, file, [][]string{document(content)}, w.person+"::"+unheard, "create", w.notice+"::"+nobody), unheard)
	askRulesRefused(t, askChangeArgs(w.dir, file, [][]string{document(content)}, w.person+"::"+unheard, "create", w.person+"::"+unheard), unheard)
	askRulesRefused(t, askChangeArgs(w.dir, file, [][]string{document(content)}, boss.arg(), "create", w.shelf+"::"+nobody))
	small := askRulesDir(t, `entity Person; entity Post; action get appliesTo { principal: Person, resource: Post, context: { now: datetime } };`,
		map[string]string{"p": `permit (principal, action, resource);`})
	two := askRulesFile(t, []askRulesRef{{Type: "Person", ID: "a"}, {Type: "Post", ID: "p"}})
	askRulesRefused(t, askChangeArgs(small, two, [][]string{field(title)}, "Person::a", "update", "Post::p"), "update")
	askRulesRefused(t, askChangeArgs(small, two, [][]string{document("{}")}, "Person::a", "create", "Post::q"), "create")

	// The Data API asks rules that were imported from Firestore about more than this.
	from, to := filepath.Join(t.TempDir(), "firestore.rules"), filepath.Join(t.TempDir(), "rules")
	askRulesWrite(t, from, `rules_version = '2';
service cloud.firestore { match /databases/{database}/documents { match /posts/{id} {
  allow read;
  allow create: if request.resource.data.title is string;
  allow update: if request.resource.data.title != resource.data.title; } } }`)
	var stdout, stderr bytes.Buffer
	if err := rulesCmd([]string{"import", "-out", to, from}, &stdout, &stderr); err != nil {
		t.Fatalf("%v\n%s%s", err, stdout.String(), stderr.String())
	}
	rs, err := rules.LoadDir(to)
	if err != nil {
		t.Fatal(err)
	}
	post := ""
	for typ := range rs.Schema.Entities {
		if strings.HasPrefix(strings.ToLower(string(typ)), "post") {
			post = string(typ)
		}
	}
	docs := askRulesFile(t, []askRulesRef{{Type: "User", ID: "a"}, {Type: post, ID: "p", Properties: map[string]any{"title": "x"}}})
	askChangeCheck(t, askChangeArgs(to, docs, nil, "User::a", "get", post+"::p"), true, nil, nil)
	askRulesRefused(t, askChangeArgs(to, docs, [][]string{field("title")}, "User::a", "update", post+"::p"), "Firestore")
	askRulesRefused(t, askChangeArgs(to, docs, [][]string{document(`{"title": "x"}`)}, "User::a", "create", post+"::q"), "Firestore")
}

// The program itself, its help and its docs.
func TestAskChangeProgram(t *testing.T) {
	w := newAskChangeWorld(t, rand.IntN(5))
	boss := w.people[2].ref
	open := askRulesRef{Type: w.notice, ID: askRulesPlainID(), Properties: map[string]any{w.owner: boss.ID, w.fields[len(w.fields)-2]: false}}
	file := askRulesFile(t, append(w.refs, open))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (stdout, stderr string, code int) {
		cmd := exec.CommandContext(t.Context(), self, append([]string{"rules"}, args...)...)
		cmd.Env = append(os.Environ(), askRulesEnv+"=1", "GORACE=atexit_sleep_ms=0")
		var out, errs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil && !errors.As(err, new(*exec.ExitError)) {
			t.Fatal(err)
		}
		return out.String(), errs.String(), cmd.ProcessState.ExitCode()
	}
	for _, c := range []struct {
		flags              []string
		action, what, want string
		names              string
	}{
		{askChangeFlag("fields", w.text[0]), "update", open.arg(), "yes", w.author},
		{askChangeFlag("fields", "`"+strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(w.odd)+"`"), "update", open.arg(), "no", w.oddly},
		{askChangeFlag("document", askChangeJSON(t, open.Properties)), "create", open.arg() + "x", "yes", w.fresh},
		{nil, "update", open.arg(), "", w.author},
	} {
		args := append(append([]string{"ask", "-entities", file}, c.flags...), w.dir, boss.arg(), c.action, c.what)
		stdout, stderr, code := run(args...)
		if c.want == "" {
			if code != 1 || stdout != "" || !strings.Contains(stderr, c.names) || !strings.Contains(stderr, "-fields") {
				t.Errorf("%q exits with %d and prints %q and %q, want 1 and only an error with %q and -fields", args, code, stdout, stderr, c.names)
			}
			continue
		}
		if code != 0 || stderr != "" || !strings.HasPrefix(strings.ToLower(stdout), c.want) || !strings.Contains(stdout, c.names) {
			t.Errorf("%q exits with %d and prints %q and %q, want 0 and the answer %s with %q", args, code, stdout, stderr, c.want, c.names)
		}
	}
	stdout, stderr, _ := run("ask", "-h")
	docs, err := os.ReadFile(filepath.Join("..", "..", "docs", "rules.md"))
	if err != nil {
		t.Fatal(err)
	}
	for where, text := range map[string]string{"the help": stdout + stderr, "docs/rules.md": string(docs)} {
		for _, flag := range []string{"-fields", "-document"} {
			if !strings.Contains(text, flag) {
				t.Errorf("%s doesn't name %s", where, flag)
			}
		}
	}
}

// What a person sees: Bob may change the title, but not the owner, and may add a post of
// their own that isn't there yet, but not one in Alice's name.
func TestAskChangeDemo(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("rules", 0o755); err != nil {
		t.Fatal(err)
	}
	askRulesWrite(t, "rules/schema.cedarschema", `entity User;
entity Post = { owner: User, editors?: Set<User>, title?: String };
action get, create, update appliesTo { principal: User, resource: Post, context: { now: datetime, updateMask?: Set<String> } };`)
	askRulesWrite(t, "rules/posts.cedar", `@id("own-post") permit (principal, action == Action::"create", resource) when { resource.owner == principal };
@id("edit-text") permit (principal, action == Action::"update", resource)
when { resource has editors && resource.editors.contains(principal) && context has updateMask && ["title", "body"].containsAll(context.updateMask) };`)
	askRulesWrite(t, "data.json", `[{"type": "User", "id": "alice"}, {"type": "User", "id": "bob"},
{"type": "Post", "id": "news", "properties": {"owner": "alice", "editors": ["bob"], "title": "Hello"}}]`)
	var wrong []string
	for _, c := range []struct {
		flag         []string
		action, what string
		want         []string
		fails        bool
	}{
		{[]string{"-fields", "title"}, "update", "Post::news", []string{"yes", "edit-text"}, false},
		{[]string{"-fields", "title,owner"}, "update", "Post::news", []string{"no", "no policy allows"}, false},
		{nil, "update", "Post::news", []string{"edit-text", "-fields"}, true},
		{[]string{"-document", `{"owner": "bob", "title": "Hi"}`}, "create", "Post::mine", []string{"yes", "own-post"}, false},
		{[]string{"-document", `{"owner": "alice"}`}, "create", "Post::mine", []string{"no", "no policy allows"}, false},
	} {
		var stdout, stderr bytes.Buffer
		err := rulesCmd(slices.Concat([]string{"ask", "-entities", "data.json"}, c.flag, []string{"rules", "User::bob", c.action, c.what}), &stdout, &stderr)
		printed := stdout.String()
		if err != nil {
			printed += fmt.Sprintf("flyerbase rules: %v\n", err)
		}
		shown := ""
		for _, f := range c.flag {
			if strings.ContainsAny(f, "{ ") {
				f = "'" + f + "'"
			}
			shown += " " + f
		}
		fmt.Printf("$ flyerbase rules ask -entities data.json%s rules User::bob %s %s\n%s", shown, c.action, c.what, printed)
		right := (err != nil) == c.fails && (c.fails || strings.HasPrefix(strings.ToLower(printed), c.want[0]))
		for _, want := range c.want {
			right = right && strings.Contains(strings.ToLower(printed), want)
		}
		if !right {
			wrong = append(wrong, fmt.Sprintf("%s %s with %q wants %q", c.action, c.what, c.flag, c.want))
		}
	}
	if len(wrong) > 0 {
		t.Error(strings.Join(wrong, "; "))
	}
}
