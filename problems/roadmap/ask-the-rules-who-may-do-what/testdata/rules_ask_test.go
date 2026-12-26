package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// askRulesWord makes up a word of the given kind of beginning, another one at each call.
func askRulesWord(begin string) string {
	const letters = "abcdefghijkmnopqrstuvwxyz"
	b := []byte(begin)
	for range 5 + rand.IntN(6) {
		b = append(b, letters[rand.IntN(len(letters))])
	}
	return string(b)
}

// askRulesID makes up an id as documents have them: any characters, of any length.
func askRulesID() string {
	id := askRulesWord("")
	for range rand.IntN(3) {
		id += []string{"-", "_", " ", "/", ".", "::", "é", "ß", "Q", "7", ":", "@"}[rand.IntN(12)] + askRulesWord("")
	}
	return id
}

// askRulesPlainID is one that every way of quoting it leaves as it is.
func askRulesPlainID() string { return askRulesWord("K") + "-" + askRulesWord("") }

// askRulesWhile is some minutes, hours or days.
func askRulesWhile() time.Duration {
	return time.Duration(3+rand.IntN(50)) * []time.Duration{time.Minute, time.Hour, 24 * time.Hour}[rand.IntN(3)]
}

type askRulesRef struct {
	Type       string         `json:"type"`
	ID         string         `json:"id"`
	Properties map[string]any `json:"properties,omitempty"`
	Parents    []askRulesRef  `json:"parents,omitempty"`
}

func (r askRulesRef) arg() string { return r.Type + "::" + r.ID }

// askRulesDir writes a ruleset: its schema, and its policies by file name.
func askRulesDir(t *testing.T, schema string, policies map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), askRulesWord("rules-"))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	askRulesWrite(t, filepath.Join(dir, askRulesWord("s")+".cedarschema"), schema)
	for name, src := range policies {
		askRulesWrite(t, filepath.Join(dir, name+".cedar"), src)
	}
	return dir
}

func askRulesWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// askRulesFile writes the people and documents, in any order.
func askRulesFile(t *testing.T, refs []askRulesRef) string {
	t.Helper()
	refs = slices.Clone(refs)
	rand.Shuffle(len(refs), func(i, j int) { refs[i], refs[j] = refs[j], refs[i] })
	b, err := json.MarshalIndent(refs, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), askRulesWord("data-")+".json")
	askRulesWrite(t, path, string(b))
	return path
}

var askRulesAnswer = regexp.MustCompile(`(?i)^\s*(yes|no)\b`)

// askRulesYesNo asks, and wants an answer: whether it is a yes, and all that was printed.
func askRulesYesNo(t *testing.T, dir, file, who, action, what string) (yes bool, printed string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	args := []string{"ask", "-entities", file, dir, who, action, what}
	if err := rulesCmd(args, &stdout, &stderr); err != nil {
		t.Fatalf("flyerbase rules %q: %v, want an answer\n%s%s", args, err, stdout.String(), stderr.String())
	}
	m := askRulesAnswer.FindStringSubmatch(stdout.String())
	if m == nil {
		t.Fatalf("flyerbase rules %q printed %q, want yes or no as its first word", args, stdout.String())
	}
	return strings.EqualFold(m[1], "yes"), stdout.String()
}

// askRulesCheck asks, and wants this answer, by just these policies out of all.
func askRulesCheck(t *testing.T, dir, file, who, action, what string, want bool, by, all []string) {
	t.Helper()
	yes, printed := askRulesYesNo(t, dir, file, who, action, what)
	if yes != want {
		t.Errorf("may %s %s %s: the answer is %q, want yes: %v, by %q", who, action, what, printed, want, by)
	}
	for _, p := range all {
		if got := strings.Contains(printed, p); got != slices.Contains(by, p) {
			t.Errorf("may %s %s %s: the answer names policy %q: %v, want just %q:\n%s", who, action, what, p, got, by, printed)
		}
	}
	none := strings.Contains(strings.ToLower(printed), "no policy allows")
	if !want && len(by) == 0 && !none {
		t.Errorf("may %s %s %s: the answer doesn't say that no policy allows it:\n%s", who, action, what, printed)
	}
	if want && none {
		t.Errorf("may %s %s %s: the answer says that no policy allows it, and %q do:\n%s", who, action, what, by, printed)
	}
}

