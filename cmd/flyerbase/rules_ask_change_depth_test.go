package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// A policy scoped to a parent group of the updated document needs -fields even
// when that group is five hops above the document: an update sends the document
// inline in the request (as the Data API does), so the engine reaches that
// group and applies the policy when -fields is given.
func TestAskChangeNeedsFieldsDeepResourceParent(t *testing.T) {
	const schema = `
entity Person;
entity Shelf in [Shelf];
entity Post in [Shelf];
type Asked = { now: datetime, updateMask?: Set<String> };
action get, update appliesTo { principal: Person, resource: Post, context: Asked };`

	root := askRulesPlainID()
	s4 := askRulesPlainID()
	s3 := askRulesPlainID()
	s2 := askRulesPlainID()
	s1 := askRulesPlainID()
	bob := askRulesRef{Type: "Person", ID: askRulesPlainID()}
	post := askRulesRef{Type: "Post", ID: askRulesPlainID(), Parents: []askRulesRef{{Type: "Shelf", ID: s1}}}
	refs := []askRulesRef{
		bob,
		{Type: "Shelf", ID: root},
		{Type: "Shelf", ID: s4, Parents: []askRulesRef{{Type: "Shelf", ID: root}}},
		{Type: "Shelf", ID: s3, Parents: []askRulesRef{{Type: "Shelf", ID: s4}}},
		{Type: "Shelf", ID: s2, Parents: []askRulesRef{{Type: "Shelf", ID: s3}}},
		{Type: "Shelf", ID: s1, Parents: []askRulesRef{{Type: "Shelf", ID: s2}}},
		post,
	}
	file := askRulesFile(t, refs)

	t.Run("forbid", func(t *testing.T) {
		allowID := askRulesWord("allow-")
		forbidID := askRulesWord("forbid-")
		policies := fmt.Sprintf(`
@id(%q) permit (principal, action == Action::"update", resource);
@id(%q) forbid (principal, action == Action::"update", resource in Shelf::%q)
when { context has updateMask && context.updateMask.contains("owner") };
`, allowID, forbidID, root)
		dir := askRulesDir(t, schema, map[string]string{askRulesWord("p"): policies})
		all := []string{allowID, forbidID}

		// Confirm the Data API's update request applies forbidID at this depth.
		dOwner, err := askChangeServer(t, dir, refs, bob, "update", post, []string{"owner"})
		if err != nil || dOwner.Allow || len(dOwner.Reasons) != 1 || dOwner.Reasons[0] != forbidID {
			t.Fatalf("engine on owner update: allow=%v reasons=%q err=%v, want deny by %q", dOwner.Allow, dOwner.Reasons, err, forbidID)
		}
		askChangeCheck(t, askChangeArgs(dir, file, askChangeFields([]string{"title"}), bob.arg(), "update", post.arg()), true, []string{allowID}, all)
		askChangeCheck(t, askChangeArgs(dir, file, askChangeFields([]string{"owner"}), bob.arg(), "update", post.arg()), false, []string{forbidID}, all)

		// Without -fields, the update must fail naming forbidID and -fields,
		// not answer yes by allowID.
		args := askChangeArgs(dir, file, nil, bob.arg(), "update", post.arg())
		askRulesRefused(t, args, forbidID, "-fields")
		var stdout, stderr bytes.Buffer
		if err := rulesCmd(append([]string{"ask"}, args...), &stdout, &stderr); err != nil && strings.Contains(stderr.String()+err.Error(), allowID) {
			t.Errorf("the error names %q, which doesn't look at the fields: %s%v", allowID, stderr.String(), err)
		}
		// Other actions are unaffected.
		askChangeCheck(t, askChangeArgs(dir, file, nil, bob.arg(), "get", post.arg()), false, nil, all)
	})

	t.Run("permit", func(t *testing.T) {
		permitID := askRulesWord("permit-")
		otherID := askRulesWord("other-")
		policies := fmt.Sprintf(`
@id(%q) permit (principal, action == Action::"update", resource is Post in Shelf::%q)
when { context has updateMask && context.updateMask.contains("title") };
@id(%q) permit (principal, action == Action::"get", resource);
`, permitID, root, otherID)
		dir := askRulesDir(t, schema, map[string]string{askRulesWord("p"): policies})
		all := []string{permitID, otherID}

		dTitle, err := askChangeServer(t, dir, refs, bob, "update", post, []string{"title"})
		if err != nil || !dTitle.Allow || len(dTitle.Reasons) != 1 || dTitle.Reasons[0] != permitID {
			t.Fatalf("engine on title update: allow=%v reasons=%q err=%v, want allow by %q", dTitle.Allow, dTitle.Reasons, err, permitID)
		}
		askChangeCheck(t, askChangeArgs(dir, file, askChangeFields([]string{"title"}), bob.arg(), "update", post.arg()), true, []string{permitID}, all)
		askChangeCheck(t, askChangeArgs(dir, file, askChangeFields([]string{"owner"}), bob.arg(), "update", post.arg()), false, nil, all)

		args := askChangeArgs(dir, file, nil, bob.arg(), "update", post.arg())
		askRulesRefused(t, args, permitID, "-fields")
		var stdout, stderr bytes.Buffer
		if err := rulesCmd(append([]string{"ask"}, args...), &stdout, &stderr); err != nil && strings.Contains(stderr.String()+err.Error(), otherID) {
			t.Errorf("the error names %q, which doesn't look at the fields: %s%v", otherID, stderr.String(), err)
		}
	})
}
