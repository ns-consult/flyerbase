package main

import (
	"fmt"
	"testing"
)

// To see whether a rule needs the fields of an update, the groups of the document are
// followed one step further than the answer does. Something broken that only this step comes
// to doesn't matter to the answer, so that is what it was before.
func TestAskChangeUpdateWithABrokenGroupFurtherUp(t *testing.T) {
	const schema = `
entity Person;
entity Shelf in [Shelf];
entity Post in [Shelf];
type Asked = { now: datetime, updateMask?: Set<String> };
action get, update appliesTo { principal: Person, resource: Post, context: Asked };`
	bob := askRulesRef{Type: "Person", ID: askRulesPlainID()}
	above := askRulesRef{Type: "Cupboard", ID: askRulesPlainID()} // which the schema doesn't have
	refs := []askRulesRef{bob, above}
	for range 3 {
		above = askRulesRef{Type: "Shelf", ID: askRulesPlainID(), Parents: []askRulesRef{{Type: above.Type, ID: above.ID}}}
		refs = append(refs, above)
	}
	post := askRulesRef{Type: "Post", ID: askRulesPlainID(), Parents: []askRulesRef{{Type: above.Type, ID: above.ID}}}
	file := askRulesFile(t, append(refs, post))
	allowID, otherID := askRulesWord("allow-"), askRulesWord("other-")
	dir := askRulesDir(t, schema, map[string]string{askRulesWord("p"): fmt.Sprintf(`
@id(%q) permit (principal, action == Action::"update", resource in Shelf::%q);
@id(%q) forbid (principal, action == Action::"get", resource) when { context has updateMask };
`, allowID, above.ID, otherID)})
	askRulesCheck(t, dir, file, bob.arg(), "update", post.arg(), true, []string{allowID}, []string{allowID, otherID})
}

// Which rules need the fields is a matter of groups alone. So a rule for a group five steps
// above the document is found, whatever is wrong with what the document's fields point to.
func TestAskChangeNeedsFieldsPastSomethingBroken(t *testing.T) {
	const schema = `
entity Person;
entity Shelf in [Shelf];
entity Post in [Shelf] = { next?: Post, size?: Long };
type Asked = { now: datetime, updateMask?: Set<String> };
action get, update appliesTo { principal: Person, resource: Post, context: Asked };`
	bob := askRulesRef{Type: "Person", ID: askRulesPlainID()}
	root := askRulesRef{Type: "Shelf", ID: askRulesPlainID()}
	refs := []askRulesRef{bob, root}
	above := root
	for range 4 {
		above = askRulesRef{Type: "Shelf", ID: askRulesPlainID(), Parents: []askRulesRef{{Type: "Shelf", ID: above.ID}}}
		refs = append(refs, above)
	}
	next := askRulesRef{Type: "Post", ID: askRulesPlainID(), Properties: map[string]any{"size": "large"}} // which isn't a number
	refs = append(refs, next)
	for range 4 {
		next = askRulesRef{Type: "Post", ID: askRulesPlainID(), Properties: map[string]any{"next": next.ID}}
		refs = append(refs, next)
	}
	post := &refs[len(refs)-1] // four steps from the broken one
	post.Parents = []askRulesRef{{Type: "Shelf", ID: above.ID}}
	allowID, forbidID := askRulesWord("allow-"), askRulesWord("forbid-")
	dir := askRulesDir(t, schema, map[string]string{askRulesWord("p"): fmt.Sprintf(`
@id(%q) permit (principal, action == Action::"update", resource);
@id(%q) forbid (principal, action == Action::"update", resource in Shelf::%q) when { context has updateMask && context.updateMask.contains("size") };
`, allowID, forbidID, root.ID)})
	askRulesRefused(t, askChangeArgs(dir, askRulesFile(t, refs), nil, bob.arg(), "update", post.arg()), forbidID, "-fields")
}
