package job

import (
	"fmt"
	"html"
	"regexp"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// The release request is a pull request from <branch>-release into the main
// branch. It has a box for each change: whoever takes a tick off gets a release
// without that one. So its text is where the choice is kept, and what a person
// wrote elsewhere in it is lost.

// item is a change as the release request shows it.
type item struct {
	entry
	desk.Change
	// off says that a person took its tick off, and waits are the changes without
	// a tick that it doesn't merge without.
	off   bool
	waits []string
	// unread says that another agent is to read it, and none has yet.
	unread bool
}

// goes says whether the release takes the change.
func (i item) goes() bool { return !i.off && len(i.waits) == 0 }

// objected says whether an agent that read the change objects to it.
func (i item) objected() bool {
	return slices.ContainsFunc(i.Readings, func(r desk.Reading) bool { return r.Objects })
}

// standing is how far the tests of a release request are.
type standing struct {
	// ready says that the CI passed on exactly what it brings.
	ready bool
	// url is the CI's run on that, if there is one, and broke what failed in it.
	url   string
	broke []string
	// anew are the changes that come off the branch, which is being built anew
	// without them.
	anew []string
}

// tick finds the box of a change in a release request's text. GitHub ends lines in
// \r\n once a person has edited it.
var tick = regexp.MustCompile(`(?m)^- \[([ xX])\] .*<!-- change:([A-Za-z0-9._-]+) -->\s*$`)

// boxes are the hand-ins that a text has a box for, and whether it is ticked.
func boxes(text string) map[string]bool {
	on := map[string]bool{}
	for _, m := range tick.FindAllStringSubmatch(text, -1) {
		on[m[2]] = m[1] != " "
	}
	return on
}

// unticked are the hand-ins whose tick someone took off in a text.
func unticked(text string) map[string]bool {
	off := map[string]bool{}
	for id, on := range boxes(text) {
		if !on {
			off[id] = true
		}
	}
	return off
}

// choose says which of a line's changes a release takes, when these ticks are off.
// read says that the desk has another agent read each change.
func choose(l line, off map[string]bool, about map[string]desk.Change, read bool) []item {
	var items []item
	out := map[string]string{} // the tasks that don't go, with their titles
	for i, e := range l.on {
		it := item{entry: e, Change: about[e.handin], off: off[e.handin]}
		it.unread = read && len(it.Readings) == 0
		for _, t := range l.needs[i] {
			if title, ok := out[t]; ok {
				it.waits = append(it.waits, title)
			}
		}
		if !it.goes() {
			out[e.task] = e.titled()
		}
		items = append(items, it)
	}
	return items
}

// title is what the release request is called, and the commit that it becomes if
// someone squashes it. It says too when nobody should merge it yet, since GitHub may not
// let the job make a draft of it.
func title(branch string, items []item, ready bool) string {
	var goes []item
	for _, it := range items {
		if it.goes() {
			goes = append(goes, it)
		}
	}
	name := fmt.Sprintf("Release %d changes from %s", len(goes), branch)
	switch len(goes) {
	case 0:
		name = "Release from " + branch
	case 1:
		name = "Release: " + goes[0].titled()
	}
	if !ready {
		name = "Not ready: " + name
	}
	return name
}

// maxText is the most characters that GitHub takes in a pull request's text.
const maxText = 65_536

// text is what the release request says. page is the release page of the problem's
// desk, or empty.
func (b builder) text(items []item, st standing, page string) string {
	for room := 60_000; ; room -= 10_000 {
		if text := b.write(items, st, page, room); len(text) <= maxText || room < 0 {
			return text
		}
	}
}

// write writes the release request's text. What has to be in it is, and what the
// release page has as well only while there is room for so many characters.
func (b builder) write(items []item, st standing, page string, room int) string {
	var m strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&m, format+"\n\n", args...) }
	n, goes := len(items), 0
	var objected, touches []string
	for _, it := range items {
		if !it.goes() {
			continue
		}
		goes++
		if it.objected() {
			objected = append(objected, it.titled())
		}
		if len(it.Touches) > 0 {
			touches = append(touches, it.titled())
		}
	}
	look := ""
	if st.url != "" {
		look = " ([look](" + st.url + "))"
	}
	switch {
	case len(st.anew) > 0:
		p("**Not ready.** `%s` is being built anew without %s, which no longer %s. This is a draft until that is through.", b.branch,
			list(quoted(st.anew)), plural(len(st.anew), "counts", "count"))
	case goes == 0:
		p("**Nothing is ticked**, so there is nothing to release.")
	case len(st.broke) > 0:
		p("**Not ready.** With exactly these ticks, this fails: %s%s. One of the ticked changes needs one that isn't. Tick that too, or take the tick off both.",
			list(plain(st.broke)), look)
	case !st.ready:
		p("**Not ready yet.** The tests are running on exactly what is ticked%s. This is a draft until they have passed.", look)
	default:
		// GitHub shows no run that a job started among a pull request's checks.
		p("**%s passed every check and %s on `%s`.** Merging this puts %s on `%s`. Nothing else does. The tests [passed](%s) on exactly this.",
			upper(changesWord(goes)), plural(goes, "is", "are"), b.branch, plural(goes, "it", "them"), b.main, st.url)
	}
	if len(objected) > 0 {
		p("**An agent that read %s objects to %s.** What it found is below. That doesn't stop a release: you decide.", plural(len(objected), "it", "them"),
			some(quoted(objected)))
	}
	if len(touches) > 0 {
		p("**Look at %s for yourself.** %s something where a mistake does the most harm. What and where is below.", some(quoted(touches)),
			plural(len(touches), "It changes", "Each changes"))
	}
	if page != "" {
		p("[See what %s](%s) on the release page: what each makes true, who made it and how it was checked.", plural(n, "it does", "they do"), page)
	}
	m.WriteString("### What it brings\n\n")
	for i, it := range items {
		box := "x"
		if it.off {
			box = " "
		}
		p("- [%s] **%s** (#%d) <!-- change:%s -->", box, md(it.titled()), it.pull, it.handin)
		in := func(format string, args ...any) { p("  "+format, args...) }
		// What comes after this needs room too.
		fits := func(text string) bool { return m.Len()+len(text)+600*(n-i) < room }
		if says := firstOf(it.Says, it.Objective); says != "" {
			in("%s", md(cut(says, min(500, 15_000/n))))
		}
		if d := it.Demo; d != nil && d.After != nil {
			if most := min(problems.MaxSays, 7_500/n); most >= 100 { // fewer characters don't make a sentence
				in("**Watch:** %s", md(cut(d.Watch, most)))
			}
			switch shows := beforeAfter(d, n <= 3); {
			case fits(shows):
				p("%s", shows)
			case page != "":
				in("It is too long to show here. The release page has it, before and after.")
			}
		} else if len(it.Tests) > 0 {
			var names []string
			for _, t := range it.Tests {
				names = append(names, t.Tests...)
			}
			if shows := fmt.Sprintf("  Shown by %s, which failed before this change and %s with it.", some(plain(names)), plural(len(names), "passes", "pass")); fits(shows) {
				p("%s", shows)
			}
		}
		if len(it.waits) > 0 && !it.off {
			in("_Waits, because it doesn't merge without %s._", list(quoted(it.waits)))
		}
		for j, t := range it.Touches {
			says := fmt.Sprintf("**It changes %s:** %s", md(t.Words), md(cut(t.Text(), min(500, 7_500/n))))
			if !fits(says) {
				var areas []string
				for _, t := range it.Touches[j:] {
					areas = append(areas, md(t.Words))
				}
				in("**It changes %s.**", list(areas))
				break
			}
			in("%s", says)
		}
		for j, d := range it.Drops {
			says := fmt.Sprintf("**%s of %s %s away with it:** %s", some(plain(d.Tests)), md(d.Path), plural(len(d.Tests), "goes", "go"),
				md(cut(d.Why, min(problems.MaxSays, 7_500/n))))
			if !fits(says) {
				which := ""
				if page != "" {
					which = " The release page says which, and why."
				}
				in("**%d %s of `%s` %s tests with it.**%s", len(it.Drops)-j, plural(len(it.Drops)-j, "file", "files"), b.main, plural(len(it.Drops)-j, "loses", "lose"), which)
				break
			}
			in("%s", says)
		}
		if g := it.Gap; g != nil && len(g.Fakes) > 0 {
			var names []string
			for _, f := range g.Fakes {
				if f.Name != "" {
					names = append(names, f.Name)
				}
			}
			known := ""
			if len(names) > 0 {
				known = " (" + strings.Join(plain(names), ", ") + ")"
			}
			in("Its tests are known to miss %d wrong %s%s, so look whether this is one like %s.", len(g.Fakes), plural(len(g.Fakes), "fix", "fixes"),
				known, plural(len(g.Fakes), "it", "them"))
		}
		if back := it.TakenBack; back != nil {
			says := fmt.Sprintf("**`%s` had this with others, and %s took them back", b.main, short(back.Commit))
			if back.Reason == "" {
				says += ".** That doesn't say why."
			} else {
				says += ":** " + md(cut(back.Reason, min(500, 10_000/n)))
			}
			if fits(says) {
				in("%s", says)
			}
		}
		for _, r := range it.Readings {
			if says := found(r, min(desk.MaxNoteText, 10_000/n)); fits(says) {
				in("%s", says)
			}
		}
		if none := "No other agent has read it yet."; it.unread && fits(none) {
			in("%s", none)
		}
	}
	m.WriteString("### Your part\n\n")
	p("1. Take the tick off a change that should wait for the next release. Don't merge right after that: this has the change until its title says “Not ready”. " +
		"It is ready again once the tests have passed without it, which takes as long as the CI does.\n" +
		"2. Merge it, in any way that GitHub offers. With **Rebase and merge** each change stays a commit of its own, which is easiest to take back. " +
		"If GitHub asks for an approval first, that has to come from someone else than who opened this, unless you may merge without one. " +
		"If GitHub says that workflows wait for an approval here, leave them. The tests that count are the ones linked above.")
	p("A job keeps this request up to date with `%s` and writes this text, so comments last and edits don't. Leave its branch alone too.", b.branch)
	return strings.TrimSpace(m.String()) + "\n"
}

