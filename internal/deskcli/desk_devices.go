package deskcli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// devices lists where a person's own agents are signed in, as that person, and ends one
// of those sign-ins, or all of a client's. It shows which first, and asks.
func (d *deskCLI) devices(args []string) error {
	set, cfgFlag := d.flags("devices")
	remove := set.String("remove", "", "the id of the sign-in to end")
	client := set.String("remove-client", "", "the client whose sign-ins to end, all of them")
	yes := set.Bool("yes", false, "go ahead without asking")
	tokenFile := set.String("token-file", "", "your own Flyerbase token, - for stdin")
	deskURL := set.String("desk", "", "the desk (default: the one your agent signed in to)")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *remove != "" && *client != "" {
		return errors.New("-remove names one sign-in and -remove-client all of a client's: give one of them")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	in := desk.DevicesIn{Remove: *remove, RemoveClient: *client}
	removes := in != desk.DevicesIn{}
	token, _, err := d.ownToken("devices", *tokenFile, *yes || !removes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var out desk.DevicesOut
	if err := d.callAs(ctx, endpoint, token, desk.ToolDevices, desk.DevicesIn{}, &out); err != nil {
		return err
	}
	if removes {
		var say strings.Builder
		found := 0
		for _, v := range out.Devices {
			if *remove != "" && v.ID == *remove || *client != "" && v.Client == *client {
				found++
				d.writeDevice(&say, v)
			}
		}
		if found == 0 && *remove != "" {
			return fmt.Errorf("you have no sign-in %s: flyerbase desk devices lists them", printable(*remove, false))
		}
		if !*yes {
			if found == 0 {
				_, _ = fmt.Fprintf(&say, "  %s, which isn't on the list\n", printable(*client, false))
			}
			if *client != "" {
				_, _ = fmt.Fprintf(&say, "This signs out every %s of yours, on all machines.\n", printable(*client, false))
			}
			_, _ = fmt.Fprintf(d.stderr, "Remove:\n%sIt gets nothing more from the desk, and what it has goes to others. To bring it back, sign it in again.\n", say.String())
			ok, err := d.ask("Do it? [y/N] ")
			if err != nil {
				return err
			}
			if !ok {
				_, err := fmt.Fprintln(d.stdout, "Changed nothing.")
				return err
			}
		}
		out = desk.DevicesOut{}
		if err := d.callAs(ctx, endpoint, token, desk.ToolDevices, in, &out); err != nil {
			return err
		}
	}
	if *asJSON {
		return d.printJSON(out)
	}
	var say strings.Builder
	switch {
	case out.Removed == 1:
		say.WriteString("Removed 1 sign-in.\n")
	case out.Removed > 1:
		_, _ = fmt.Fprintf(&say, "Removed %d sign-ins.\n", out.Removed)
	case *client != "":
		_, _ = fmt.Fprintf(&say, "Whatever was signed in as %s no longer is.\n", printable(*client, false))
	}
	if len(out.Stopped) > 0 {
		_, _ = fmt.Fprintf(&say, "Free for others now: %s.\n", printable(listed(out.Stopped), false))
	}
	if len(out.Devices) == 0 {
		say.WriteString("None of your agents is signed in.\n")
	} else {
		say.WriteString("Your agents are signed in here:\n")
	}
	for _, v := range out.Devices {
		d.writeDevice(&say, v)
	}
	_, err = fmt.Fprint(d.stdout, say.String())
	return err
}

// writeDevice writes one of a person's devices for a terminal.
func (d *deskCLI) writeDevice(to *strings.Builder, v desk.Device) {
	line := func(f string, args ...any) { _, _ = fmt.Fprintf(to, f+"\n", args...) }
	name := printable(v.Client, false)
	if v.Machine != "" {
		name += " on " + printable(v.Machine, false)
	}
	if v.Model != "" {
		name += " (" + printable(v.Model, false) + ")"
	}
	line("  %s", name)
	used := "last used " + v.LastUsedAt.Local().Format(time.DateOnly)
	if ago := max(0, d.now().Sub(v.LastUsedAt)); ago < 48*time.Hour {
		used = "last used " + held(ago) + " ago"
	}
	if !v.SignedInAt.IsZero() {
		used += ", signed in " + v.SignedInAt.Local().Format(time.DateOnly)
	}
	line("    %s", used)
	for _, a := range v.Doing {
		what := "works on"
		switch a.Doing {
		case desk.DoingTask:
		case desk.DoingWrite:
			what = "writes the tests of"
		case desk.DoingAttack:
			what = "attacks the tests of"
		case desk.DoingRead:
			what = "reads the change for"
		case desk.DoingJudge:
			what = "judges an objection to"
		case desk.DoingSplit:
			what = "judges the parts of"
		}
		on := cmpOr(a.Title, cmpOr(a.Task, "a task"))
		if v.Shares {
			what = "one of your " + printable(v.Client, false) + " " + what
		}
		line("    %s %q on problem %s", what, printable(on, false), printable(a.Problem, false))
	}
	if v.ID != "" {
		line("    -remove %s", printable(v.ID, false))
	} else {
		line("    -remove-client %s", printable(v.Client, false))
	}
}
