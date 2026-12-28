package deskcli

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// devices lists where a person's own agents are signed in, as that person, and ends one
// of those sign-ins, or all of a client's. It shows which first, and asks. With -limit, it
// sets how much one agent may take a day instead.
func (d *deskCLI) devices(args []string) error {
	set, cfgFlag := d.flags("devices")
	remove := set.String("remove", "", "the id of the sign-in to end")
	client := set.String("remove-client", "", "the client whose sign-ins to end, all of them")
	limit := set.String("limit", "", "how many tokens a client's agent may take in 24 hours, such as claude-code=2000000 or claude-code=2M, or claude-code=none")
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
	in := desk.DevicesIn{Remove: *remove, RemoveClient: *client}
	removes := in != desk.DevicesIn{}
	if *limit != "" {
		if removes {
			return errors.New("-limit goes without -remove and -remove-client")
		}
		var err error
		if in.LimitClient, in.Limit, err = limitOf(*limit); err != nil {
			return err
		}
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	token, _, err := d.ownToken("devices", *tokenFile, *yes || !removes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	first := in
	if removes {
		first = desk.DevicesIn{} // it shows them, and asks
	}
	var out desk.DevicesOut
	if err := d.callAs(ctx, endpoint, token, desk.ToolDevices, first, &out); err != nil {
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
	case in.Limit > 0:
		_, _ = fmt.Fprintf(&say, "%s gets no new work once it has taken %s tokens in 24 hours. What it has then, it may finish.\n", printable(in.LimitClient, false), count(in.Limit))
	case *limit != "":
		_, _ = fmt.Fprintf(&say, "%s has no limit any more.\n", printable(in.LimitClient, false))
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
	if u := v.Usage; u != nil && (u.Took > 0 || u.Untold > 0 || u.Limit > 0) {
		say := count(u.Took) + " tokens"
		if u.Limit > 0 {
			say = count(u.Took) + " of its " + count(u.Limit) + " tokens"
		}
		if v.Shares {
			say += " by all your " + printable(v.Client, false)
		}
		if u.Untold > 0 {
			say += fmt.Sprintf(", and %d of its pieces of work didn't say", u.Untold)
		}
		if u.Limit > 0 && u.Took >= u.Limit {
			say += ": it gets no new work"
			if !u.MoreAt.IsZero() {
				say += " until " + u.MoreAt.Local().Format("2006-01-02 15:04")
			}
		}
		line("    in the last 24 hours %s", say)
	}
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

// limitOf reads -limit: a client, and the tokens that it may take, or 0 for none.
func limitOf(s string) (client string, tokens int64, err error) {
	client, most, ok := strings.Cut(s, "=")
	if !ok || client == "" {
		return "", 0, fmt.Errorf("-limit %s: want a client and its tokens, such as claude-code=2M, or claude-code=none", printable(s, false))
	}
	if most == "none" {
		return client, 0, nil
	}
	digits, times := strings.ReplaceAll(most, ",", ""), 1.0
	for unit, n := range map[string]float64{"k": 1e3, "m": 1e6} {
		if short, ok := strings.CutSuffix(strings.ToLower(digits), unit); ok {
			digits, times = short, n
			break
		}
	}
	n, err := strconv.ParseFloat(digits, 64)
	if err != nil || !(n*times >= 1 && n*times <= desk.MaxAttemptTokens) {
		return "", 0, fmt.Errorf("-limit %s: want 1 to %s tokens, such as 2000000 or 2M, or none", printable(s, false), count(desk.MaxAttemptTokens))
	}
	return client, int64(math.Round(n * times)), nil
}
