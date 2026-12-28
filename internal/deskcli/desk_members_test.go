package deskcli

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// membersTool gives a stand-in desk server desk_members, on a problem that bob
// is a member of and works on.
func (w *deskWorld) membersTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolMembers}, func(_ context.Context, req *mcp.CallToolRequest, in desk.MembersIn) (*mcp.CallToolResult, desk.Membership, error) {
		w.record(req, desk.ToolMembers, in)
		out := desk.Membership{Problem: in.Problem, Members: []string{}}
		if in.Problem == "empty" {
			return nil, out, nil
		}
		if slices.Contains(in.Remove, "bob") {
			out.Removed, out.Stopped = []string{"bob"}, []string{"t1\x1b", "t2"}
		} else {
			out.Members = append(out.Members, "bob")
		}
		for _, id := range in.Add {
			if id != "bob" {
				out.Members, out.Added = append(out.Members, id), append(out.Added, id)
			}
		}
		for _, id := range in.AddOwners {
			out.Owners, out.AddedOwners = append(out.Owners, id), append(out.AddedOwners, id)
		}
		out.RemovedOwners = in.RemoveOwners
		out.ProductOwners, out.AddedProductOwners, out.RemovedProductOwners = in.AddProductOwners, in.AddProductOwners, in.RemoveProductOwners
		return nil, out, nil
	})
}

// The owner sees who works on a problem without a question, and is asked before
// that changes.
func TestDeskMembers(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("olivia")))
	w.sent()
	for _, c := range []struct {
		name  string
		args  []string
		shows string
		out   string
		in    desk.MembersIn
	}{
		{"who they are", nil, "", "Members of problem pilot: bob.\n", desk.MembersIn{Problem: "pilot"}},
		{"nobody", []string{"-problem", "empty"}, "", "Problem empty has no members: only its owner and its house agents work on it.\n", desk.MembersIn{Problem: "empty"}},
		{"two more", []string{"-add", "carol, dave,,carol"},
			"  add carol, who then takes tasks, with their agents\n  add dave, who then takes tasks, with their agents\n",
			"Added carol and dave.\nMembers of problem pilot: bob, carol and dave.\n", desk.MembersIn{Problem: "pilot", Add: []string{"carol", "dave"}}},
		{"one who is there", []string{"-add", "bob"}, "  add bob, who then takes tasks, with their agents\n",
			"Nothing to change.\nMembers of problem pilot: bob.\n", desk.MembersIn{Problem: "pilot", Add: []string{"bob"}}},
		{"an owner more", []string{"-add-owner", "bob"}, "  make bob an owner too, who then does all that you may, such as approving releases\n",
			"Made owners: bob.\nMembers of problem pilot: bob.\nIts owners besides whoever opened it: bob.\n", desk.MembersIn{Problem: "pilot", AddOwners: []string{"bob"}}},
		{"and one less", []string{"-remove-owner", "bob"}, "  make bob a member only\n",
			"Made members only: bob.\nMembers of problem pilot: bob.\n", desk.MembersIn{Problem: "pilot", RemoveOwners: []string{"bob"}}},
		{"a product owner", []string{"-add-product-owner", "bob"}, "  make bob a product owner, who then takes tasks and adds items\n",
			"Made product owners: bob.\nMembers of problem pilot: bob.\nIts product owners: bob.\n", desk.MembersIn{Problem: "pilot", AddProductOwners: []string{"bob"}}},
		{"and none", []string{"-remove-product-owner", "bob"}, "  bob adds no more items, and stays a member\n",
			"No product owners any more: bob.\nMembers of problem pilot: bob.\n", desk.MembersIn{Problem: "pilot", RemoveProductOwners: []string{"bob"}}},
		{"one out", []string{"-remove", "bob"}, "  remove bob, who gets no more work and loses what they have\n",
			"Removed bob.\nThey had to stop on t1\uFFFD and t2.\nProblem pilot has no members: only its owner and its house agents work on it.\n", desk.MembersIn{Problem: "pilot", Remove: []string{"bob"}}},
	} {
		args, does := append([]string{"members", "-problem", "pilot"}, c.args...), []deskCall{{desk.ToolMembers, "olivia", c.in}}
		shows := ""
		if c.shows != "" {
			shows = "Change who works on problem pilot, as olivia:\n" + c.shows + "Do it? [y/N] "
			if out, shown, err := w.runIn("n\n", args...); err != nil || out != "Changed nothing.\n" || shown != shows || len(w.sent()) != 0 {
				t.Fatalf("%s, and no: %v, %q, and it showed\n%s", c.name, err, out, shown)
			}
		}
		for answer, more := range map[string][]string{"y\n": nil, "": {"-yes"}} {
			if more != nil {
				shows = ""
			} else if c.shows != "" {
				shows = "Change who works on problem pilot, as olivia:\n" + c.shows + "Do it? [y/N] "
			}
			out, shown, err := w.runIn(answer, append(slices.Clone(args), more...)...)
			if err != nil || out != c.out || shown != shows {
				t.Fatalf("%s, %q %v: %v, %q, and it showed\n%s", c.name, answer, more, err, out, shown)
			}
			if got := w.sent(); !reflect.DeepEqual(got, does) {
				t.Fatalf("%s: the desk got %+v", c.name, got)
			}
		}
	}
	var got desk.Membership
	if out, _, err := w.run("members", "-problem", "pilot", "-json"); err != nil || json.Unmarshal([]byte(out), &got) != nil ||
		!reflect.DeepEqual(got, desk.Membership{Problem: "pilot", Members: []string{"bob"}}) {
		t.Errorf("-json gave %q, %v", out, err)
	}
	if _, _, err := w.run("members"); err == nil || err.Error() != "-problem is required" {
		t.Errorf("no problem named: %v", err)
	}
}