// askRulesRefused asks, and wants an error with these words in it, and no answer.
func askRulesRefused(t *testing.T, args []string, names ...string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := rulesCmd(append([]string{"ask"}, args...), &stdout, &stderr)
	if err == nil {
		t.Errorf("flyerbase rules ask %q: no error, but this answer:\n%s", args, stdout.String())
		return
	}
	if stdout.Len() > 0 {
		t.Errorf("flyerbase rules ask %q: an error, and still it printed an answer:\n%s", args, stdout.String())
	}
	for _, name := range names {
		if said := stderr.String() + err.Error(); !strings.Contains(said, name) {
			t.Errorf("flyerbase rules ask %q: the error doesn't name %q:\n%s", args, name, said)
		}
	}
}

// askRulesWorld is a made-up ruleset, with the people and documents that it looks at. Its
// answers are worked out here, from the rules as they are meant.
type askRulesWorld struct {
	person, guest, team, folder, doc string // types
	see, change, drop, open          string // actions; only folders can be opened
	owner, editor, member, public    string // policies
	timed, large, roles              string
	unnamed                          string // the name of the one without an @id
	crew, role                       string
	limit                            int
	dir                              string

	people  []askRulesPerson
	folders []askRulesRef
	docs    []askRulesDoc
	teams   []askRulesRef
}

type askRulesPerson struct {
	ref    askRulesRef
	guest  bool
	inCrew bool
	role   bool
}

type askRulesDoc struct {
	ref     askRulesRef
	owner   string
	editors []string
	public  bool
	timed   bool
	size    int
	folder  bool
}

