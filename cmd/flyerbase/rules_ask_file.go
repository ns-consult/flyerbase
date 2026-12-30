package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cedar-policy/cedar-go"
	cedarast "github.com/cedar-policy/cedar-go/ast"
	"github.com/cedar-policy/cedar-go/x/exp/ast"

	"github.com/ns-consult/flyerbase/internal/rules"
)

const (
	storageObject     = "StorageObject"
	ownerFoldersUsage = "top-level folders whose second segment is the owner's uid, separated by commas"
)

// askedFile is what a question says of a file.
type askedFile struct {
	size  *int64
	ctype *string
}

func (f *askedFile) setSize(text string) error {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 0 {
		return errors.New("want a number of bytes")
	}
	f.size = &n
	return nil
}

func (f *askedFile) setType(text string) error {
	f.ctype = &text
	return nil
}

// addTo describes the file in req as the Storage API does.
func (f *askedFile) addTo(req *rules.Request, owners []string) error {
	name := req.Resource.ID
	segs := strings.Split(name, "/")
	if name == "" || len(name) > 1024 || !utf8.ValidString(name) {
		return fmt.Errorf("no file can have the path %q", name)
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsFunc(seg, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return fmt.Errorf("no file can have the path %q", name)
		}
	}
	var folder []rules.Ref
	for i := 1; i < len(segs); i++ {
		id := strings.Join(segs[:i], "/")
		req.Entities = append(req.Entities, rules.Ref{Type: "Folder", ID: id, Properties: map[string]any{}, Parents: folder})
		folder = []rules.Ref{{Type: "Folder", ID: id}}
	}
	props := map[string]any{"path": name, "size": int64(0), "contentType": ""}
	if f.size != nil {
		props["size"] = *f.size
	}
	if f.ctype != nil {
		props["contentType"] = *f.ctype
	}
	if len(segs) >= 3 && slices.Contains(owners, segs[0]) {
		props["owner"] = segs[1]
	}
	req.Resource.Properties, req.Resource.Parents = props, folder
	if req.Action == "readObject" {
		if req.Context == nil {
			req.Context = map[string]any{}
		}
		req.Context["listing"] = false // the file itself is asked for, not its entry in a list
	}
	return nil
}

// enough is an error if a policy whose scope takes in req looks at what the
// question doesn't say.
func (f *askedFile) enough(rs *rules.RuleSet, loader rules.Loader, req rules.Request) error {
	missing := map[string]string{}
	if f.size == nil {
		missing["size"] = "-size"
	}
	if f.ctype == nil {
		missing["contentType"] = "-type"
	}
	scopes := cedar.NewPolicySet()
	looks := map[string][]string{}
	for id, p := range rs.Policies.All() {
		tree := (*ast.Policy)(p.AST())
		for _, name := range attrsOfResource(tree) {
			if missing[name] != "" {
				looks[string(id)] = append(looks[string(id)], missing[name])
			}
		}
		if len(looks[string(id)]) > 0 {
			scope := &ast.Policy{Effect: ast.EffectPermit, Principal: tree.Principal, Action: tree.Action, Resource: tree.Resource}
			scopes.Add(id, cedar.NewPolicyFromAST((*cedarast.Policy)(scope)))
		}
	}
	if len(looks) == 0 {
		return nil
	}
	only := *rs
	only.Policies = scopes
	e := rules.New(&only)
	e.Loader = loader
	d, err := e.Evaluate(context.Background(), req)
	if err != nil {
		return err
	}
	var flags, names []string
	for _, r := range d.Reasons {
		flags = append(flags, looks[r]...)
		names = append(names, strconv.Quote(r))
	}
	if len(flags) == 0 {
		return nil
	}
	slices.Sort(flags)
	return fmt.Errorf("describe the file with %s: the answer depends on it, by %s", strings.Join(slices.Compact(flags), " and "), strings.Join(names, " and "))
}

// attrsOfResource names the attributes of the resource that p's conditions look at.
func attrsOfResource(p *ast.Policy) (names []string) {
	for _, c := range p.Conditions {
		ast.Inspect(ast.NewNode(c.Body), func(n ast.IsNode) bool {
			var on ast.StrOpNode
			switch n := n.(type) {
			case ast.NodeTypeAccess:
				on = n.StrOpNode
			case ast.NodeTypeHas:
				on = n.StrOpNode
			}
			if v, ok := on.Arg.(ast.NodeTypeVariable); ok && v.Name == "resource" {
				names = append(names, string(on.Value))
			}
			return true
		})
	}
	return names
}
