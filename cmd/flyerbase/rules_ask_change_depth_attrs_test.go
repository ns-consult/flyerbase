package main

import (
	"fmt"
	"testing"
)

// Without -fields, an update whose matching policies do not look at
// context.updateMask is answered as before: the document is loaded through the
// loader, not sent inline, so an unreachable malformed entity four attribute
// hops away plays no part even when an unrelated policy elsewhere in the
// ruleset mentions context.updateMask.
func TestAskChangeUpdateWithoutFieldsDoesNotLoadDeeper(t *testing.T) {
	const schema = `
entity Person;
entity Post = { owner: Person, next?: Post };
entity Page = { owner: Person };
type Asked = { now: datetime, updateMask?: Set<String> };
action get, update appliesTo { principal: Person, resource: [Post, Page], context: Asked };`

	alice := askRulesRef{Type: "Person", ID: askRulesPlainID()}
	p4 := askRulesRef{Type: "Post", ID: askRulesPlainID(), Properties: map[string]any{"owner": 123}} // malformed, 4 hops away
	p3 := askRulesRef{Type: "Post", ID: askRulesPlainID(), Properties: map[string]any{"owner": alice.ID, "next": p4.ID}}
	p2 := askRulesRef{Type: "Post", ID: askRulesPlainID(), Properties: map[string]any{"owner": alice.ID, "next": p3.ID}}
	p1 := askRulesRef{Type: "Post", ID: askRulesPlainID(), Properties: map[string]any{"owner": alice.ID, "next": p2.ID}}
	p0 := askRulesRef{Type: "Post", ID: askRulesPlainID(), Properties: map[string]any{"owner": alice.ID, "next": p1.ID}}
	file := askRulesFile(t, []askRulesRef{alice, p0, p1, p2, p3, p4})

	for _, c := range []struct {
		name      string
		unrelated string
	}{
		{
			name:      "other resource type",
			unrelated: `permit (principal, action == Action::"update", resource is Page) when { context has updateMask && context.updateMask.contains("title") };`,
		},
		{
			name:      "other action",
			unrelated: `permit (principal, action == Action::"get", resource is Post) when { !(context has updateMask) };`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			allowID := askRulesWord("post-owner-")
			otherID := askRulesWord("other-")
			policies := fmt.Sprintf(`
@id(%q) permit (principal, action == Action::"update", resource is Post) when { resource.owner == principal };
@id(%q) %s
`, allowID, otherID, c.unrelated)
			dir := askRulesDir(t, schema, map[string]string{askRulesWord("p"): policies})
			askRulesCheck(t, dir, file, alice.arg(), "update", p0.arg(), true, []string{allowID}, []string{allowID, otherID})
		})
	}
}