// found says what an agent found that read a change, and what a second one makes of
// the tests that it brought, each in at most this many characters of its own. Its
// model says more here than its name.
func found(r desk.Reading, most int) string {
	who, says := "An agent ("+md(r.Model)+")", md(cut(r.Says, most))
	if r.WroteTests {
		who += ", which also wrote its tests,"
	}
	if !r.Objects {
		return who + " read it and has no objection: " + says
	}
	says = "**" + who + " read it and objects:** " + says + tried(r.Test, min(most, 300))
	if r.Test != nil && r.Test.Opinion != nil {
		if last := says[len(says)-1]; last != '.' && last != '!' && last != '?' {
			says += "." // what a test printed seldom ends in one
		}
		says += " " + agrees(*r.Test.Opinion, most)
	}
	return says
}

// tried says what the checker made of the tests that an agent brought with its
// objection, if it did, in at most this many characters of the tests' own.
func tried(t *desk.Brought, most int) string {
	switch {
	case t == nil:
		return ""
	case t.Result == desk.TestsShow:
		return " **The change fails the tests that it brought:** " + md(cut(t.Detail, most))
	case t.Result == desk.TestsShowNothing:
		return " The tests that it brought show nothing: " + md(cut(t.Detail, most))
	}
	return " The checker is yet to run the tests that it brought."
}

