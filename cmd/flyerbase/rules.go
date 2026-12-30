package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	storagerules "github.com/ns-consult/flyerbase/internal/rules/storage"
)

const rulesUsage = `usage: flyerbase rules import [-out DIR] [-min-coverage N] firestore.rules|storage.rules
       flyerbase rules check DIR
       flyerbase rules ask -entities FILE [-fields PATHS | -document JSON] DIR WHO ACTION WHAT
       flyerbase rules ask -entities FILE [-size BYTES] [-type TYPE] [-owner-folders FOLDERS] DIR WHO ACTION StorageObject::PATH
       flyerbase rules test -entities FILE [-coverage] [-min-coverage N] [-owner-folders FOLDERS] DIR QUESTIONS
       flyerbase rules record -cases FILE -out FILE [-emulator HOST:PORT] firestore.rules
       flyerbase rules replay -cases FILE -firestore FILE [-strict] [-json] DIR
       flyerbase rules compare -entities FILE [-json] [-fail-on-yes] OLD NEW
       flyerbase rules watch [-env ENV] [-project P] [-nats URL] [-no] [-who WHO] [-action A] [-on WHAT] [-limit N] [-for DUR] [-json]

import translates Firestore Security Rules, or a file with only Storage
rules, into a ruleset: schema.cedarschema, policies.cedar and paths.json
(docs/rules-firestore.md). It checks the ruleset as flyerbase-rules would
load it and prints a report of what did not translate, by line. Anything
that does not translate becomes false, so the ruleset is never wider than
the rules file.

check validates a ruleset directory against its schema, as flyerbase-rules
does at load time.

ask answers yes or no to whether the ruleset in DIR lets WHO do ACTION to
WHAT, and names the policies that decide it, as in
  flyerbase rules ask -entities data.json rules/ User::bob get Post::shared
FILE has the people and documents: a JSON array of {"type", "id",
"properties", "parents"}.
  flyerbase rules ask -entities data.json -fields title,meta.rank rules/ User::bob update Post::shared
asks about an update of just these fields, written as in the Data API's
updateMask. If a policy looks at them, an update can't be asked about without.
  flyerbase rules ask -entities data.json -document '{"owner": "bob"}' rules/ User::bob create Post::new
asks about a new document with these fields, which needn't be in FILE.
  flyerbase rules ask -entities data.json -size 2048 -type image/png rules/ User::bob writeObject StorageObject::users/bob/a.png
asks about a file with this size and type, as the Storage API does. FILE needn't
have the file or its folders. In the folders of -owner-folders (users) the second
part of the path is the owner's uid.

test asks all questions of the file QUESTIONS, prints those that don't come
out as expected and a count, and exits with 1 if there are any. A question is
a line with the expected answer, WHO, ACTION and WHAT:
  yes User::bob   get Post::shared
  no  User::carol get "Post::summer party"   # not a reader
After update and create a question can end with the change, as ask takes it in
-fields and -document:
  yes User::bob update Post::shared with title,meta.rank
  no  User::bob create Post::mine with {"owner": "alice"}
A question about a file ends with its size and type:
  yes User::bob writeObject StorageObject::users/bob/a.png with 2048 image/png
With -coverage it also names the policies that decided none of the answers that
came out as expected. With -min-coverage N it exits with 1 as well if less than N
percent of the policies decided one.

replay asks imported rules what Firestore was asked, and names each case where
the two don't agree: "now yes" where only these rules say yes, "now no" where
only Firestore did. The file of -cases has a request on each line, and that of
-firestore what Firestore said:
  {"id": "bob-edits", "auth": {"uid": "bob"}, "documents": {"posts/p1": {"owner": "alice"}},
   "writes": [{"update": "posts/p1", "data": {"title": "Hi"}}]}    (on one line)
  {"id": "bob-edits", "allowed": false, "at": "2026-12-28T15:00:00Z"}
With -strict it exits with 1 unless each case agrees, or differs and has a text
"known" that says why. No claim and no document's value is printed
(docs/rules-firestore.md).

record writes such a file of answers. It asks Firestore's emulator on this machine,
at -emulator or else FIRESTORE_EMULATOR_HOST, about each case of -cases under the
rules in firestore.rules, in a project of its own there. What is neither a yes nor
a no of the rules, such as an update of a document that isn't there, is an "error".

compare asks the rulesets in the directories OLD and NEW about everybody and every
document in FILE, and prints what somebody may do now or may not do any more:
  now yes: User::bob get Post::news   # "public-read" allows it
  now no: User::carol delete "Post::summer party"   # no policy allows it
  2 of 120 answers differ
It also names the actions and questions that only one of them knows. With -json it
prints one JSON object. With -fail-on-yes it exits with 1 if anybody may do
something new.

watch follows live policy decisions over NATS from now on, printing one line per
matching decision with time, yes or no, subject, action, resource, deciding
policies and any errors.`

