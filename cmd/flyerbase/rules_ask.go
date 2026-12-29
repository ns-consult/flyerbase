package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// rulesAsk answers whether a ruleset lets somebody do something, with the
// people and documents of a file in place of the database. A yes and a no
// are both answers; whatever keeps the engine from deciding is an error.
func rulesAsk(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rules ask", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesUsage) }
	file := fs.String("entities", "", "JSON array of entities ({type,id,properties,parents})")
	var change askedChange
	fs.Func("fields", "field paths that an update changes, separated by commas", change.addFields)
	fs.Func("document", "JSON object that a create makes", change.setDocument)
	var about askedFile
	fs.Func("size", "size in bytes of the file asked about", about.setSize)
	fs.Func("type", "content type of the file asked about", about.setType)
	owners := fs.String("owner-folders", "users", ownerFoldersUsage)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 4 || *file == "" {
		fs.Usage()
		return errors.New("want -entities FILE, and then DIR WHO ACTION WHAT")
	}
	if err := change.fits(fs.Arg(0), fs.Arg(2)); err != nil {
		return err
	}
	a, err := newRulesAsker(fs.Arg(0), *file)
	if err != nil {
		return err
	}
	a.owners = strings.Split(*owners, ",")
	d, err := a.ask(fs.Arg(1), fs.Arg(2), fs.Arg(3), change, about)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, inWords(d))
	return err
}

// rulesAsker puts questions to a ruleset, with a file for the database.
type rulesAsker struct {
	rs     *rules.RuleSet
	dir    string
	file   string
	loader rules.MapLoader
	owners []string  // the top-level folders whose second segment is the owner
	now    time.Time // the time of the questions, if it isn't when each is asked
}

func newRulesAsker(dir, file string) (*rulesAsker, error) {
	rs, err := rules.LoadDir(dir)
	if err != nil {
		return nil, err
	}
	loader, err := entitiesFile(file)
	if err != nil {
		return nil, err
	}
	return &rulesAsker{rs: rs, dir: dir, file: file, loader: loader, owners: []string{"users"}}, nil
}

// ask puts one question. who and what are TYPE::ID, and change is what an update
// or a create does, if that is known.
func (a *rulesAsker) ask(whoArg, action, whatArg string, change askedChange, about askedFile) (rules.Decision, error) {
	who, err := askedFor(whoArg)
	if err != nil {
		return rules.Decision{}, err
	}
	what, err := askedFor(whatArg)
	if err != nil {
		return rules.Decision{}, err
	}

	_, described := a.loader[what]
	isFile := what.Type == storageObject && !described
	if !isFile && (about.size != nil || about.ctype != nil) {
		if described && what.Type == storageObject {
			return rules.Decision{}, fmt.Errorf("%s describes %q already: -size and -type don't go with it", a.file, whatArg)
		}
		return rules.Decision{}, fmt.Errorf("-size and -type describe a file, and %q isn't one", whatArg)
	}

	// The engine's answer for what it can't find is no, so a slip of the pen
	// would look like a rule.
	var unknown []string
	for i, uid := range []types.EntityUID{who, what} {
		_, isEntity := a.rs.Schema.Entities[uid.Type]
		enum, isEnum := a.rs.Schema.Enums[uid.Type]
		_, inFile := a.loader[uid]
		switch arg := strconv.Quote([]string{whoArg, whatArg}[i]); {
		case isEnum && !slices.Contains(enum.Values, uid):
			unknown = append(unknown, "the ruleset has no "+arg)
		case !isEnum && !isEntity:
			unknown = append(unknown, "the ruleset has no type "+strconv.Quote(string(uid.Type)))
		case !isEnum && !inFile && (i == 0 || change.document == nil && !isFile):
			unknown = append(unknown, a.file+" has no "+arg)
		}
	}
	if _, ok := a.rs.Schema.Actions[types.NewEntityUID("Action", types.String(action))]; !ok {
		unknown = append(unknown, "the ruleset has no action "+strconv.Quote(action))
	}
	if len(unknown) > 0 {
		return rules.Decision{}, errors.New(strings.Join(slices.Compact(unknown), ", and "))
	}

	req := rules.Request{Action: action,
		Subject:  rules.Ref{Type: string(who.Type), ID: string(who.ID)},
		Resource: rules.Ref{Type: string(what.Type), ID: string(what.ID)}}
	change.addTo(&req, a.loader[what])
	if isFile {
		if err := about.addTo(&req, a.owners); err != nil {
			return rules.Decision{}, err
		}
		if err := about.enough(a.rs, a.loader, req); err != nil {
			return rules.Decision{}, err
		}
	}
	// Without the fields, the Data API's answer isn't known: it always gives
	// them with an update.
	if action == "update" && change.fields == nil {
		if err := needFields(a.rs, a.loader, req); err != nil {
			return rules.Decision{}, err
		}
	}
	e := rules.New(a.rs)
	e.Loader = a.loader
	if !a.now.IsZero() {
		e.Now = func() time.Time { return a.now }
	}
	return e.Evaluate(context.Background(), req)
}

// askedFor reads TYPE::ID.
func askedFor(arg string) (types.EntityUID, error) {
	typ, id, ok := strings.Cut(arg, "::")
	if typ == "" || !ok {
		return types.EntityUID{}, fmt.Errorf("%q is not TYPE::ID, such as User::bob", arg)
	}
	return types.NewEntityUID(types.EntityType(typ), types.String(id)), nil
}

// entitiesFile reads people and documents, as flyerbase-rules diff does.
func entitiesFile(name string) (rules.MapLoader, error) {
	raw, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	var refs []rules.Ref
	if err := json.Unmarshal(raw, &refs); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	loader := rules.MapLoader{}
	for _, r := range refs {
		var parents []types.EntityUID
		for _, p := range r.Parents {
			parents = append(parents, types.NewEntityUID(types.EntityType(p.Type), types.String(p.ID)))
		}
		loader[types.NewEntityUID(types.EntityType(r.Type), types.String(r.ID))] = rules.Loaded{Attrs: r.Properties, Parents: parents}
	}
	return loader, nil
}

// inWords is a decision with the policies that it comes from.
func inWords(d rules.Decision) string {
	var by []string
	for _, r := range d.Reasons {
		by = append(by, strconv.Quote(r))
	}
	names, allow, forbid := strings.Join(by, " and "), "allow", "forbid"
	if len(by) == 1 {
		allow, forbid = "allows", "forbids"
	}
	switch {
	case d.Allow:
		return fmt.Sprintf("yes: %s %s it", names, allow)
	case len(by) > 0:
		return fmt.Sprintf("no: %s %s it", names, forbid)
	}
	return "no: no policy allows it"
}