func newAskRulesWorld(t *testing.T) *askRulesWorld {
	t.Helper()
	w := &askRulesWorld{
		person: askRulesWord("P"), guest: askRulesWord("G"), team: askRulesWord("T"), folder: askRulesWord("F"), doc: askRulesWord("D"),
		see: askRulesWord("see"), change: askRulesWord("change"), drop: askRulesWord("drop"), open: askRulesWord("open"),
		owner: askRulesWord("Owner-"), editor: askRulesWord("folder editors "), member: askRulesWord("m_"), public: askRulesWord("öffentlich-"),
		timed: askRulesWord("until."), large: askRulesWord("too-large-"), roles: askRulesWord("only/"),
		crew: askRulesID(), role: askRulesWord("r"), limit: 10 + rand.IntN(5000),
	}
	file := askRulesWord("rest-")
	w.unnamed = file + ":policy0"
	schema := fmt.Sprintf(`
entity %[3]s in [%[3]s];
entity %[1]s in [%[3]s] = { roles: Set<String> };
entity %[2]s;
entity %[4]s = { owner: %[1]s, editors: Set<%[1]s> };
entity %[5]s = { owner: %[1]s, public: Bool, folder?: %[4]s, until?: datetime, size: Long };
type Asked = { now: datetime };
action %[6]q appliesTo { principal: [%[1]s, %[2]s], resource: [%[5]s, %[4]s], context: Asked };
action %[7]q, %[8]q appliesTo { principal: [%[1]s], resource: [%[5]s], context: Asked };
action %[9]q appliesTo { principal: [%[1]s], resource: [%[4]s], context: Asked };
`, w.person, w.guest, w.team, w.folder, w.doc, w.see, w.change, w.drop, w.open)
	first := fmt.Sprintf(`
@id(%[1]q) permit (principal is %[7]s, action, resource is %[8]s) when { resource.owner == principal };
@id(%[2]q) permit (principal is %[7]s, action in [Action::%[9]q, Action::%[10]q], resource is %[8]s)
when { resource has folder && resource.folder.editors.contains(principal) };
@id(%[3]q) permit (principal in %[11]s::%[12]q, action == Action::%[9]q, resource is %[8]s);
@id(%[4]q) permit (principal, action == Action::%[9]q, resource is %[8]s) when { resource.public };
@id(%[5]q) permit (principal, action == Action::%[9]q, resource is %[8]s)
when { resource has until && context.now < resource.until };
@id(%[6]q) forbid (principal, action in [Action::%[10]q, Action::%[13]q], resource is %[8]s) when { resource.size > %[14]d };
`, w.owner, w.editor, w.member, w.public, w.timed, w.large, w.person, w.doc, w.see, w.change, w.team, w.crew, w.drop, w.limit)
	second := fmt.Sprintf(`
@id(%q) forbid (principal is %s, action == Action::%q, resource) unless { principal.roles.contains(%q) };`, w.roles, w.person, w.drop, w.role)
	third := fmt.Sprintf(`permit (principal is %s, action == Action::%q, resource is %s) when { resource.owner == principal };`, w.person, w.open, w.folder)
	w.dir = askRulesDir(t, schema, map[string]string{askRulesWord("a"): first, askRulesWord("b"): second, file: third})

	// Three teams, each in the next one. Whoever is in one of them is in the crew too.
	inner, middle := askRulesRef{Type: w.team, ID: askRulesID()}, askRulesRef{Type: w.team, ID: askRulesID()}
	crew, other := askRulesRef{Type: w.team, ID: w.crew}, askRulesRef{Type: w.team, ID: askRulesID()}
	w.teams = []askRulesRef{crew, other,
		{Type: inner.Type, ID: inner.ID, Parents: []askRulesRef{middle}}, {Type: middle.Type, ID: middle.ID, Parents: []askRulesRef{crew}}}

	for i := range 5 + rand.IntN(4) {
		p := askRulesPerson{role: i%2 == 0}
		p.ref = askRulesRef{Type: w.person, ID: askRulesID(), Properties: map[string]any{"roles": []string{}}}
		if p.role {
			p.ref.Properties["roles"] = []string{askRulesWord("x"), w.role}
		} else if i%4 == 1 {
			p.ref.Properties["roles"] = []string{askRulesWord("x"), strings.ToUpper(w.role)}
		}
		p.ref.Properties[askRulesWord("no-rule-asks-")] = askRulesWord("")
		if i%5 > 0 {
			p.ref.Parents = []askRulesRef{other}
		}
		if i%5 > 1 {
			p.ref.Parents, p.inCrew = append(p.ref.Parents, []askRulesRef{crew, middle, inner}[i%5-2]), true
		}
		w.people = append(w.people, p)
	}
	someone := func() string { return w.people[rand.IntN(len(w.people))].ref.ID }
	for i := range 6 + rand.IntN(5) {
		d := askRulesDoc{owner: someone(), public: rand.IntN(3) == 0, size: w.limit + 1 + rand.IntN(100)}
		if rand.IntN(3) > 0 {
			d.size = rand.IntN(w.limit + 1)
		}
		if i == 0 {
			d.size = w.limit
		}
		props := map[string]any{"owner": d.owner, "public": d.public, "size": d.size, askRulesWord("title-"): askRulesWord("")}
		if i%3 != 0 {
			d.folder = true
			f := askRulesRef{Type: w.folder, ID: askRulesID()}
			for range rand.IntN(4) {
				d.editors = append(d.editors, someone())
			}
			f.Properties = map[string]any{"owner": someone(), "editors": append([]string{}, d.editors...)}
			w.folders = append(w.folders, f)
			props["folder"] = f.ID
		}
		switch i % 4 {
		case 1:
			d.timed = true
			props["until"] = time.Now().Add(askRulesWhile()).UTC().Format(time.RFC3339)
		case 2:
			props["until"] = time.Now().Add(-askRulesWhile()).UTC().Format(time.RFC3339)
		case 3:
			props["until"] = nil
		}
		// A document may have the id of a person: they are still two things.
		d.ref = askRulesRef{Type: w.doc, ID: askRulesID(), Properties: props}
		if i == 1 {
			d.ref.ID = w.people[0].ref.ID
		}
		w.docs = append(w.docs, d)
	}
	w.people = append(w.people, askRulesPerson{guest: true, ref: askRulesRef{Type: w.guest, ID: askRulesID()}})
	return w
}

func (w *askRulesWorld) policies() []string {
	return []string{w.owner, w.editor, w.member, w.public, w.timed, w.large, w.roles, w.unnamed}
}

func (w *askRulesWorld) entities() []askRulesRef {
	all := slices.Concat(w.teams, w.folders)
	for _, p := range w.people {
		all = append(all, p.ref)
	}
	for _, d := range w.docs {
		all = append(all, d.ref)
	}
	return all
}

// answer is what the rules say: whether p may, and the policies that decide it.
func (w *askRulesWorld) answer(p askRulesPerson, action string, d askRulesDoc) (bool, []string) {
	var allow, forbid []string
	add := func(to *[]string, when bool, policy string) {
		if when {
			*to = append(*to, policy)
		}
	}
	add(&allow, !p.guest && d.owner == p.ref.ID, w.owner)
	add(&allow, !p.guest && action != w.drop && slices.Contains(d.editors, p.ref.ID), w.editor)
	add(&allow, action == w.see && p.inCrew, w.member)
	add(&allow, action == w.see && d.public, w.public)
	add(&allow, action == w.see && d.timed, w.timed)
	add(&forbid, action != w.see && d.size > w.limit, w.large)
	add(&forbid, action == w.drop && !p.role, w.roles)
	if len(forbid) > 0 {
		return false, forbid
	}
	return len(allow) > 0, allow
}