var errCoverage = errors.New("coverage below -min-coverage")

func rulesCmd(args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "ask" {
		return rulesAsk(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "test" {
		return rulesTest(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "record" {
		return rulesRecord(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "replay" {
		return rulesReplay(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "compare" {
		return rulesCompare(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "watch" {
		return rulesWatch(args[1:], stdout, stderr)
	}
	if len(args) == 0 || (args[0] != "import" && args[0] != "check") {
		_, _ = fmt.Fprintln(stderr, rulesUsage)
		return errors.New("unknown command")
	}
	fs := flag.NewFlagSet("rules "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, rulesUsage) }
	out := fs.String("out", "rules", "directory to write the ruleset to")
	minCov := fs.Float64("min-coverage", 0, "fail when fewer than this percent of allow statements translate fully")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	noWorkloads := fs.Bool("no-workloads", false, "do not let Flyerbase workloads bypass the rules (Firebase server SDKs do)")
	noAgents := fs.Bool("no-delegated-agents", false, "do not give agents acting for a user that user's access")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("want one argument")
	}
	if args[0] == "check" {
		rs, err := rules.LoadDir(fs.Arg(0))
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "%s: valid, revision %s\n", fs.Arg(0), rs.Revision)
		return nil
	}

	src, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}
	opts := firestore.DefaultOptions()
	opts.Source = filepath.Base(fs.Arg(0))
	opts.Workloads = !*noWorkloads
	opts.DelegatedAgents = !*noAgents
	parsed, err := storagerules.Parse(string(src))
	if err != nil {
		return err
	}
	var report *firestore.Report
	var entities string
	if storagerules.StorageOnly(parsed) {
		sres, err := storagerules.TranslateFile(parsed, storagerules.Options{Source: opts.Source, Workloads: opts.Workloads})
		if err != nil {
			return err
		}
		if err := sres.WriteDir(*out); err != nil {
			return err
		}
		report = sres.Report
	} else {
		res, err := firestore.TranslateFile(parsed, opts)
		if err != nil {
			return err
		}
		if err := res.WriteDir(*out); err != nil {
			return err
		}
		report = res.Report
		entities = res.Manifest.EntitiesFlag()
	}
	rs, err := rules.LoadDir(*out)
	if err != nil {
		return fmt.Errorf("the translated ruleset does not validate (please report this): %w", err)
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		_, _ = fmt.Fprint(stdout, report.Markdown())
		_, _ = fmt.Fprintf(stdout, "\nWrote %s (revision %s).\n", *out, rs.Revision)
		if entities != "" {
			_, _ = fmt.Fprintf(stdout, "get() and exists() read documents: run flyerbase-rules with -pg and -entities %s\n", entities)
		}
	}
	if cov := 100 * report.Coverage(); cov < *minCov {
		return fmt.Errorf("%w: %.0f%% < %.0f%%", errCoverage, cov, *minCov)
	}
	return nil
}
