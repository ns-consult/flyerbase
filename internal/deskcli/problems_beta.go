package deskcli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/beta/job"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// beta takes the next steps for the branch that a problem's finished work collects
// on, and for its release: a pull request, or what the problem's owner approves.
func (d *deskCLI) beta(args []string) error {
	fs := flag.NewFlagSet("problems beta", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(d.stderr, problemsHelp("beta")) }
	config := fs.String("config", "", "where the agent's tokens are kept")
	guest := fs.String("guest", "", "read the desk at this URL as a guest")
	markdown := fs.String("markdown", "", "file to add what it did to")
	wait := fs.Duration("wait", 0, "how long to go on, at most")
	j := job.Job{API: cmpOr(d.getenv("GITHUB_API_URL"), "https://api.github.com"), Token: d.getenv("GITHUB_TOKEN"), Now: d.now, Settle: 30 * time.Second, Seen: &job.Answers{}}
	fs.StringVar(&j.Problem, "problem", "", "the problem")
	fs.StringVar(&j.Repository, "repository", d.getenv("GITHUB_REPOSITORY"), "the repository on GitHub, as owner/name")
	fs.StringVar(&j.Dir, "repo", ".", "a clone of the repository")
	fs.StringVar(&j.Remote, "remote", "origin", "what the clone calls GitHub")
	fs.StringVar(&j.Main, "main", "main", "the main branch")
	fs.StringVar(&j.CI, "ci", "ci.yml", "the workflow that tests the main branch and pull requests")
	fs.StringVar(&j.Candidates, "candidates", "", "the workflow that tests what this puts together")
	fs.StringVar(&j.Page, "page", "", "the problem's release page")
	fs.DurationVar(&j.Every, "every", 6*time.Hour, "how old the branch may get")
	fs.BoolVar(&j.Newest, "newest", false, "build the branch on the newest commit of the main branch now")
	fs.BoolVar(&j.Releases, "releases", false, "take what the problem's owner approves to the main branch")
	fs.BoolVar(&j.Dry, "dry-run", false, "push nothing and change nothing")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	switch {
	case j.Problem == "":
		return errors.New("-problem is required")
	case !repositoryRE.MatchString(j.Repository):
		return errors.New("-repository is required, as owner/name, where $GITHUB_REPOSITORY doesn't say it")
	case j.Token == "" && !j.Dry:
		return errors.New("$GITHUB_TOKEN is required, unless this is a -dry-run")
	case j.Every <= 0:
		return errors.New("-every has to be more than 0")
	case j.Newest && *wait != 0:
		return errors.New("-newest is for one step, so it goes without -wait")
	case *wait < 0:
		return errors.New("-wait can't be less than 0")
	}
	path, _, err := d.configPath(*config)
	if err != nil {
		return err
	}
	if j.Page == "" && *guest != "" {
		j.Page = strings.TrimSuffix(strings.TrimSuffix(*guest, "/"), "/mcp") + "/release/?problem=" + url.QueryEscape(j.Problem)
	}
	j.Changes = func(ctx context.Context) (desk.Changes, error) {
		var out desk.Changes
		return out, d.look(ctx, path, *guest, desk.ToolChanges, desk.ProblemIn{Problem: j.Problem}, &out)
	}
	j.Diff = func(ctx context.Context, handin string) (beta.Diff, error) {
		var out beta.Diff
		return out, d.look(ctx, path, *guest, desk.ToolDiff, desk.DiffIn{Handin: handin}, &out)
	}

	did := []string{"### Problem " + j.Problem}
	var said, before []string // in this run of the job, and in the one before
	j.Say = func(line string) {
		line = printable(line, false)
		if said = append(said, line); !slices.Contains(before, line) {
			_, _ = fmt.Fprintln(d.stdout, line)
			did = append(did, "- "+line)
		}
	}
	ctx, stop := d.interrupted()
	defer stop()
	err = d.goOn(ctx, *wait, func(ctx context.Context) (time.Duration, error) {
		before, said = said, nil
		return j.Run(ctx)
	}, j.Say)
	if *markdown != "" {
		if err != nil {
			did = append(did, "", "**It couldn't do everything:** "+printable(err.Error(), true))
		}
		err = errors.Join(err, appendFile(*markdown, strings.Join(did, "\n")+"\n"))
	}
	return err
}

// goOn calls run again and again, as long as that says after how long, but for no more
// than wait in all. It returns what went wrong in the last call, and says it of others.
func (d *deskCLI) goOn(ctx context.Context, wait time.Duration, run func(context.Context) (time.Duration, error), say func(string)) error {
	var again time.Duration
	failed := 0 // in a row
	for until := d.now().Add(wait); ; {
		once, cancel := context.WithTimeout(ctx, 20*time.Minute)
		next, err := run(once)
		cancel()
		if err == nil {
			again, failed = next, 0
		} else { // the desk may be away for a moment, when what this waits for goes on
			again, failed = max(again, next), failed+1
		}
		if again == 0 || failed > maxFailed || d.now().Add(again).After(until) || ctx.Err() != nil {
			return err
		}
		if err != nil {
			say("It couldn't do everything: " + err.Error())
		}
		if d.sleep(ctx, again) != nil {
			return err
		}
	}
}

// maxFailed is how many calls in a row may fail before goOn gives up.
const maxFailed = 10

var repositoryRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