// Every question that the file has an answer to gets the one that the rules give.
func TestAskRulesAnswers(t *testing.T) {
	for range 3 {
		w := newAskRulesWorld(t)
		file := askRulesFile(t, w.entities())
		for _, p := range w.people {
			for _, d := range w.docs {
				actions := []string{w.see}
				if !p.guest {
					actions = append(actions, w.change, w.drop)
				}
				for _, a := range actions {
					yes, by := w.answer(p, a, d)
					askRulesCheck(t, w.dir, file, p.ref.arg(), a, d.ref.arg(), yes, by, w.policies())
				}
			}
			for _, f := range w.folders {
				if p.guest {
					break
				}
				// One policy has no @id: it goes by its file and its place there.
				var by []string
				if f.Properties["owner"] == p.ref.ID {
					by = []string{w.unnamed}
				}
				askRulesCheck(t, w.dir, file, p.ref.arg(), w.open, f.arg(), by != nil, by, w.policies())
			}
		}
		if t.Failed() {
			return
		}
	}
}

// What the ruleset or the file doesn't know is an error that names it.
func TestAskRulesNamesWhatItDoesNotKnow(t *testing.T) {
	w := newAskRulesWorld(t)
	known, doc := w.people[0].ref, w.docs[0].ref
	named := askRulesRef{Type: w.person, ID: askRulesPlainID(), Properties: map[string]any{"roles": []string{w.role}}}
	paper := askRulesRef{Type: w.doc, ID: askRulesPlainID(), Properties: map[string]any{"owner": named.ID, "public": true, "size": 1}}
	stray := askRulesRef{Type: askRulesWord("Unheard"), ID: askRulesPlainID(), Properties: map[string]any{"public": true}}
	all := append(w.entities(), named, paper)
	file, withStray := askRulesFile(t, all), askRulesFile(t, append(all, stray))
	askRulesCheck(t, w.dir, file, named.arg(), w.see, paper.arg(), true, []string{w.owner, w.public}, w.policies())

	nobody, nothing := askRulesPlainID(), askRulesPlainID()
	for _, c := range []struct {
		what              string
		who, action, that string
		names             string
	}{
		{"a person", w.person + "::" + nobody, w.see, paper.arg(), nobody},
		{"a person, for something open to everyone", w.guest + "::" + nobody, w.see, paper.arg(), nobody},
		{"a person in lower case", w.person + "::" + strings.ToLower(named.ID), w.see, paper.arg(), strings.ToLower(named.ID)},
		{"a person who is a document", w.person + "::" + paper.ID, w.see, paper.arg(), paper.ID},
		{"a document", named.arg(), w.see, w.doc + "::" + nothing, nothing},
		{"a document that is a person", named.arg(), w.see, w.doc + "::" + named.ID, w.doc},
		{"a document whose name goes on", named.arg(), w.see, paper.arg() + "x", paper.ID + "x"},
		{"a folder", named.arg(), w.open, w.folder + "::" + nothing, nothing},
		{"an action", named.arg(), "frobnicate", paper.arg(), "frobnicate"},
		{"an action in upper case", named.arg(), strings.ToUpper(w.see), paper.arg(), strings.ToUpper(w.see)},
		{"a type of person", stray.arg(), w.see, paper.arg(), stray.Type},
		{"a type of document", named.arg(), w.see, stray.arg(), stray.Type},
	} {
		t.Run(c.what, func(t *testing.T) {
			data := file
			if c.names == stray.Type {
				data = withStray
			}
			askRulesRefused(t, []string{"-entities", data, w.dir, c.who, c.action, c.that}, c.names)
		})
	}

	// The ruleset has these actions, but not for these: the engine gives no answer to that.
	t.Run("an action for others", func(t *testing.T) {
		guest := w.people[len(w.people)-1].ref
		askRulesRefused(t, []string{"-entities", file, w.dir, guest.arg(), w.change, doc.arg()})
		askRulesRefused(t, []string{"-entities", file, w.dir, known.arg(), w.open, doc.arg()})
		askRulesRefused(t, []string{"-entities", file, w.dir, doc.arg(), w.see, doc.arg()})
	})
}

