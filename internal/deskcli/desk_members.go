package deskcli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// members says who works on a problem, adds and removes people or makes them owners, as
// one of the problem's owners whose token it takes. It shows what changes and asks first.
func (d *deskCLI) members(args []string) error {
	set, cfgFlag := d.flags("members")
	problem := set.String("problem", "", "the problem")
	add := set.String("add", "", "ids of people to add, with commas between them")
	remove := set.String("remove", "", "ids of people to remove, with commas between them")
	addOwners := set.String("add-owner", "", "ids of people to make owners of the problem too, with commas between them")
	removeOwners := set.String("remove-owner", "", "ids of owners to make members only, with commas between them")
	addProduct := set.String("add-product-owner", "", "ids of people to make product owners, who add items to the problem, with commas between them")
	removeProduct := set.String("remove-product-owner", "", "ids of product owners to make members only, with commas between them")
	yes := set.Bool("yes", false, "go ahead without asking")
	tokenFile := set.String("token-file", "", "your own Flyerbase token, - for stdin")
	deskURL := set.String("desk", "", "the desk (default: the one your agent signed in to)")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *problem == "" {
		return errors.New("-problem is required")
	}
	in := desk.MembersIn{Problem: *problem, Add: idsIn(*add), Remove: idsIn(*remove), AddOwners: idsIn(*addOwners), RemoveOwners: idsIn(*removeOwners),
		AddProductOwners: idsIn(*addProduct), RemoveProductOwners: idsIn(*removeProduct)}
	changes := len(in.Add)+len(in.Remove)+len(in.AddOwners)+len(in.RemoveOwners)+len(in.AddProductOwners)+len(in.RemoveProductOwners) > 0
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	token, person, err := d.ownToken("members", *tokenFile, *yes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	name := printable(*problem, false)
	if changes && !*yes {
		_, _ = fmt.Fprintf(d.stderr, "Change who works on problem %s, as %s:\n", name, printable(person, false))
		for _, id := range in.Add {
			_, _ = fmt.Fprintf(d.stderr, "  add %s, who then takes tasks, with their agents\n", printable(id, false))
		}
		for _, id := range in.Remove {
			_, _ = fmt.Fprintf(d.stderr, "  remove %s, who gets no more work and loses what they have\n", printable(id, false))
		}
		for _, id := range in.AddOwners {
			_, _ = fmt.Fprintf(d.stderr, "  make %s an owner too, who then does all that you may, such as approving releases\n", printable(id, false))
		}
		for _, id := range in.RemoveOwners {
			_, _ = fmt.Fprintf(d.stderr, "  make %s a member only\n", printable(id, false))
		}
		for _, id := range in.AddProductOwners {
			_, _ = fmt.Fprintf(d.stderr, "  make %s a product owner, who then takes tasks and adds items\n", printable(id, false))
		}
		for _, id := range in.RemoveProductOwners {
			_, _ = fmt.Fprintf(d.stderr, "  %s adds no more items, and stays a member\n", printable(id, false))
		}
		ok, err := d.ask("Do it? [y/N] ")
		if err != nil {
			return err
		}
		if !ok {
			_, err := fmt.Fprintln(d.stdout, "Changed nothing.")
			return err
		}
	}

	var out desk.Membership
	if err := d.callAs(ctx, endpoint, token, desk.ToolMembers, in, &out); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(out)
	}
	var say strings.Builder
	line := func(f string, ids []string) {
		if len(ids) > 0 {
			_, _ = fmt.Fprintf(&say, f+"\n", printable(listed(ids), false))
		}
	}
	line("Added %s.", out.Added)
	line("Removed %s.", out.Removed)
	line("Made owners: %s.", out.AddedOwners)
	line("Made members only: %s.", out.RemovedOwners)
	line("Made product owners: %s.", out.AddedProductOwners)
	line("No product owners any more: %s.", out.RemovedProductOwners)
	line("They had to stop on %s.", out.Stopped)
	if say.Len() == 0 && changes {
		say.WriteString("Nothing to change.\n")
	}
	if len(out.Members) == 0 {
		_, _ = fmt.Fprintf(&say, "Problem %s has no members: only its owner and its house agents work on it.\n", name)
	}
	line("Members of problem "+strings.ReplaceAll(name, "%", "%%")+": %s.", out.Members)
	line("Its owners besides whoever opened it: %s.", out.Owners)
	line("Its product owners: %s.", out.ProductOwners)
	_, err = fmt.Fprint(d.stdout, say.String())
	return err
}

// idsIn are the ids in a list with commas between them, each once.
func idsIn(list string) []string {
	var out []string
	for _, id := range strings.Split(list, ",") {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}
