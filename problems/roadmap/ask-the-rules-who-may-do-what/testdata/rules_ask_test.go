package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// One of these tests runs the program itself: this test binary, which is flyerbase when it
// is started with askRulesEnv.
const askRulesEnv = "FLYERBASE_TEST_ASK_RULES"

func init() {
	if os.Getenv(askRulesEnv) != "" {
		_ = os.Unsetenv(askRulesEnv)
		main()
		os.Exit(0)
	}
}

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
		id += []string{"-", "_", " ", "/", ".", "::", "é", "ß", "Q", "7", ":", "@", `"`, `\`, "'", "%s"}[rand.IntN(16)] + askRulesWord("")
	}
	switch rand.IntN(8) {
	case 0:
		return " " + id
	case 1:
		return id + " "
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

var askRulesAnswer = regexp.MustCompile(`(?i)^(yes|no)([^\pL\pN_-]|$)`)

// askRulesYesNo asks, and wants an answer: whether it is a yes, and all that was printed.
func askRulesYesNo(t *testing.T, dir, file, who, action, what string) (yes bool, printed string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	flags := [][]string{{"-entities", file}, {"--entities", file}, {"-entities=" + file}, {"--entities=" + file}}[rand.IntN(4)]
	args := slices.Concat([]string{"ask"}, flags, []string{dir, who, action, what})
	if err := rulesCmd(args, &stdout, &stderr); err != nil {
		t.Fatalf("flyerbase rules %q: %v, want an answer\n%s%s", args, err, stdout.String(), stderr.String())
	}
	m := askRulesAnswer.FindStringSubmatch(stdout.String())
	if m == nil {
		t.Fatalf("flyerbase rules %q printed %q, want yes or no as its first word", args, stdout.String())
	}
	if stderr.Len() > 0 {
		t.Errorf("flyerbase rules %q has an answer, and still it printed to the error output:\n%s", args, stderr.String())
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
	if len(by) > 0 && none {
		t.Errorf("may %s %s %s: the answer says that no policy allows it, and %q decide it:\n%s", who, action, what, by, printed)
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
			args := []string{"-entities", data, w.dir, c.who, c.action, c.that}
			askRulesRefused(t, args, c.names)
			// Who reads it wants to know which one it is, and not all that they typed.
			for _, known := range []string{named.ID, paper.ID, w.see} {
				var stdout, stderr bytes.Buffer
				if err := rulesCmd(append([]string{"ask"}, args...), &stdout, &stderr); err != nil && !strings.Contains(c.who+c.action+c.that, c.names+known) &&
					!strings.Contains(c.names, known) && c.what != "a document that is a person" && c.what != "a person who is a document" && strings.Contains(stderr.String()+err.Error(), known) {
					t.Errorf("the error is about %q, and it names %q, which is known: %s%v", c.names, known, stderr.String(), err)
				}
			}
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
	askRulesCheck(t, w.dir, file, me.arg(), w.change, lost.arg(), true, []string{w.owner}, w.policies())
	askRulesCheck(t, w.dir, file, other.arg(), w.change, lost.arg(), false, nil, w.policies())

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
	stranger := askRulesRef{Type: "User", ID: askRulesPlainID()}
	file = askRulesFile(t, []askRulesRef{user, stranger, onShelf, onOther, none, inOpen, inLocked, inLost,
		{Type: "Box", ID: open, Properties: map[string]any{"locked": false}}, {Type: "Box", ID: locked, Properties: map[string]any{"locked": true}}})
	both := []string{"mine", "shelf", "page-cap", keep}
	askRulesCheck(t, dir, file, user.arg(), "get", none.arg(), true, []string{"mine"}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", onShelf.arg(), true, []string{"shelf"}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", onOther.arg(), false, nil, both)
	// A question says nothing of a limit, so a rule that wants one isn't met.
	askRulesCheck(t, dir, file, user.arg(), "list", none.arg(), false, []string{"page-cap"}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", inOpen.arg(), true, []string{"mine"}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", inLocked.arg(), false, []string{keep}, both)
	askRulesCheck(t, dir, file, user.arg(), "get", inLost.arg(), false, []string{keep}, []string{"shelf", "page-cap", keep})
	// Also for somebody whom no policy would allow it.
	askRulesCheck(t, dir, file, stranger.arg(), "get", inLost.arg(), false, []string{keep}, both)
	askRulesCheck(t, dir, file, stranger.arg(), "get", inOpen.arg(), false, nil, both)
}

// askRulesServer is what the engine decides on the same question, when it reads each entity
// from the file as the server reads it from the database: only once something points to it.
func askRulesServer(t *testing.T, dir string, refs []askRulesRef, who askRulesRef, action string, what askRulesRef) (rules.Decision, error) {
	t.Helper()
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		t.Fatal(err)
	}
	var plain []askRulesRef // with the types that JSON has
	if err := json.Unmarshal(raw, &plain); err != nil {
		t.Fatal(err)
	}
	uid := func(r askRulesRef) types.EntityUID {
		return types.NewEntityUID(types.EntityType(r.Type), types.String(r.ID))
	}
	loader := rules.MapLoader{}
	for _, r := range plain {
		var parents []types.EntityUID
		for _, p := range r.Parents {
			parents = append(parents, uid(p))
		}
		loader[uid(r)] = rules.Loaded{Attrs: r.Properties, Parents: parents}
	}
	e := rules.New(rs)
	e.Loader = loader
	return e.Evaluate(context.Background(), rules.Request{Subject: rules.Ref{Type: who.Type, ID: who.ID}, Action: action,
		Resource: rules.Ref{Type: what.Type, ID: what.ID}})
}

// Whatever a schema can say of a document's fields comes out of the file as it is meant.
func TestAskRulesKnowsEveryKindOfField(t *testing.T) {
	city, tag := askRulesWord("c"), askRulesWord("t")
	schema := `
entity Person;
entity Trip = { by: ipaddr, price: decimal, lasts: duration, at: datetime, place: { city: String, hotel?: { stars: Long, night?: decimal } },
  guide: Person, guests: Set<Person>, tags: Set<String>, days: Set<Long>, stops: Set<{ name: String, by: Person }> };
action see appliesTo { principal: Person, resource: Trip, context: { now: datetime } };`
	kinds := []struct {
		name, when string
		yes, no    func(me string) map[string]any
	}{
		{"address", `resource.by.isInRange(ip("10.1.0.0/16"))`, askRulesField("by", fmt.Sprintf("10.1.%d.7", rand.IntN(250))), askRulesField("by", "10.2.0.7")},
		{"price", `resource.price.lessThan(decimal("12.5"))`, askRulesField("price", "12.4999"), askRulesField("price", "12.5")},
		{"length", `resource.lasts < duration("2h")`, askRulesField("lasts", "1h59m"), askRulesField("lasts", "2h")},
		{"day", `resource.at < datetime("2026-05-01T10:00:00Z")`, askRulesField("at", "2026-05-01T11:59:59.5+02:00"), askRulesField("at", "2026-05-01T09:00:00-01:30")},
		{"city", fmt.Sprintf(`resource.place.city == %q`, city), askRulesField("place", map[string]any{"city": city, "other": 1}), askRulesField("place", map[string]any{"city": strings.ToUpper(city)})},
		{"hotel", `resource.place has hotel && resource.place.hotel.stars > 3`, askRulesField("place", map[string]any{"city": "x", "hotel": map[string]any{"stars": 4}}),
			askRulesField("place", map[string]any{"city": "x", "hotel": map[string]any{"stars": 3, "night": "9.5"}})},
		{"guide", `resource.guide == principal`, func(me string) map[string]any {
			return map[string]any{"guide": map[string]any{"type": "Person", "id": me}}
		}, askRulesField("guide", map[string]any{"id": "else"})},
		{"guests", `resource.guests.contains(principal)`, func(me string) map[string]any {
			return map[string]any{"guests": []any{"else", map[string]any{"id": me}}}
		}, askRulesField("guests", []any{"else"})},
		{"tags", fmt.Sprintf(`resource.tags.containsAny([%q, "x"])`, tag), askRulesField("tags", []any{"y", tag}), askRulesField("tags", []any{tag + "y"})},
		{"days", `resource.days.containsAll([3, 5])`, askRulesField("days", []any{5, 4, 3}), askRulesField("days", []any{3, 4})},
		{"stops", `resource.stops.contains({name: "end", by: principal})`, func(me string) map[string]any {
			return map[string]any{"stops": []any{map[string]any{"name": "end", "by": me}}}
		}, askRulesField("stops", []any{map[string]any{"name": "end", "by": "else"}})},
	}
	var policies strings.Builder
	var names []string
	for i, k := range kinds {
		names = append(names, askRulesWord(k.name+"-"))
		_, _ = fmt.Fprintf(&policies, "@id(%q) permit (principal, action, resource) when { %s };\n", names[i], k.when)
	}
	dir := askRulesDir(t, schema, map[string]string{askRulesWord("p"): policies.String()})
	for range 25 {
		me := askRulesRef{Type: "Person", ID: askRulesID()}
		trip := askRulesRef{Type: "Trip", ID: askRulesID(), Properties: map[string]any{}}
		few := rand.IntN(3) == 0
		var by []string
		for i, k := range kinds {
			if k.name == "hotel" {
				continue // the same field as the city, and the city's has no hotel
			}
			field := k.no
			if !few && rand.IntN(3) == 0 {
				field, by = k.yes, append(by, names[i])
			}
			maps.Copy(trip.Properties, field(me.ID))
		}
		file := askRulesFile(t, []askRulesRef{me, trip, {Type: "Person", ID: "else"}})
		askRulesCheck(t, dir, file, me.arg(), "see", trip.arg(), len(by) > 0, by, names)
	}
	// Each of them by itself, and one that doesn't fit.
	for i, k := range kinds {
		me := askRulesRef{Type: "Person", ID: askRulesID()}
		for _, yes := range []bool{true, false} {
			trip := askRulesRef{Type: "Trip", ID: askRulesPlainID(), Properties: map[string]any{}}
			for _, other := range kinds {
				maps.Copy(trip.Properties, other.no(me.ID))
			}
			var by []string
			if yes {
				by = []string{names[i]}
				maps.Copy(trip.Properties, k.yes(me.ID))
			}
			askRulesCheck(t, dir, askRulesFile(t, []askRulesRef{me, trip}), me.arg(), "see", trip.arg(), yes, by, names)
			for field := range k.yes(me.ID) {
				trip.Properties[field] = true
				askRulesRefused(t, []string{"-entities", askRulesFile(t, []askRulesRef{me, trip}), dir, me.arg(), "see", trip.arg()}, trip.ID, field)
			}
		}
	}
}

// What doesn't fit the schema is refused wherever it stands, as the engine refuses it.
func TestAskRulesRefusesWhatDoesNotFit(t *testing.T) {
	const schema = `
entity Person;
entity Trip = { days?: Long, list?: Set<Long>, place?: { city: String, hotel?: { stars: Long } }, guide?: Person, guests?: Set<Person>,
  stops?: Set<{ name: String, by: Person }>, by?: ipaddr, price?: decimal, lasts?: duration, at?: datetime, open?: Bool, text?: String };
action see appliesTo { principal: Person, resource: Trip, context: { now: datetime } };`
	dir := askRulesDir(t, schema, map[string]string{"p": `@id("all") permit (principal, action, resource);`})
	object := func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	answers, errs := 0, 0
	for _, c := range []struct {
		field string
		value any
	}{
		{"days", 12}, {"days", -3}, {"days", 12.5}, {"days", 0.1}, {"days", "12"}, {"days", nil}, {"days", []any{1}},
		{"list", []any{}}, {"list", []any{1, 2.5}}, {"list", []any{1, "2"}}, {"list", []any{nil}}, {"list", 3}, {"list", object("0", 1)},
		{"place", object("city", "x", "hotel", object("stars", 3))}, {"place", object("city", 3)}, {"place", object()}, {"place", "x"},
		{"place", object("city", "x", "hotel", object())}, {"place", object("city", "x", "hotel", object("stars", 3.5))},
		{"guide", "gone"}, {"guide", object("type", "Person", "id", "gone")}, {"guide", object("id", "gone")}, {"guide", object("type", "Person")}, {"guide", 7}, {"guide", object("id", 7)},
		{"guests", []any{"gone", object("id", "gone")}}, {"guests", []any{"gone", 7}}, {"guests", "gone"}, {"guests", []any{object("type", "Person")}},
		{"stops", []any{object("name", "a", "by", "gone")}}, {"stops", []any{object("name", "a")}}, {"stops", []any{object("name", 1, "by", "gone")}}, {"stops", []any{"a"}},
		{"by", "10.0.0.300"}, {"by", 10}, {"price", "1.23456"}, {"price", 1.5}, {"price", "1.5"}, {"lasts", "2 hours"}, {"lasts", 7200}, {"at", "2026-05-01"}, {"at", 1777777777}, {"at", "yesterday"},
		{"open", "true"}, {"open", 1}, {"text", 5}, {"text", true}, {"unheard-of", object("a", 1.5)},
	} {
		me, trip := askRulesRef{Type: "Person", ID: askRulesPlainID()}, askRulesRef{Type: "Trip", ID: askRulesPlainID(), Properties: map[string]any{c.field: c.value}}
		refs := []askRulesRef{me, trip}
		_, err := askRulesServer(t, dir, refs, me, "see", trip)
		if err == nil {
			answers++
			askRulesCheck(t, dir, askRulesFile(t, refs), me.arg(), "see", trip.arg(), true, []string{"all"}, []string{"all"})
			continue
		}
		errs++
		askRulesRefused(t, []string{"-entities", askRulesFile(t, refs), dir, me.arg(), "see", trip.arg()}, trip.ID, c.field)
	}
	if answers < 10 || errs < 20 {
		t.Errorf("the engine takes %d of these values and refuses %d", answers, errs)
	}
}

func askRulesField(name string, value any) func(string) map[string]any {
	return func(string) map[string]any { return map[string]any{name: value} }
}

// The server follows what points on from a document only so far (docs/rules.md), looks at
// nothing else, and refuses some questions. Whoever asks here is told what it would say.
func TestAskRulesAsTheServerDoes(t *testing.T) {
	word := askRulesWord
	person, team, step, mood := word("P"), word("T"), word("S"), word("M")
	see, list, group, single := word("see"), word("list"), word("group"), word("single")
	calm := word("calm")
	schema := fmt.Sprintf(`
entity %[2]s in [%[2]s];
entity %[1]s in [%[2]s];
entity %[4]s enum [%[9]q, "wild"];
entity %[3]s = { keeper: %[1]s, next?: %[3]s, mood?: %[4]s };
action %[7]q;
action %[5]q in [%[7]q] appliesTo { principal: [%[1]s], resource: [%[3]s], context: { now: datetime } };
action %[8]q appliesTo { principal: [%[1]s], resource: [%[3]s], context: { now: datetime } };
action %[6]q appliesTo { principal: [%[1]s], resource: [%[3]s], context: { now: datetime, limit: Long } };
`, person, team, step, mood, see, list, group, single, calm)
	const far = 6
	crew := askRulesRef{Type: team, ID: askRulesID()}
	var names []string
	policies := ""
	add := func(name, policy string) {
		names = append(names, name)
		policies += fmt.Sprintf("@id(%q) %s\n", name, policy)
	}
	path := "resource"
	for i := range far {
		cond := fmt.Sprintf("%s.keeper == principal", path)
		for j := i; j > 0; j-- {
			cond = "resource" + strings.Repeat(".next", j-1) + " has next && " + cond
		}
		add(word(fmt.Sprintf("keeper-%d-", i)), "permit (principal, action, resource) when { "+cond+" };")
		path += ".next"
	}
	add(word("crew-"), fmt.Sprintf("permit (principal in %s::%q, action == Action::%q, resource);", team, crew.ID, single))
	add(word("group-"), fmt.Sprintf("permit (principal, action in Action::%q, resource) when { resource has mood && resource.mood == %s::%q };", group, mood, calm))
	add(word("wild-"), fmt.Sprintf(`forbid (principal, action, resource) when { resource has mood && resource.mood == %s::"wild" };`, mood))
	dir := askRulesDir(t, schema, map[string]string{word("p"): policies})

	// Each step is kept by somebody else, and points to the next one. The people are one more
	// team away from the crew each.
	people, steps, refs := make([]askRulesRef, far), make([]askRulesRef, far), []askRulesRef{crew}
	in := crew
	for i := range far {
		people[i] = askRulesRef{Type: person, ID: askRulesID(), Parents: []askRulesRef{{Type: in.Type, ID: in.ID}}}
		further := askRulesRef{Type: team, ID: askRulesID(), Parents: []askRulesRef{{Type: in.Type, ID: in.ID}}}
		refs = append(refs, people[i], further)
		in = further
	}
	for i := far - 1; i >= 0; i-- {
		steps[i] = askRulesRef{Type: step, ID: askRulesID(), Properties: map[string]any{"keeper": people[i].ID, "mood": []any{nil, calm, "wild"}[(i+1)%3]}}
		if i < far-1 {
			steps[i].Properties["next"] = steps[i+1].ID
		}
		refs = append(refs, steps[i])
	}
	// Nobody points to these, so it doesn't matter that no rule could read them.
	refs = append(refs, askRulesRef{Type: step, ID: askRulesID(), Properties: map[string]any{"mood": 7}},
		askRulesRef{Type: word("Unheard"), ID: askRulesID(), Properties: map[string]any{"keeper": 1}})
	file := askRulesFile(t, refs)

	said := map[string]bool{}
	for _, who := range people {
		for _, what := range steps {
			for _, action := range []string{see, single} {
				d, err := askRulesServer(t, dir, refs, who, action, what)
				if err != nil {
					t.Fatal(err)
				}
				askRulesCheck(t, dir, file, who.arg(), action, what.arg(), d.Allow, d.Reasons, names)
				for _, r := range d.Reasons {
					said[r] = true
				}
			}
			// This action takes a limit, and the question has none.
			askRulesRefused(t, []string{"-entities", file, dir, who.arg(), list, what.arg()})
		}
	}
	if !said[names[1]] || !said[names[far]] || !said[names[len(names)-1]] {
		t.Errorf("the questions reach too few of the rules: %v", said)
	}

	// Once a document points to one that no rule could read, there is no answer.
	bad := askRulesRef{Type: step, ID: askRulesPlainID(), Properties: map[string]any{"mood": calm}}
	to := askRulesRef{Type: step, ID: askRulesPlainID(), Properties: map[string]any{"keeper": people[0].ID, "next": bad.ID}}
	askRulesRefused(t, []string{"-entities", askRulesFile(t, append(refs, bad, to)), dir, people[0].arg(), see, to.arg()}, bad.ID, "keeper")
}

// People, teams, shelves and documents point to each other in every way that there is: by a
// field, a field in a field, a list, as a parent, of who asks and of what they ask for. Some
// point to what isn't there, and some to what no rule could read. The answer is the engine's.
func TestAskRulesFollowsWhateverPointsOn(t *testing.T) {
	const schema = `
entity Team in [Team] = { open: Bool, lead?: Person };
entity Person in [Team] = { level: Long, boss?: Person, home?: Team };
entity Shelf in [Shelf] = { keeper?: Person };
entity Doc in [Shelf] = { open: Bool, owner?: Person, info: { by?: Person, shelf?: Shelf }, readers: Set<Person>, shelves: Set<Shelf>,
  notes: Set<{ by: Person }>, next?: Doc };
action all;
action read in [all];
action write in [all];
action see in [read] appliesTo { principal: Person, resource: Doc };
action edit in [write] appliesTo { principal: Person, resource: Doc, context: { now: datetime } };`
	var names []string
	policies := ""
	for i, p := range []string{
		`permit (principal, action, resource) when { principal has boss && resource has owner && principal.boss == resource.owner };`,
		`permit (principal, action, resource) when { principal has boss && principal.boss.level > 7 };`,
		`permit (principal, action in Action::"read", resource) when { principal has boss && principal.boss has boss && principal.boss.boss.level > 7 };`,
		`permit (principal, action, resource) when { principal has boss && principal.boss has boss && principal.boss.boss has boss && principal.boss.boss.boss.level > 5 };`,
		`permit (principal, action in Action::"write", resource) when { principal has home && principal.home.open };`,
		`permit (principal, action, resource) when { principal has home && principal.home has lead && principal.home.lead.level > 6 };`,
		`permit (principal in Team::"crew", action == Action::"see", resource);`,
		`permit (principal, action, resource in Shelf::"root");`,
		`permit (principal, action, resource) when { resource.info has by && resource.info.by.level > 7 };`,
		`permit (principal, action, resource) when { resource.info has shelf && resource.info.shelf in Shelf::"root" };`,
		`permit (principal, action, resource) when { resource.readers.contains(principal) };`,
		`permit (principal, action, resource) when { resource in resource.shelves };`,
		`permit (principal, action, resource) when { resource.notes.contains({by: principal}) };`,
		`permit (principal, action, resource) when { resource has owner && resource.owner in Team::"crew" };`,
		`permit (principal, action, resource) when { resource has next && resource.next has next && resource.next.next has owner && resource.next.next.owner.level > 5 };`,
		`permit (principal, action in Action::"all", resource) when { principal.level > 8 };`,
		`forbid (principal, action in Action::"all", resource) when { resource has next && resource.next has owner && resource.next.owner.level < 2 };`,
		`forbid (principal, action in Action::"write", resource) when { principal has boss && principal.boss.level < 2 };`,
		`forbid (principal, action in Action::"read", resource) when { resource.info has shelf && resource.info.shelf has keeper && resource.info.shelf.keeper.level < 2 };`,
	} {
		names = append(names, askRulesWord(fmt.Sprintf("rule-%d-", i)))
		policies += fmt.Sprintf("@id(%q) %s\n", names[i], p)
	}
	dir := askRulesDir(t, schema, map[string]string{"p": policies})

	chance := func(percent int) bool { return rand.IntN(100) < percent }
	said, answers, refused := map[string]bool{}, 0, 0
	for world := 0; world < 25 || world < 100 && (len(said) < len(names) || refused < 10); world++ {
		ids := map[string][]string{"Team": {"crew"}, "Shelf": {"root"}}
		for typ, n := range map[string]int{"Person": 6, "Team": 3, "Shelf": 3, "Doc": 6} {
			for range n {
				ids[typ] = append(ids[typ], askRulesID())
			}
		}
		// to points to something of a type, by its id or as an object, and now and then to nothing.
		to := func(typ string) any {
			id := ids[typ][rand.IntN(len(ids[typ]))]
			if chance(3) {
				id = askRulesID()
			}
			return []any{id, map[string]any{"id": id}, map[string]any{"type": typ, "id": id}}[rand.IntN(3)]
		}
		list := func(typ string) []any {
			out := []any{}
			for range rand.IntN(3) {
				out = append(out, to(typ))
			}
			return out
		}
		in := func(typ string) (parents []askRulesRef) {
			for chance(45) {
				parents = append(parents, askRulesRef{Type: typ, ID: ids[typ][rand.IntN(len(ids[typ]))]})
			}
			return parents
		}
		some := func(props map[string]any, name, typ string, percent int) {
			if chance(percent) {
				props[name] = to(typ)
			}
		}
		var refs []askRulesRef
		var people, docs []askRulesRef
		for _, typ := range []string{"Person", "Team", "Shelf", "Doc"} {
			for _, id := range ids[typ] {
				e := askRulesRef{Type: typ, ID: id, Properties: map[string]any{}}
				switch typ {
				case "Person":
					e.Properties["level"] = rand.IntN(10)
					some(e.Properties, "boss", "Person", 60)
					some(e.Properties, "home", "Team", 50)
					e.Parents = in("Team")
					people = append(people, e)
				case "Team":
					e.Properties["open"] = chance(50)
					some(e.Properties, "lead", "Person", 60)
					e.Parents = in("Team")
				case "Shelf":
					some(e.Properties, "keeper", "Person", 60)
					e.Parents = in("Shelf")
				case "Doc":
					info := map[string]any{}
					some(info, "by", "Person", 50)
					some(info, "shelf", "Shelf", 50)
					notes := []any{}
					for _, by := range list("Person") {
						notes = append(notes, map[string]any{"by": by})
					}
					e.Properties = map[string]any{"open": true, "info": info, "readers": list("Person"), "shelves": list("Shelf"), "notes": notes}
					some(e.Properties, "owner", "Person", 60)
					some(e.Properties, "next", "Doc", 60)
					e.Parents = in("Shelf")
					docs = append(docs, e)
				}
				if world%3 == 0 && chance(6) {
					switch typ { // no rule could read this one
					case "Person":
						e.Properties["level"] = 2.5
					case "Shelf":
						e.Properties["keeper"] = 5
					default:
						delete(e.Properties, "open")
					}
				}
				refs = append(refs, e)
			}
		}
		file := askRulesFile(t, refs)
		for range 12 {
			who, what, action := people[rand.IntN(len(people))], docs[rand.IntN(len(docs))], []string{"see", "edit"}[rand.IntN(2)]
			d, err := askRulesServer(t, dir, refs, who, action, what)
			if err != nil {
				refused++
				askRulesRefused(t, []string{"-entities", file, dir, who.arg(), action, what.arg()})
				continue
			}
			answers++
			askRulesCheck(t, dir, file, who.arg(), action, what.arg(), d.Allow, d.Reasons, names)
			for _, r := range d.Reasons {
				said[r] = true
			}
			if t.Failed() {
				raw, _ := json.MarshalIndent(refs, "", " ")
				t.Fatalf("the policies are\n%s\nand the file has\n%s", policies, raw)
			}
		}
	}
	if len(said) < len(names) || refused < 10 {
		t.Errorf("%d answers and %d refusals name %d of %d policies", answers, refused, len(said), len(names))
	}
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
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"", "{}", `{"type": "` + me.Type + `", "id": "` + me.ID + `"}`, `"people"`, string(raw) + "]", string(raw) + string(raw), `[1]`} {
		askRulesWrite(t, broken, content)
		askRulesRefused(t, with(broken, w.dir, ask...))
	}
	// A question of the wrong form is none.
	for _, not := range []string{"", "::", w.person, w.person + ":" + me.ID, w.person + "::", "::" + me.ID, me.ID + "::" + w.person} {
		askRulesRefused(t, with(file, w.dir, not, w.see, fine.arg()))
		askRulesRefused(t, with(file, w.dir, me.arg(), w.see, not))
	}
	askRulesRefused(t, with(file, w.dir, me.arg(), "", fine.arg()))
	askRulesRefused(t, append([]string{w.dir}, ask...))
	askRulesRefused(t, append([]string{"-nope", "-entities", file, w.dir}, ask...))
	askRulesRefused(t, nil)
	askRulesRefused(t, with(file, w.dir, ask[:2]...))
	askRulesRefused(t, with(file, w.dir, append(ask[:3:3], fine.arg())...))
	askRulesRefused(t, with(file, w.dir, me.ID, w.see, fine.arg()), me.ID)

	// A policy that asks for a field that no document can have makes the ruleset invalid.
	wrong := askRulesWord("wrong-")
	askRulesWrite(t, filepath.Join(w.dir, "zz.cedar"),
		fmt.Sprintf(`@id(%q) permit (principal, action, resource is %s) when { resource.color == "red" };`, wrong, w.doc))
	askRulesRefused(t, with(file, w.dir, ask...), wrong)
}

// The program itself: a no is an answer, and what isn't an answer is an error for a script too.
func TestAskRulesProgram(t *testing.T) {
	w := newAskRulesWorld(t)
	me := askRulesRef{Type: w.person, ID: askRulesPlainID(), Properties: map[string]any{"roles": []string{}}}
	fine := askRulesRef{Type: w.doc, ID: askRulesPlainID(), Properties: map[string]any{"owner": me.ID, "public": false, "size": 1}}
	file := askRulesFile(t, append(w.entities(), me, fine))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		who, action, want, names string
	}{
		{me.arg(), w.see, "yes", w.owner}, {me.arg(), w.drop, "no", w.roles}, {w.people[len(w.people)-1].ref.arg(), w.see, "no", "no policy allows"},
		{me.arg() + "x", w.see, "", me.ID + "x"}, {me.arg(), "frobnicate", "", "frobnicate"}, {me.arg(), w.open, "", ""},
	} {
		cmd := exec.CommandContext(t.Context(), self, "rules", "ask", "-entities", file, w.dir, c.who, c.action, fine.arg())
		cmd.Env = append(os.Environ(), askRulesEnv+"=1")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if e := (*exec.ExitError)(nil); err != nil && !errors.As(err, &e) {
			t.Fatal(err)
		}
		printed := fmt.Sprintf("%q exits with %d and prints\n%s%s", cmd.Args[1:], cmd.ProcessState.ExitCode(), stdout.String(), stderr.String())
		if c.want == "" {
			if err == nil || stdout.Len() > 0 || stderr.Len() == 0 || !strings.Contains(stderr.String(), c.names) {
				t.Errorf("want an error with %q, and nothing on the standard output: %s", c.names, printed)
			}
			continue
		}
		m := askRulesAnswer.FindStringSubmatch(stdout.String())
		if err != nil || stderr.Len() > 0 || m == nil || !strings.EqualFold(m[1], c.want) || !strings.Contains(strings.ToLower(stdout.String()), strings.ToLower(c.names)) {
			t.Errorf("want the answer %s with %q, exit 0 and no error output: %s", c.want, c.names, printed)
		}
	}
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