// agrees says whether a second agent agrees with the tests that came with an
// objection, and why, in at most this many characters of its own.
func agrees(o desk.Opinion, most int) string {
	who, says := "Another agent ("+md(o.Model)+")", md(cut(o.Says, most))
	if o.Maker {
		who += ", which made the change,"
	}
	if o.Agrees {
		return "**" + who + " agrees with these tests:** " + says
	}
	return who + " doesn't agree with these tests: " + says
}

// beforeAfter shows what a change's demo printed, in a list item, folded in unless open.
func beforeAfter(d *desk.Demo, open bool) string {
	attr := ""
	if open {
		attr = " open"
	}
	parts := []string{"<details" + attr + "><summary>Before and after</summary>"}
	for _, side := range []struct{ name, text string }{{"Before", d.Before.Text()}, {"After", d.After.Text()}} {
		if side.text != "" {
			parts = append(parts, side.name+":", "<pre>"+strings.ReplaceAll(html.EscapeString(side.text), "\n", "\n  ")+"</pre>")
		}
	}
	return "  " + strings.Join(append(parts, "</details>"), "\n\n  ")
}

func changesWord(n int) string {
	if n == 1 {
		return "one change"
	}
	return fmt.Sprintf("%d changes", n)
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func quoted(xs []string) []string {
	var out []string
	for _, x := range xs {
		out = append(out, "“"+md(x)+"”")
	}
	return out
}

func plain(xs []string) []string {
	var out []string
	for _, x := range xs {
		out = append(out, md(x))
	}
	return out
}

// special are the characters that mean something in Markdown.
var special = regexp.MustCompile("[\\\\`*_{}\\[\\]<>()#+!|~$&]")

// md has a text show as it is, on one line. GitHub makes a link of a name or a
// number after @ or #, and tells whoever has that name, unless a comment keeps them
// apart.
func md(s string) string {
	s = special.ReplaceAllString(strings.Join(strings.Fields(s), " "), `\$0`)
	return strings.NewReplacer("@", "@<!-- -->", `\#`, `\#<!-- -->`).Replace(s)
}