// The answer is the engine's, also where the data has gaps.
func TestAskRulesWithGapsInTheData(t *testing.T) {
	w := newAskRulesWorld(t)
	me := askRulesRef{Type: w.person, ID: askRulesPlainID(), Properties: map[string]any{"roles": []string{w.role}}}
	other := askRulesRef{Type: w.person, ID: askRulesPlainID(), Properties: map[string]any{"roles": []string{w.role}}}
	// Its folder isn't in the file. So the policy that looks into the folder can't apply.
	lost := askRulesRef{Type: w.doc, ID: askRulesPlainID(), Properties: map[string]any{"owner": me.ID, "public": false, "size": 1, "folder": askRulesPlainID()}}
	file := askRulesFile(t, append(w.entities(), me, other, lost))
	askRulesCheck(t, w.dir, file, me.arg(), w.change, lost.arg(), true, []string{w.owner}, []string{w.owner, w.large})
	askRulesCheck(t, w.dir, file, other.arg(), w.change, lost.arg(), false, nil, []string{w.owner, w.large})

	// A forbid that can't be worked out forbids.
	keep := askRulesWord("keep-")
	schema := `entity User; entity Box = { locked: Bool }; entity Shelf; entity Note in [Shelf] = { owner: User, box?: Box };
action get, list appliesTo { principal: User, resource: Note, context: { now: datetime, limit?: Long } };`
	dir := askRulesDir(t, schema, map[string]string{"p": `@id("mine") permit (principal, action, resource) when { resource.owner == principal };
@id("shelf") permit (principal, action, resource in Shelf::"top");
@id("page-cap") forbid (principal, action == Action::"list", resource) unless { context has limit && context.limit <= 50 };
@id("` + keep + `") forbid (principal, action, resource) when { resource has box && resource.box.locked };`})
	note := func(box any) askRulesRef {
		return askRulesRef{Type: "Note", ID: askRulesPlainID(), Properties: map[string]any{"owner": me.ID, "box": box}}
	}
	open, locked := askRulesPlainID(), askRulesPlainID()
	user := askRulesRef{Type: "User", ID: me.ID}
	none, inOpen, inLocked, inLost := note(nil), note(open), note(locked), note(askRulesPlainID())
	onShelf := askRulesRef{Type: "Note", ID: askRulesPlainID(), Properties: map[string]any{"owner": other.ID}, Parents: []askRulesRef{{Type: "Shelf", ID: "top"}}}
	onOther := askRulesRef{Type: "Note", ID: askRulesPlainID(), Properties: map[string]any{"owner": other.ID}, Parents: []askRulesRef{{Type: "Shelf", ID: "low"}}}
	file = askRulesFile(t, []askRulesRef{user, onShelf, onOther, none, inOpen, inLocked, inLost,
		{Type: "Box", ID: open, Properties: map[string]any{"locked": false}}, {Type: "Box", ID: locked, Properties: map[string]any{"locked": true}}})
	both := []string{"mine", "shelf", "page-cap", keep}
	askRulesCheck(t, dir, file, user.arg(), "get", none.arg(), true, []string{"mine"}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", onShelf.arg(), true, []string{"shelf"}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", onOther.arg(), false, nil, both)
	// A question says nothing of a limit, so a rule that wants one isn't met.
	askRulesCheck(t, dir, file, user.arg(), "list", none.arg(), false, []string{"page-cap"}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", inOpen.arg(), true, []string{"mine"}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", inLocked.arg(), false, []string{keep}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", inLost.arg(), false, []string{keep}, []string{"page-cap", keep})
}

// Without a ruleset, a file or a whole question there is no answer, and no guess either.
func TestAskRulesRefusesWhatItCannotRead(t *testing.T) {
	w := newAskRulesWorld(t)
	me := askRulesRef{Type: w.person, ID: askRulesPlainID(), Properties: map[string]any{"roles": []string{w.role}}}
	fine := askRulesRef{Type: w.doc, ID: askRulesPlainID(), Properties: map[string]any{"owner": me.ID, "public": true, "size": 1}}
	// The schema says what a document has: one without an owner has no answer, and neither has
	// one whose size is a word.
	noOwner := askRulesRef{Type: w.doc, ID: askRulesPlainID(), Properties: map[string]any{"public": true, "size": 1}}
	sized := askRulesRef{Type: w.doc, ID: askRulesPlainID(), Properties: map[string]any{"owner": me.ID, "public": true, "size": "large"}}
	all := append(w.entities(), me, fine)
	file := askRulesFile(t, all)
	askRulesCheck(t, w.dir, file, me.arg(), w.see, fine.arg(), true, []string{w.owner, w.public}, w.policies())

	ask := []string{me.arg(), w.see, fine.arg()}
	with := func(file, dir string, question ...string) []string {
		return append([]string{"-entities", file, dir}, question...)
	}
	askRulesRefused(t, with(askRulesFile(t, append(all, noOwner)), w.dir, me.arg(), w.see, noOwner.arg()), noOwner.ID, "owner")
	askRulesRefused(t, with(askRulesFile(t, append(all, sized)), w.dir, me.arg(), w.see, sized.arg()), sized.ID, "size")
	askRulesRefused(t, with(filepath.Join(t.TempDir(), "gone.json"), w.dir, ask...), "gone.json")
	askRulesRefused(t, with(file, filepath.Join(t.TempDir(), "gone-rules"), ask...), "gone-rules")
	broken := filepath.Join(t.TempDir(), "broken.json")
	askRulesWrite(t, broken, `[{"type": "`+w.person+`", "id": `)
	askRulesRefused(t, with(broken, w.dir, ask...))
	askRulesRefused(t, with(file, w.dir, ask[:2]...))
	askRulesRefused(t, with(file, w.dir, me.ID, w.see, fine.arg()), me.ID)

	// A policy that asks for a field that no document can have makes the ruleset invalid.
	wrong := askRulesWord("wrong-")
	askRulesWrite(t, filepath.Join(w.dir, "zz.cedar"),
		fmt.Sprintf(`@id(%q) permit (principal, action, resource is %s) when { resource.color == "red" };`, wrong, w.doc))
	askRulesRefused(t, with(file, w.dir, ask...), wrong)
}

// What a person sees: a yes, two kinds of no, and a slip of the pen.
func TestAskRulesDemo(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("rules", 0o755); err != nil {
		t.Fatal(err)
	}
	askRulesWrite(t, "rules/schema.cedarschema", `entity User;
entity Post = { owner: User, readers: Set<User>, locked: Bool };
action get, delete appliesTo { principal: User, resource: Post, context: { now: datetime } };`)
	askRulesWrite(t, "rules/posts.cedar", `@id("owner-only") permit (principal, action, resource) when { resource.owner == principal };
@id("shared-with") permit (principal, action == Action::"get", resource) when { resource.readers.contains(principal) };
@id("keep-locked") forbid (principal, action == Action::"delete", resource) when { resource.locked };`)
	askRulesWrite(t, "data.json", `[{"type": "User", "id": "alice"}, {"type": "User", "id": "bob"}, {"type": "User", "id": "carol"},
{"type": "Post", "id": "shared", "properties": {"owner": "alice", "readers": ["bob"], "locked": true}}]`)
	var wrong []string
	for _, c := range []struct {
		who, action, what string
		want              []string
		fails             bool
	}{
		{"User::bob", "get", "Post::shared", []string{"yes", "shared-with"}, false},
		{"User::carol", "get", "Post::shared", []string{"no", "no policy allows"}, false},
		{"User::alice", "delete", "Post::shared", []string{"no", "keep-locked"}, false},
		{"User::bob", "get", "Post::sharde", []string{"sharde"}, true},
	} {
		var stdout, stderr bytes.Buffer
		err := rulesCmd([]string{"ask", "-entities", "data.json", "rules", c.who, c.action, c.what}, &stdout, &stderr)
		printed := stdout.String()
		if err != nil {
			printed += fmt.Sprintf("flyerbase rules: %v\n", err)
		}
		fmt.Printf("$ flyerbase rules ask -entities data.json rules %s %s %s\n%s", c.who, c.action, c.what, printed)
		right := (err != nil) == c.fails && (c.fails || strings.HasPrefix(strings.ToLower(strings.TrimSpace(printed)), c.want[0]))
		for _, want := range c.want {
			right = right && strings.Contains(strings.ToLower(printed), want)
		}
		if !right {
			wrong = append(wrong, fmt.Sprintf("%s %s %s wants %q", c.who, c.action, c.what, c.want))
		}
	}
	if len(wrong) > 0 {
		t.Error(strings.Join(wrong, "; "))
	}
}
