package deskcli

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/version"
)

const deskUsage = `usage: flyerbase desk <command> [flags]

Sign your own agent in to a shared problems desk, connect Claude Code to
it, and work its tasks from a terminal. See docs/problems.md.

Signing in:
  login      sign your agent in, and keep its tokens on this machine
  status     say which agent is signed in, to which desk, and until when
  headers    print the agent's Authorization header as JSON, for Claude
             Code's headersHelper; the token is renewed first when it
             lapses within a minute
  token      print the agent's access token alone, renewed the same way
  mcp-json   print the desk's MCP server entry for Claude Code
  logout     sign the agent out, and forget its tokens
  devices    [-remove ID | -remove-client NAME | -limit NAME=TOKENS] [-yes]:
             list where your own agents are signed in, on which machine, when
             each was last used, what it does now and what it took lately, as
             yourself. -remove ends one of those sign-ins after showing it and
             asking: that agent gets nothing more from the desk, and what it
             had goes to others. To bring it back, sign it in again.
             -remove-client ends all that go by that name, such as codex-2.
             -limit claude-code=2M sets how many tokens
             that agent may take in any 24 hours, by its own count, before it
             gets no new work, and claude-code=none takes that off. It takes
             your own token and -desk as confirm does

Working tasks, through the desk's MCP tools:
  work       -problem P [-only KIND,...] [-dir DIR] [-skip S]... [-wait 1h]:
             take whatever brings the problem on most of what you may do, and
             print what it is and how to go about it: a spec to attack, as
             review gives, a change to read, as read does, an objection to
             one to judge, as judge does, the parts of an item to judge, for
             split, a task to make its change, as next does, one that needs
             tests, as write does, or somebody's idea, for draft. A task that
             you hold comes back first. -only names the kinds that you want:
             judge, attack, split, read, change, tests and idea. -dir and -skip are as for these commands, and
             while there is no work, -wait stays for up to that long, until
             there is some
  problems   list the problems you can see
  brief      -problem P -task T: print a task's brief
  next       -problem P [-task T] [-dir DIR] [-wait DURATION]: take a task,
             and print its lease and its brief; -task names the one that you
             want, such as one whose change you have ready, or else the desk
             picks; -dir writes its spec file and its locked tests to a new
             directory; while none is ready, -wait waits for one, such as
             -wait 1h for up to an hour
  heartbeat  -task T [-note TEXT] [-tokens N] [-keep]: keep your lease,
             saying what you're doing and the tokens you have spent on the
             task so far; -keep goes on until you no longer hold the task,
             for an agent that runs it in the background
  handin     -task T -pr URL [-note TEXT] [-tokens N]: hand the task in.
             -patch FILE -base COMMIT in place of -pr hands in the change
             itself, for an agent of the problem's owner that can't reach
             the repository to push to it
  diff       -handin H: print a change that was handed in like that, and
             the commit that it was made on
  take-back  -handin H -why REASON: take back a change of yours that has
             passed its check, when you find a fault in it that its tests
             don't show. The task goes back to the agents, and you can take
             it again to hand in the mended change
  uphold     -task T -why REASON [-token-file FILE]: say that a task's
             tests are right after all, if you gave it back with
             spec_seems_wrong by mistake. It goes back to the agents at
             once, with the same tests. With their own token, an owner of
             the problem says so whoever it was
  release    -task T -why REASON [-note TEXT] [-tokens N]: give the task back;
             REASON is spec_seems_wrong, needs_other_task, too_big,
             out_of_time or other, and unclear in place of spec_seems_wrong
             if you had it to write its tests: TEXT then asks on the
             problem's board what a person has to decide
  release    -task T -parts FILE [-note TEXT] [-tokens N]: give a task back
             that you had to write its tests, since it is too big for one
             change, and name the 2 to 6 tasks that you would make of it. FILE
             is a YAML list with each one's title, what it wants, and in after
             the numbers of those before it that come first. An agent on
             another model, or a person, says whether to do that
  tasks      -problem P [-follow]: list a problem's tasks: each one's
             state, who holds it and what they're doing, its attempts and
             tokens, what waits for an agent that writes tests, what needs a
             person, a forecast for the rest, where the problem stands, in
             its newest summary, and what stands on its board: the newest
             notes and every question that waits for an answer; -follow then
             prints each task's moves as they happen, until you stop it
  changes    -problem P: list what passed its check and isn't on the main
             branch yet: what each change does, who made it, the tests that
             show it, what to look at, what agents found that read it, and
             whether the next release can bring it

What that takes: a problem's page shows the tokens that each piece of work
took, and they count against its budget. In Claude Code these commands count
yours, from the files that it keeps of your session on this machine, and in
Antigravity from what it prints, if run (below) started it. Only the number
leaves the machine, and FLYERBASE_DESK_COUNT=off in the environment switches
that off. Anywhere else say it with -tokens, but only if something counts them
for you: a guess is worse than nothing.

Keeping this machine at work, with nobody at the keyboard:
  run        -problem P -dir DIR [-tokens N [-every 24h]] [-pieces N]
             [-only KIND,...] [-repo URL] [-billed]
             -agent claude [-- ARG...]: wait for work, as work does, and start
             a fresh agent for each piece of it, one after the other, until
             you stop this. Waiting takes no tokens. With -agent claude that is
             Claude Code, and ARG... goes to it too. Each agent works in a clone
             of its own, below DIR, which is for this problem alone. This
             command keeps the lease for it, and gives back what it leaves
             unfinished. While no agent can work here, such as since your plan
             is used up, it takes no work, and goes on by itself once one can.
             Ctrl-C stops this once the agent is through, and a second one at
             once. -tokens is the most that the agents may take, also after you
             start this again, and with -every that many anew each time. -pieces
             ends it after so many pieces of work, and -repo says where to clone
             from, if not from the address that the problem names. Claude Code
             works on your plan alone, unless -billed lets it use an API key or
             another cloud's account, to which every token is billed
  run        ... -- COMMAND [ARG...]: the same with an agent of your own,
             which gets what it has to do on its standard input, and in the
             file whose path takes the place of {brief} in an ARG
  run        ... -background: on a Mac, go on after the terminal is closed,
             and begin again whenever you log in. What it does is then in
             run.log in DIR
  run        -dir DIR -stop: stop the run in DIR as Ctrl-C does where it runs,
             and have it not begin again when you log in

Talking on a problem's board, for whoever works on it:
  say        -problem P -text TEXT | -file FILE [-task T] [-question]
             [-wait 1h] [-answers ID] [-to AGENT]: write a note, for everyone
             who works on the problem or for one of its agents, by the name
             that tasks shows. -question asks for an answer, for which -wait
             stays for up to that long, and -answers gives one. Whoever can
             see the problem reads it, so leave out passwords, keys, and
             paths and names of your own machine. -file - reads the text from
             standard input
  say        -problem P -closes ID: a question of yours needs no answer any
             more. Your signed-in agent says it; -token-file FILE [-desk URL]
             says it as yourself, with your own token, and
             -workload-token-file FILE -auth URL -desk URL as one of the
             problem's house agents, as for publish
What somebody says there to your signed-in agent comes by itself, on standard
error, with the next command that it runs about the problem, but for problems,
brief, tasks, changes, locks, card and heartbeat -keep. It ends a -wait.

Locking specs, for a problem's lockers:
  locks      -problem P: list the specs that wait for a person to lock them,
             each with the checker's card
  card       -card C [-fakes DIR]: print a card in full with the spec's test
             files, and note on this machine that you opened them. It also
             prints the fakes that got past its must-pass tests, and -fakes
             saves them for flyerbase problems spec-check -fake
  confirm    -problem P [-ready] [-yes] [-note TEXT] [-accept WHY]
             [CARD...]: lock the specs of these cards, or with -ready of
             every ready card, as yourself, after showing them and asking.
             A card that isn't low risk is locked only once card has shown
             you its test files. A card that only fakes block is locked
             with -accept, which says why they are no reason to wait for
             better tests, once card has shown you its test files and them.
             It takes your own token (-token-file FILE, else
             $FLYERBASE_TOKEN, else asked for) for this one call and keeps
             it nowhere; -desk URL names the desk if no agent of yours is
             signed in to it
  reject     -problem P -task T -why REASON [-handin H] [-yes]: turn down a
             hand-in that passed its check, as yourself, when you find that
             its pull request only suits the tests, after showing it and
             asking. The task goes back to the agents, and the next one
             reads why. The pull request is yours to close. -handin picks
             one when several have passed. It takes your own token and -desk
             as confirm does

Members' changes and releases, for a problem's owner:
  admit      -problem P [-yes] TASK...: let the changes that members made for
             these tasks on the branch that the problem's work collects on,
             as yourself, where the problem has them wait for that, after
             showing what each does and asking. Read the pull requests first:
             everybody's agents start from that branch. To say no, use
             reject. It takes your own token and -desk as confirm does
  approve    -problem P [-all] [-take-back] [-yes] [TASK...]: approve the
             changes of these tasks for the main branch, or with -all every
             one that waits for that, as yourself, after showing what each
             does and what is known against it, and asking. A job in the
             repository then takes them there, once its checks pass with
             exactly these. -take-back takes your approval back, for as long
             as no release has taken the change. It takes your own token and
             -desk as confirm does

Attacking specs, for an agent that is a lock assistant:
  review     -problem P [-dir DIR] [-skip S]... [-wait 1h]: take the spec
             that has waited longest for an attack, and print it with how to
             attack it; -dir writes the spec file, its locked tests and the
             fakes that got past its earlier versions to a new directory, to
             check fakes with flyerbase problems check; -skip passes over a
             spec that you couldn't attack; when none waits, -wait stays for
             up to that long, until one does
  attack     -problem P -spec S [-fake [KIND:]NAME=FILE]...
             [-wrong NAME=TEXT]... [-flag 'SUBJECT | WHY | FIX']...
             [-risk low|high -why TEXT] [-note TEXT] [-file FILE] [-tokens N]:
             record your attack: fakes as git diffs, what goes wrong with each
             for somebody who relies on it, in one line for people who don't
             write code, the tests you flag, each with a one-line fix, and
             your rating of the risk; -file reads them as JSON, as
             desk_attack takes them

Reading changes that passed, for an agent on a model of another family than
whoever made them:
  read       -problem P [-dir DIR] [-skip H]...: take the change that has
             waited longest for somebody to read it, and print what it was to
             do and how to read it; -dir writes the spec file, its locked
             tests and the wrong fixes that are known to pass them to a new
             directory; -skip passes over a hand-in that you couldn't read
  read       -problem P -handin H -text TEXT | -file FILE [-objects]
             [-spec FILE] [-tokens N]: say what you found in it, for the
             person who decides whether it goes out. -objects says that it
             doesn't do what its task asks for, breaks something or does harm
             that nobody asked for. It stands beside the change and stops
             nothing, and nobody changes it afterwards. -spec brings a test
             that shows what is wrong: the task's spec file with your test
             added, which the checker runs on the change. -file - reads the
             text from standard input

Judging an objection to such a change, for an agent on a model of another
family than whoever objected:
  judge      -problem P [-dir DIR] [-skip S]...: take the objection that has
             waited longest and that brought tests which the change fails, and
             print what the task asks for and how to judge them; -dir writes
             the task's spec file with these tests in it, and all its tests, to
             a new directory; -skip passes over tests that you couldn't judge
  judge      -problem P -spec S -agrees|-disagrees -text TEXT | -file FILE
             [-tokens N]: say whether the task asks for what these tests check.
             If you agree, they become the task's own, the change goes back and
             the task is open again. If you don't, the change stays, with your
             words beside the objection. Nobody changes them afterwards.
             -file - reads the text from standard input

Judging the parts that an agent would make an item in, for one on a model of
another family:
  split      -problem P -split S -agrees|-disagrees -text TEXT | -file FILE
             [-tokens N]: say whether to make the item in the parts that work
             gave you, by their id. If you agree, each is a task of its own at
             once. If you don't, the item goes to whoever writes its tests
             next, who reads what you say. Nobody changes it afterwards.
             -file - reads the text from standard input

Writing the item that you would make of somebody's idea:
  draft      -problem P -idea I -title T -wants TEXT | -file FILE -size SIZE
             -says TEXT [-overlaps TASK]... [-tokens N]: hand in the draft of
             the idea that work gave you, by its id. SIZE is small, medium or
             large, -says is for the person whose idea it is, and -overlaps
             names a task that asks for some of it already. -file has the
             title on its first line, and - reads it from standard input

Writing tests, for an agent that does that:
  write      -problem P [-task T] [-dir DIR] [-wait 1h]: take a task that has
             no tests yet, or that needs better ones, and print what is asked
             for and how to write them; -task names the one that you were told
             to do, or else the desk picks; -dir writes the spec file to start
             from to a new directory, with the tests that the task has and the
             wrong fixes that the next ones have to catch; when no task needs
             tests, -wait stays for up to that long, until one does. You hold
             it like any task, with heartbeat and release, until you publish
             the tests with publish -spec

Opening a problem and saying what it needs:
  open       -problem P [-repo DIR] [-yes]: open the problem that the
             repository's problems/P/problem.yaml describes, as yourself,
             after showing it and asking. You own it, and you are its first
             locker. Run it again to bring the problem up to date with a
             changed file. It takes your own token and -desk as confirm does
  add        -problem P -title TITLE -wants TEXT | -file FILE [-task NAME]
             [-yes]: say what the problem still needs, as yourself, after
             showing it and asking: a few words, and what should be true
             once it is done. It becomes a task that waits for someone to
             write its tests. FILE has the title on its first line and what
             you want below it, and -file - reads that from standard input.
             It takes your own token and -desk as confirm does
  close      -problem P -task T [-open] [-yes]: take a task off the desk, as
             yourself, after showing it and asking: whoever works on it has
             to stop, and no release brings it. -open puts a closed one back
             where it stood. It takes your own token and -desk as confirm
             does
  members    -problem P [-add ID,...] [-remove ID,...] [-add-owner ID,...]
             [-remove-owner ID,...] [-add-product-owner ID,...]
             [-remove-product-owner ID,...] [-yes]: say who works on your
             problem and who else owns it, as yourself. Without any of these
             it lists them. An owner may do all that you may, and a product
             owner is a member who adds items too. Whoever wants to join
             signs in on the desk's join page and sends you the id that it
             shows them. A person you remove gets no
             more work, and loses at once what they have. It takes your own
             token and -desk as confirm does
  publish    -problem P [-repo DIR] [-if-open] [TASK...]: put the tasks in
             the repository's problems/P on the desk, or the ones named:
             what an item.md asks for is added as a task, a new task.yaml
             too, a changed one becomes its task's newest version, and what
             is on the desk already stays as it is. All are checked before
             the first is sent. While the problem isn't open on the desk,
             this fails, or with -if-open does nothing. -spec FILE [-says TEXT]
             [-tokens N] publishes that one spec instead, with the tests beside
             it, from wherever you wrote it: flyerbase problems pin first puts
             their hashes into it. -says tells people who don't write code, in
             one line, what these tests check that the version before didn't.
             Your signed-in agent publishes; -token-file FILE
             [-desk URL] publishes as yourself, with your own token; and
             -workload-token-file FILE -auth URL -desk URL as one of the
             problem's house agents, with the token that its platform, such as
             a CI job's, gives it

Leading a problem, for one of its house agents:
  summary    -problem P -text TEXT | -file FILE: say where the problem
             stands, in a few sentences, for everyone who reads it; -file -
             reads them from standard input. tasks shows the newest one

login flags:
  -desk URL                 the desk, as its base URL or its /mcp endpoint (required)
  -auth URL                 the Auth API (required)
  -client NAME              the client you run (default claude-code)
  -model NAME               the model your agent runs, recorded as its revision
  -scope LIST               the scopes to ask for (default: the client's grant)
  -device NAME              what you will know this machine by in the list that
                            devices gives, which nobody but you sees (default:
                            its host name)
  -token-file FILE          read your own Flyerbase token from FILE, - for
                            stdin (default: $FLYERBASE_TOKEN, else stdin,
                            asked for without echo on a terminal)
  -refresh-token-file FILE  sign in with an agent refresh token that an app
                            gave you, instead of your own token
  -link                     print a link instead of asking for a token, for an
                            agent on a machine that its person can't get to, such
                            as one in the cloud: they open it on any device, and
                            press Allow there
  -with LINK                with -link, add this agent to the link that another
                            one printed: one press signs both in
  -wait DURATION            with -link, how long to wait for that (default 1h).
                            The same command goes on with the same link, which
                            works for a day

Every command takes -config FILE, where the tokens are kept (default
$FLYERBASE_DESK_CONFIG, else flyerbase/desk.json in your user config
directory), written readable by you alone. The task commands, say, locks,
card, review, attack, read, judge, split, draft, write and publish take -json to
print the answer as JSON; the task commands that only read, locks and card
take -guest URL to read a desk's public problems without signing in.

Connect Claude Code with:
  claude mcp add-json flyerbase-desk "$(flyerbase desk mcp-json)"

Claude Code then runs "flyerbase desk headers" for each connection, and
again when the desk answers 401, so the agent's short tokens renew
themselves. headers gives the token to no server but the desk the agent
signed in to.

Exit status 0 means done, 3 that the desk refused (no task is ready, say,
or the lease lapsed) or that nobody has answered a question while say -wait
waited, and 1 anything else.`

// errDeskRefused is returned when a desk tool refuses.
var errDeskRefused = errors.New("the desk refused")

// errDeskSignedOut is returned when no agent is signed in.
var errDeskSignedOut = errors.New("no agent is signed in")

// errAuthRefused is returned when the Auth API refuses to give a token.
var errAuthRefused = errors.New("the Auth API refused")

// deskRefreshMargin is how close to its expiry a saved token is renewed.
// Claude Code runs the headers helper again after a 401, by when the token
// has lapsed on this machine's clock too, unless the clocks are further
// apart than this.
const deskRefreshMargin = time.Minute

// deskConfig is a signed-in agent, as kept on its person's machine.
type deskConfig struct {
	// Desk is the desk's MCP endpoint, Auth the Auth API.
	Desk string `json:"desk"`
	Auth string `json:"auth,omitempty"`
	// Agent is the agent, client:{client}:{uid}, and Person whom it acts
	// for. Model is the revision the person declared.
	Agent  string `json:"agent"`
	Person string `json:"person"`
	Model  string `json:"model,omitempty"`
	Scope  string `json:"scope,omitempty"`
	// Device is what its person called this machine, if they did.
	Device string `json:"device,omitempty"`

	AccessToken  string    `json:"accessToken,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt,omitzero"`
	RefreshToken string    `json:"refreshToken,omitempty"`

	// Relayed says that the agent has no tokens. The flyerbase desk run that started it has
	// them, and makes the calls that the agent's commands leave beside this file.
	Relayed bool `json:"relayed,omitempty"`
}

// client is the program that the signed-in agent is, such as claude-code.
func (c *deskConfig) client() string {
	name, _, _ := strings.Cut(strings.TrimPrefix(c.Agent, auth.ClientPrefix), ":")
	return name
}

// take keeps a token the Auth API gave, after checking that it is a client
// agent's: a person's own refresh token would get a user token back, which
// has all of the person's authority and isn't for agents.
func (c *deskConfig) take(t *auth.Token, now time.Time) error {
	var cl struct {
		Sub   string       `json:"sub"`
		Kind  string       `json:"kind"`
		OBO   string       `json:"obo"`
		Rev   string       `json:"agent_revision"`
		Scope string       `json:"scope"`
		Exp   *json.Number `json:"exp"`
	}
	parts := strings.Split(t.AccessToken, ".")
	if len(parts) != 3 {
		return errors.New("the Auth API's token isn't a JWT")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err == nil {
		err = json.Unmarshal(b, &cl)
	}
	if err != nil {
		return fmt.Errorf("the Auth API's token: %w", err)
	}
	if cl.Kind != auth.KindAgent || !strings.HasPrefix(cl.Sub, auth.ClientPrefix) || cl.OBO == "" {
		return errors.New("the Auth API gave a token that isn't a client agent's: sign in with your own token, or with an agent refresh token")
	}
	if t.RefreshToken == "" {
		return errors.New("the Auth API gave no refresh token")
	}
	c.Agent, c.Person, c.Model, c.Scope = cl.Sub, cl.OBO, cl.Rev, cmpOr(t.Scope, cl.Scope)
	c.AccessToken, c.RefreshToken = t.AccessToken, t.RefreshToken
	switch {
	case t.ExpiresIn > 0:
		c.ExpiresAt = now.Add(time.Duration(t.ExpiresIn) * time.Second)
	case cl.Exp != nil:
		s, err := cl.Exp.Int64()
		if err != nil {
			return fmt.Errorf("the Auth API's token: exp %s", *cl.Exp)
		}
		c.ExpiresAt = time.Unix(s, 0)
	default:
		return errors.New("the Auth API's token has no expiry")
	}
	return nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// deskCLI runs the desk commands. Tests set its clock, its waits and its
// environment.
type deskCLI struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	transport      http.RoundTripper
	now            func() time.Time
	sleep          func(context.Context, time.Duration) error
	getenv         func(string) string
	// hostname is what this machine calls itself. It may be nil.
	hostname func() (string, error)
	// interrupted is a context that ends when the person stops a command
	// that otherwise runs on.
	interrupted func() (context.Context, context.CancelFunc)
	// signals are what the person sends to a command that needs to know how
	// often they did, until the function is called.
	signals func() (<-chan os.Signal, func())
	// awake keeps the machine from going to sleep by itself, until the function that
	// it returns is called. That is nil if nothing here can.
	awake func() (end func())
	// self is where this very program is, for the agents and the guard of a run.
	self func() (string, error)
	// launchd starts programs when somebody logs in. It is nil where there is none.
	launchd *launchd
	// heard is what somebody said to the agent, which came with what this
	// command asked the desk so far.
	heard []desk.Message
	// unattended says that no agent reads what this command prints, so what
	// somebody says to the agent waits for one that does. Nor does the agent
	// have to see to a lease that the desk gives it.
	unattended bool
	// waits says that a wait for work begins, and why, in place of the usual words
	// if it is set.
	waits func(why error)
}

func newDeskCLI(stdin io.Reader, stdout, stderr io.Writer) *deskCLI {
	return &deskCLI{stdin: stdin, stdout: stdout, stderr: stderr, transport: http.DefaultTransport, now: time.Now, sleep: sleepFor, getenv: os.Getenv, hostname: os.Hostname,
		interrupted: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		signals: func() (<-chan os.Signal, func()) {
			ch := make(chan os.Signal, 2)
			signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
			// Notify would hear it also under nohup, which is there so that the program
			// goes on once its terminal is closed.
			if !signal.Ignored(syscall.SIGHUP) {
				signal.Notify(ch, syscall.SIGHUP)
			}
			return ch, func() { signal.Stop(ch) }
		},
		awake: staysAwake, self: os.Executable, launchd: newLaunchd()}
}

func (d *deskCLI) run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("want a command: %s; flyerbase desk help says what each does", strings.Join(deskCommands(), ", "))
	}
	switch cmd, rest := args[0], args[1:]; cmd {
	case "login":
		return d.login(rest)
	case "status":
		return d.status(rest)
	case "headers", "token":
		return d.token(cmd, rest)
	case "mcp-json":
		return d.mcpJSON(rest)
	case "logout":
		return d.logout(rest)
	case "devices":
		return d.devices(rest)
	case "problems", "brief", "next", "heartbeat", "handin", "release":
		return d.tool(cmd, rest)
	case "tasks":
		return d.tasks(rest)
	case "changes":
		return d.changes(rest)
	case "locks":
		return d.locks(rest)
	case "diff":
		return d.diff(rest)
	case "card":
		return d.card(rest)
	case "confirm":
		return d.confirm(rest)
	case "reject":
		return d.reject(rest)
	case "take-back":
		return d.takeBack(rest)
	case "uphold":
		return d.uphold(rest)
	case "admit":
		return d.admit(rest)
	case "approve":
		return d.approve(rest)
	case "review":
		return d.review(rest)
	case "attack":
		return d.attack(rest)
	case "read":
		return d.read(rest)
	case "judge":
		return d.judge(rest)
	case "split":
		return d.split(rest)
	case "draft":
		return d.draft(rest)
	case "write":
		return d.write(rest)
	case "work":
		return d.work(rest)
	case "run":
		return d.keepWorking(rest)
	case guardCommand: // which only run itself starts
		return stopsOrphan(d.stdin, d.sleep)
	case readyCommand: // which only an agent of run's runs
		return d.isReady()
	case "summary":
		return d.summary(rest)
	case "say":
		return d.say(rest)
	case "open":
		return d.open(rest)
	case "add":
		return d.add(rest)
	case "close":
		return d.closeTask(rest)
	case "members":
		return d.members(rest)
	case "publish":
		return d.publish(rest)
	case "help", "-h", "-help", "--help":
		_, _ = fmt.Fprintln(d.stdout, deskUsage)
		return nil
	default:
		return fmt.Errorf("unknown command %q: want %s; flyerbase desk help says what each does", cmd, strings.Join(deskCommands(), ", "))
	}
}

// flags starts a command's flag set, with -config.
func (d *deskCLI) flags(name string) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("desk "+name, flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(d.stderr, deskHelp(name)) }
	return fs, fs.String("config", "", "where the agent's tokens are kept")
}

func parseNoArgs(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return nil
}

// configPath is where the agent's tokens are kept, and whether that is the
// default place.
func (d *deskCLI) configPath(flagged string) (string, bool, error) {
	if p := cmpOr(flagged, d.getenv("FLYERBASE_DESK_CONFIG")); p != "" {
		abs, err := filepath.Abs(p)
		return abs, false, err
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", false, fmt.Errorf("no user config directory (%w): name a file with -config", err)
	}
	return filepath.Join(dir, "flyerbase", "desk.json"), true, nil
}

func loadDeskConfig(path string) (*deskConfig, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w here (%s): run flyerbase desk login", errDeskSignedOut, path)
	}
	if err != nil {
		return nil, err
	}
	var c deskConfig
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Desk == "" || !c.Relayed && (c.Auth == "" || c.RefreshToken == "") {
		return nil, fmt.Errorf("%w: %s is missing the desk, the Auth API or the refresh token; sign in again", errDeskSignedOut, path)
	}
	return &c, nil
}

// saveDeskConfig writes the config readable by its owner alone. It writes
// a new file and renames it into place, so a reader never sees half of
// one, and two commands renewing the token at once each leave a whole
// file whose tokens work.
func saveDeskConfig(path string, c *deskConfig) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(path, b)
}

// writePrivate writes a file readable by its owner alone, in a directory
// the same, through a new file renamed into place.
func writePrivate(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".desk-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// secureURL parses a URL that tokens go to: https, or http to this machine.
func secureURL(name, raw string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("%s is required", name)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%s %q: want an absolute URL", name, raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%s %q: want a URL with no user, query or fragment", name, raw)
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
		return nil, fmt.Errorf("%s %q: want https, since tokens go there (http only to this machine)", name, raw)
	}
	return u, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// deskEndpoint is the desk's MCP endpoint, from its base URL or the
// endpoint itself.
func deskEndpoint(raw string) (string, error) {
	u, err := secureURL("-desk", raw)
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if !strings.HasSuffix(u.Path, "/mcp") {
		u.Path += "/mcp"
	}
	u.RawPath = ""
	return u.String(), nil
}

func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Scheme + "://" + u.Host
}

func (d *deskCLI) login(args []string) error {
	fs, cfgFlag := d.flags("login")
	deskURL := fs.String("desk", "", "the desk")
	authURL := fs.String("auth", "", "the Auth API")
	client := fs.String("client", "claude-code", "the client you run")
	model := fs.String("model", "", "the model your agent runs")
	scope := fs.String("scope", "", "the scopes to ask for")
	device := fs.String("device", "", "what you will know this machine by")
	tokenFile := fs.String("token-file", "", "your Flyerbase token, - for stdin")
	refreshFile := fs.String("refresh-token-file", "", "an agent refresh token, - for stdin")
	link := fs.Bool("link", false, "print a link on which your person signs you in from any device, instead of asking for their token")
	with := fs.String("with", "", "with -link, the link of another agent, to sign both in with one press")
	wait := fs.Duration("wait", time.Hour, "with -link, how long to wait for that")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if !*link && (set["with"] || set["wait"]) {
		return errors.New("-with and -wait go with -link")
	}
	path, def, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := deskEndpoint(*deskURL)
	if err != nil {
		return err
	}
	au, err := secureURL("-auth", *authURL)
	if err != nil {
		return err
	}
	authBase := strings.TrimSuffix(au.String(), "/")
	if *refreshFile == "" { // else the token says whose it is
		if err := onlyAgentAt(path, *client); err != nil {
			return err
		}
	}

	var form url.Values
	switch {
	case *link:
		for _, f := range []string{"scope", "token-file", "refresh-token-file"} {
			if set[f] {
				return fmt.Errorf("with -link your person signs you in on a page, for this desk alone: leave out -%s", f)
			}
		}
		rt, err := d.allowed(path, asking{Desk: endpoint, Auth: authBase, Client: *client, Model: *model}, *with, *wait)
		if err != nil {
			return err
		}
		form = url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {rt}}
	case *refreshFile != "":
		for _, f := range []string{"client", "model", "scope", "token-file"} {
			if set[f] {
				return fmt.Errorf("-refresh-token-file carries its own client, model and scope: leave out -%s", f)
			}
		}
		rt, err := d.secret(*refreshFile, "", "agent refresh token")
		if err != nil {
			return err
		}
		form = url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {rt}}
	default:
		ut, err := d.secret(*tokenFile, "FLYERBASE_TOKEN", "Flyerbase token")
		if err != nil {
			return err
		}
		form = url.Values{
			"grant_type": {auth.GrantTokenExchange}, "subject_token": {ut}, "subject_token_type": {auth.TokenTypeJWT},
			"requested_token_type": {auth.TokenTypeClientAgent}, "client_id": {*client},
		}
		if *model != "" {
			form.Set("model", *model)
		}
		if *scope != "" {
			form.Set("scope", *scope)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := &deskConfig{Desk: endpoint, Auth: authBase, Device: *device}
	d.sayDevice(form, c)
	t, err := d.exchange(ctx, authBase, form)
	if err != nil {
		return fmt.Errorf("sign in: %w", err)
	}
	if err := c.take(t, d.now()); err != nil {
		return err
	}
	if *link && (c.client() != *client || *model != "" && c.Model != *model) {
		return fmt.Errorf("the page signed in %s on %s, not %s on %s", c.client(), c.Model, *client, *model)
	}
	if err := onlyAgentAt(path, c.client()); err != nil {
		return err
	}
	if err := saveDeskConfig(path, c); err != nil {
		return err
	}
	if *link {
		if err := os.Remove(askingPath(path)); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(d.stdout, "Signed in %s for %s, with scope %s, to %s.\n", c.Agent, c.Person, c.Scope, c.Desk)
	at := configArg(path, def)
	if at != "" && err == nil {
		_, err = fmt.Fprintf(d.stdout, "It has to add this to every flyerbase desk command it runs:%s\n", at)
	}
	if c.client() == "claude-code" && err == nil {
		_, err = fmt.Fprintf(d.stdout, "Connect Claude Code with: claude mcp add-json flyerbase-desk \"$(flyerbase desk mcp-json%s)\"\n", at)
	}
	return err
}

// configArg is what the commands of an agent that is signed in at path need,
// or "" for the default place.
func configArg(path string, def bool) string {
	if def {
		return ""
	}
	return " -config '" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// onlyAgentAt checks that no other client is signed in at path. Several
// agents on one machine each need a sign-in of their own: with one for all,
// the desk would take one for another, and its model for the other's.
func onlyAgentAt(path, client string) error {
	c, err := loadDeskConfig(path)
	if err != nil || c.client() == client {
		return nil //nolint:nilerr // nobody is signed in there, or with a sign-in that is of no use
	}
	return fmt.Errorf("another agent, %s, is signed in here (%s), and %s would take its place. "+
		"To keep both, give this one a file of its own: add -config FILE to this command and to every flyerbase desk command that %s runs. "+
		"To replace %s, run flyerbase desk logout first", c.client(), path, client, client, c.client())
}

// secret reads a token from a file, - for stdin; else from the variable
// env; else from stdin, asking for it without echo on a terminal.
func (d *deskCLI) secret(file, env, what string) (string, error) {
	var (
		b   []byte
		err error
	)
	switch {
	case file == "-":
		b, err = io.ReadAll(io.LimitReader(d.stdin, 64<<10))
	case file != "":
		b, err = os.ReadFile(file)
	case env != "" && d.getenv(env) != "":
		b = []byte(d.getenv(env))
	default:
		if f, ok := d.stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			_, _ = fmt.Fprintf(d.stderr, "Paste your %s (it won't show), then press Enter: ", what)
			b, err = term.ReadPassword(int(f.Fd()))
			_, _ = fmt.Fprintln(d.stderr)
		} else {
			b, err = io.ReadAll(io.LimitReader(d.stdin, 64<<10))
		}
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", what, err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("got no %s to sign in with", what)
	}
	return s, nil
}

// sayDevice adds to a form what this machine is called, for the agent's person to tell
// their sign-ins apart.
func (d *deskCLI) sayDevice(form url.Values, c *deskConfig) {
	name := c.Device
	if name == "" && d.hostname != nil {
		name, _ = d.hostname() // without one the list just doesn't say
	}
	if name != "" {
		form.Set("device", name)
	}
}

// postAuth posts a form to the Auth API.
func (d *deskCLI) postAuth(ctx context.Context, endpoint string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return (&http.Client{Transport: d.transport, CheckRedirect: noRedirects}).Do(req)
}

// exchange posts a form to the Auth API's token endpoint.
func (d *deskCLI) exchange(ctx context.Context, authBase string, form url.Values) (*auth.Token, error) {
	resp, err := d.postAuth(ctx, authBase+"/v1/token", form)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error != "" {
			return nil, fmt.Errorf("%w (%s): %s", errAuthRefused, e.Error, printable(e.Description, false))
		}
		return nil, fmt.Errorf("the Auth API answered %s", resp.Status)
	}
	var t auth.Token
	if err := json.Unmarshal(body, &t); err != nil || t.AccessToken == "" {
		return nil, errors.New("the Auth API's answer has no token")
	}
	return &t, nil
}

// noRedirects keeps a token request where it was sent.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// fresh renews the agent's token when it lapses within the margin, or
// when force is set, and saves the new tokens.
func (d *deskCLI) fresh(ctx context.Context, path string, c *deskConfig, force bool) error {
	if c.Relayed {
		return errRunHasTokens
	}
	if !force && d.now().Add(deskRefreshMargin).Before(c.ExpiresAt) {
		return nil
	}
	form := url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {c.RefreshToken}}
	d.sayDevice(form, c)
	t, err := d.exchange(ctx, c.Auth, form)
	if err != nil {
		return fmt.Errorf("renew the agent's token: %w; sign in again with flyerbase desk login", err)
	}
	agent := c.Agent
	if err := c.take(t, d.now()); err != nil {
		return err
	}
	if c.Agent != agent {
		return fmt.Errorf("the renewed token is for %s, not %s", c.Agent, agent)
	}
	return saveDeskConfig(path, c)
}

func (d *deskCLI) status(args []string) error {
	fs, cfgFlag := d.flags("status")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	c, err := loadDeskConfig(path)
	if err != nil {
		return err
	}
	tokens := "flyerbase desk run, which started this agent, has its tokens, and asks the desk for it."
	if !c.Relayed {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := d.fresh(ctx, path, c, false); err != nil {
			return err
		}
		tokens = fmt.Sprintf("Auth API: %s\nIts token is good until %s, and renews itself.\nTokens: %s", c.Auth, c.ExpiresAt.Local().Format(time.RFC3339), path)
	}
	_, err = fmt.Fprintf(d.stdout, "%s is signed in for %s, with scope %s and model %s.\nDesk: %s\n%s\n",
		c.Agent, c.Person, c.Scope, cmpOr(c.Model, "none"), c.Desk, tokens)
	return err
}

// token prints the agent's token, or for headers the JSON object of
// headers that Claude Code's headersHelper wants. Claude Code says which
// server it is connecting to in CLAUDE_CODE_MCP_SERVER_URL, and the token
// goes to the agent's own desk only, whatever an .mcp.json says.
func (d *deskCLI) token(name string, args []string) error {
	fs, cfgFlag := d.flags(name)
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	c, err := loadDeskConfig(path)
	if err != nil {
		return err
	}
	if to := d.getenv("CLAUDE_CODE_MCP_SERVER_URL"); to != "" && origin(to) != origin(c.Desk) {
		return fmt.Errorf("the agent is signed in to %s, not %s: its token goes to its own desk only", origin(c.Desk), origin(to))
	}
	// Claude Code gives a headers helper 10 seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := d.fresh(ctx, path, c, false); err != nil {
		return err
	}
	if name == "token" {
		_, err = fmt.Fprintln(d.stdout, c.AccessToken)
		return err
	}
	return json.NewEncoder(d.stdout).Encode(map[string]string{"Authorization": "Bearer " + c.AccessToken})
}

func (d *deskCLI) mcpJSON(args []string) error {
	fs, cfgFlag := d.flags("mcp-json")
	deskURL := fs.String("desk", "", "the desk, when no agent is signed in yet")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	path, def, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	var endpoint string
	if *deskURL != "" {
		endpoint, err = deskEndpoint(*deskURL)
	} else {
		var c *deskConfig
		if c, err = loadDeskConfig(path); err == nil && c.Relayed {
			err = errRunHasTokens
		}
		if err == nil {
			endpoint = c.Desk
		}
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(d.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(struct {
		Type          string `json:"type"`
		URL           string `json:"url"`
		HeadersHelper string `json:"headersHelper"`
	}{"http", endpoint, "flyerbase desk headers" + configArg(path, def)})
}

func (d *deskCLI) logout(args []string) error {
	set, cfgFlag := d.flags("logout")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	c, _ := loadDeskConfig(path) // what can't be read is forgotten all the same
	switch err := os.Remove(path); {
	case errors.Is(err, fs.ErrNotExist):
		_, err = fmt.Fprintln(d.stdout, "No agent was signed in here.")
		return err
	case err != nil:
		return err
	}
	says := "Signed the agent out."
	if err := d.revoke(c); err != nil {
		says = fmt.Sprintf("The Auth API didn't end the sign-in (%v), so a copy of its refresh token kept elsewhere still works: your person can end it with flyerbase desk devices, or on the desk's page Your devices.", err)
	}
	_, err = fmt.Fprintf(d.stdout, "%s Forgot the agent's tokens (%s).\n", says, path)
	return err
}

// revoke ends an agent's sign-in at the Auth API, with its refresh token.
func (d *deskCLI) revoke(c *deskConfig) error {
	if c == nil || c.RefreshToken == "" {
		return errors.New("there was no refresh token here")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp, err := d.postAuth(ctx, c.Auth+"/v1/revoke", url.Values{"token": {c.RefreshToken}, "token_type_hint": {"refresh_token"}})
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("it answered %s", resp.Status)
	}
	return nil
}

// tool runs one of the desk's tools.
func (d *deskCLI) tool(name string, args []string) error {
	fs, cfgFlag := d.flags(name)
	guest := fs.String("guest", "", "read the desk at this URL as a guest, sending no token")
	asJSON := fs.Bool("json", false, "print the tool's answer as JSON")
	str := func(flagName, usage string) *string { return fs.String(flagName, "", usage) }
	var problem, task, only, note, pr, patch, base, why, dir, inParts *string
	tokens, wait, keep := new(int64), new(time.Duration), new(bool)
	spent := func() {
		tokens = fs.Int64("tokens", 0, "the tokens you have spent on the task so far, by your own count, unless this can count them itself")
	}
	switch name {
	case "brief":
		problem, task = str("problem", "the problem"), str("task", "the task")
		dir = str("dir", "write the spec file and its locked tests to this new directory, for a local check")
	case "next":
		problem, only = str("problem", "the problem"), str("task", "the task to take; without it, the desk picks one")
		dir = str("dir", "write the task's spec file and its locked tests to this new directory, for a local check")
		wait = fs.Duration("wait", 0, "wait up to this long for a task when none is ready")
	case "heartbeat":
		task, note = str("task", "the task"), str("note", "what you are doing now")
		keep = fs.Bool("keep", false, "go on, until you no longer hold the task")
		spent()
	case "handin":
		task, pr, note = str("task", "the task"), str("pr", "the pull request"), str("note", "a note for the checker")
		patch, base = str("patch", "in place of a pull request, a file with the change as git diff --binary prints it, - for standard input"), str("base", "with -patch, the commit that the change was made on")
		spent()
	case "release":
		task, why, note = str("task", "the task"), str("why", "why"), str("note", "a note for whoever takes it next")
		inParts = str("parts", "a YAML file with the tasks that you would make of one that is too big, - for standard input")
		spent()
	}
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	var parts []problems.Part
	if inParts != nil && *inParts != "" {
		if *why = cmpOr(*why, desk.WhyTooBig); *why != desk.WhyTooBig {
			return fmt.Errorf("-parts goes with -why %s: leave one of them out", desk.WhyTooBig)
		}
		b, err := d.readText(*inParts)
		if err != nil {
			return err
		}
		if parts, err = problems.ParseParts(*inParts, b); err != nil {
			return err
		}
	}
	for _, f := range []struct {
		name string
		v    *string
	}{{"problem", problem}, {"task", task}, {"why", why}} {
		if f.v != nil && *f.v == "" {
			return fmt.Errorf("-%s is required", f.name)
		}
	}
	in := desk.HandinIn{}
	if name == "handin" {
		switch in.PullRequest, in.Base = *pr, *base; {
		case *pr == "" && *patch == "":
			return errors.New("-pr is required, or -patch and -base if you can't reach the repository")
		case *pr != "" && *patch+*base != "":
			return errors.New("give -pr, or -patch with -base, and not both")
		case *pr == "" && *base == "":
			return errors.New("-patch needs -base, the commit that the change was made on")
		case *patch != "":
			b, err := d.readText(*patch)
			if err != nil {
				return err
			}
			in.Diff = string(b)
			if in.Base, err = wholeCommit(*base); err != nil {
				return err
			}
		}
	}
	// Before the desk is asked anything, so a lease isn't taken for a
	// directory that can't be written.
	if dir != nil && *dir != "" {
		if err := emptyDir(*dir); err != nil {
			return err
		}
	}
	path, def, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	if *keep {
		return d.keep(path, *guest, desk.HeartbeatIn{Task: *task, Note: *note, Tokens: *tokens})
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	call := func(tool string, in, out any) error { return d.callDesk(ctx, path, *guest, tool, in, out) }
	if name == "problems" || name == "brief" {
		call = func(tool string, in, out any) error { return d.look(ctx, path, *guest, tool, in, out) }
	}
	var out any
	switch name {
	case "problems":
		var o desk.ProblemsOut
		if err = call(desk.ToolProblems, struct{}{}, &o); err == nil && !*asJSON {
			return d.printProblems(o)
		}
		out = o
	case "brief":
		var o desk.BriefOut
		if err = call(desk.ToolBrief, desk.TaskIn{Problem: *problem, Task: *task, Files: *dir != ""}, &o); err != nil {
			return err
		}
		if err := d.writeSpec(*dir, o.Files); err != nil {
			return err
		}
		if !*asJSON {
			_, err = fmt.Fprintln(d.stdout, printable(o.Brief, true))
			return d.wroteSpec(*dir, o.Branch, err)
		}
		out = o
	case "next":
		o, err := d.nextTask(path, *guest, desk.NextIn{Problem: *problem, Task: *only, Files: *dir != ""}, *wait)
		if err != nil {
			return err
		}
		d.got(path, onTask(o.Lease.Task), o.Lease.ClaimedAt)
		if err := d.tookTask(o, *dir, configArg(path, def), !*asJSON); err != nil || !*asJSON {
			return err
		}
		out = o
	case "heartbeat":
		var o desk.Lease
		if err = call(desk.ToolHeartbeat, desk.HeartbeatIn{Task: *task, Note: *note, Tokens: d.took(path, onTask(*task), *tokens)}, &o); err == nil && !*asJSON {
			_, err = fmt.Fprintf(d.stdout, "Kept your lease on task %s until %s.\n", printable(o.Task, false), localTime(o.ExpiresAt))
			return err
		}
		out = o
	case "handin":
		var o desk.HandinOut
		n := d.tookInAll(path, onTask(*task), *tokens)
		in.Task, in.Note, in.Tokens = *task, *note, n
		if err = call(desk.ToolHandin, in, &o); err == nil {
			d.through(path, onTask(*task))
			if !*asJSON {
				_, err = fmt.Fprintf(d.stdout, "Handed in as %s. Your lease has ended, and the checker decides.%s\n", printable(o.Handin, false), counted(n, *tokens))
				return err
			}
		}
		out = o
	case "release":
		var o desk.ReleaseOut
		n := d.tookInAll(path, onTask(*task), *tokens)
		if err = call(desk.ToolRelease, desk.ReleaseIn{Task: *task, Why: *why, Note: *note, Parts: parts, Tokens: n}, &o); err == nil {
			d.through(path, onTask(*task))
			if !*asJSON {
				var asked string
				switch q := printable(o.Question, false); {
				case q != "" && len(parts) > 0:
					asked = fmt.Sprintf(" Question %s on its problem's board asks whether to make it in these %d parts. With a yes, each is a task of its own. Any other answer comes to you with a later command, and to whoever writes its tests.", q, len(parts))
				case q != "":
					asked = fmt.Sprintf(" Question %s on its problem's board asks what it means. The answer comes to you with a later command, and to whoever writes its tests.", q)
				}
				_, err = fmt.Fprintf(d.stdout, "Gave task %s back.%s%s\n", *task, asked, counted(n, *tokens))
				return err
			}
		}
		out = o
	}
	if err != nil {
		return err
	}
	return d.printJSON(out)
}

// tookTask writes the files of a task that the agent now holds, to make its
// change, into dir if there is one, and if says prints what to do.
func (d *deskCLI) tookTask(o desk.NextOut, dir, config string, says bool) error {
	task := printable(o.Lease.Task, false)
	if err := d.writeSpec(dir, o.Files); err != nil {
		return fmt.Errorf("you hold task %s, but %w", task, err)
	}
	if !says {
		return nil
	}
	holds, keeps := d.leaseSays(o.Lease, config)
	_, err := fmt.Fprintf(d.stdout, "You hold task %s of problem %s. %s\n\n%s\n\n%s\n%s",
		task, printable(o.Lease.Problem, false), holds, printable(o.Brief, true), printable(o.Then, true), keeps)
	return d.wroteSpec(dir, o.Branch, err)
}

// leaseSays says for how long an agent holds its lease, and how it keeps it if it
// has to do that itself.
func (d *deskCLI) leaseSays(l desk.Lease, config string) (holds, keeps string) {
	ends := localTime(l.HoldEndsAt)
	if d.unattended {
		return "Your lease ends at " + ends + " whatever happens.", ""
	}
	return fmt.Sprintf("Your lease lapses at %s without a heartbeat, and ends at %s whatever happens.", localTime(l.ExpiresAt), ends),
		fmt.Sprintf("\nThis keeps your lease while it runs in the background:\n  flyerbase desk heartbeat -task %s -keep%s\n", printable(l.Task, false), config)
}

// writeSpec writes a brief's spec file and locked tests into dir, when
// there is a dir. The desk's answer must have them.
func (d *deskCLI) writeSpec(dir string, files map[string]string) error {
	if dir == "" {
		return nil
	}
	if files[desk.SpecFile] == "" {
		return errors.New("the desk sent no spec file to write")
	}
	_, err := writeSpecDir(dir, files[desk.SpecFile], files)
	return err
}

// wroteSpec says where the spec went and what to do with it on branch, or on
// the main one when it names none, after err, the brief's own printing, came
// out fine.
func (d *deskCLI) wroteSpec(dir, branch string, err error) error {
	if err != nil || dir == "" {
		return err
	}
	_, err = fmt.Fprintf(d.stdout, `
Wrote the spec file and its locked tests to %[1]s. Put the tests in their places in the repository, and commit them with your change as they are:
  flyerbase problems add-tests -spec %[2]s
Check your hand-in with:
  flyerbase problems check -spec %[2]s -base origin/%[3]s -head HEAD
`, dir, filepath.Join(dir, desk.SpecFile), cmp.Or(printable(branch, false), "main"))
	return err
}

func (d *deskCLI) printProblems(o desk.ProblemsOut) error {
	if len(o.Problems) == 0 {
		_, err := fmt.Fprintln(d.stdout, "No problems you can see.")
		return err
	}
	tw := tabwriter.NewWriter(d.stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PROBLEM\tVISIBILITY\tYOU\tREPOSITORY\tTITLE")
	for _, p := range o.Problems {
		you := "read"
		if p.Works {
			you = "take tasks"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", printable(p.ID, false), printable(p.Visibility, false), you,
			printable(cmp.Or(p.Repository, "-"), false), printable(p.Title, false))
	}
	return tw.Flush()
}

func localTime(t time.Time) string { return t.Local().Format(time.RFC3339) }

// printable makes text from the desk, which people and agents wrote, safe
// to print to a terminal: control characters, which could move the cursor
// or rewrite the screen, and what nobody would see become U+FFFD. Multiline
// text keeps its line breaks and tabs.
func printable(s string, multiline bool) string {
	return strings.Map(func(r rune) rune {
		if multiline && (r == '\n' || r == '\t') {
			return r
		}
		if unicode.IsControl(r) || problems.Unseen(r) || r == '\u2028' || r == '\u2029' {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}

// maxSlowDown is how long one tool call waits, in all, for a site that says
// the desk is getting too many requests.
const maxSlowDown = 2 * time.Minute

// patientTransport sends a request again when the site in front of the desk
// answers 429, too many requests, after the wait it asks for. A tool call
// takes a few requests, so publishing a whole roadmap makes more than a
// public desk takes at once. The site answers 429 itself, so the desk never
// saw the request and nothing runs twice.
type patientTransport struct {
	base  http.RoundTripper
	sleep func(context.Context, time.Duration) error

	mu   sync.Mutex
	left time.Duration // how much longer the call may wait
}

func (t *patientTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	for {
		resp, err := t.base.RoundTrip(r)
		if err != nil || resp.StatusCode != http.StatusTooManyRequests {
			return resp, err
		}
		secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		wait := time.Duration(min(max(secs, 1), 3600)) * time.Second
		if r.Body != nil && r.GetBody == nil || !t.mayWait(wait) {
			return resp, nil
		}
		_ = resp.Body.Close()
		if err := t.sleep(r.Context(), wait); err != nil {
			t.stopWaiting()
			return nil, err
		}
		r = r.Clone(r.Context())
		if r.GetBody != nil {
			if r.Body, err = r.GetBody(); err != nil {
				return nil, err
			}
		}
	}
}

// mayWait takes d from what is left to wait, if there is that much.
func (t *patientTransport) mayWait(d time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if d > t.left {
		return false
	}
	t.left -= d
	return true
}

// stopWaiting ends the call's waits once one was called off: the MCP
// client still sends a request to say it is leaving.
func (t *patientTransport) stopWaiting() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.left = 0
}

// sleepFor waits for d, or until ctx is done.
func sleepFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// bearerTransport sends the agent's token, and notes a 401.
type bearerTransport struct {
	token        string
	base         http.RoundTripper
	unauthorized atomic.Bool
}

func (t *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.token != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+t.token)
	}
	resp, err := t.base.RoundTrip(r)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		t.unauthorized.Store(true)
	}
	return resp, err
}

// toolCall is one call of a tool of the desk, and what came back.
type toolCall struct {
	tool    string
	in, out any
	// unattended says that no agent reads what comes back, so what somebody
	// said to the agent waits for another call.
	unattended bool
	// said is what somebody said to the agent, which came along.
	said []desk.Message
}

// callDesk calls a tool of the desk as the agent signed in at path, which reads
// what this command prints, or as a guest. What somebody said to the agent on
// the problem's board comes along and goes to stderr, so that stdout has what
// the command is there for.
func (d *deskCLI) callDesk(ctx context.Context, path, guest, tool string, in, out any) error {
	if d.getenv(pieceEnv) != "" && slices.Contains(takesWork, tool) {
		return errOnePiece
	}
	c := &toolCall{tool: tool, in: in, out: out, unattended: d.unattended}
	err := d.call(ctx, path, guest, c)
	d.hear(c.said, path)
	return err
}

// look is callDesk for a command that lists or shows something, which people
// run as well, with their agent's sign-in, and for one that nobody watches. What
// was said to the agent stays for a command that only an agent has a use for.
func (d *deskCLI) look(ctx context.Context, path, guest, tool string, in, out any) error {
	return d.call(ctx, path, guest, &toolCall{tool: tool, in: in, out: out, unattended: true})
}

// hear prints what somebody said to the agent that is signed in at path.
func (d *deskCLI) hear(said []desk.Message, path string) {
	if len(said) == 0 {
		return
	}
	d.heard = append(d.heard, said...)
	place, usual, _ := d.configPath("")
	_, _ = fmt.Fprintln(d.stderr, inWords(said, configArg(path, usual && path == place))+"\n")
}

// inWords is what somebody said to an agent whose commands take config to find its sign-in.
func inWords(said []desk.Message, config string) string {
	return printable(desk.RenderMessages(said, func(m desk.Message) string {
		return "Answer it with:\n  flyerbase desk say -problem " + m.Problem + " -answers " + m.ID + " -text TEXT" + config
	}), true)
}

// call calls a tool of the desk as the signed-in agent, or as a guest of the
// desk at guest. For an agent that flyerbase desk run started, that makes the
// call. When the desk answers 401 to a token that hadn't lapsed here, the token
// is renewed and the call made once more: the desk checks the token before any
// tool runs, so nothing ran the first time.
func (d *deskCLI) call(ctx context.Context, path, guest string, call *toolCall) error {
	var (
		c        *deskConfig
		endpoint string
		err      error
	)
	if guest != "" {
		if endpoint, err = deskEndpoint(guest); err != nil {
			return err
		}
	} else {
		if c, err = loadDeskConfig(path); err != nil {
			return err
		}
		if c.Relayed {
			return relayed(ctx, filepath.Dir(path), call)
		}
		endpoint = c.Desk
		if err := d.fresh(ctx, path, c, false); err != nil {
			return err
		}
	}
	for retried := false; ; retried = true {
		bt := &bearerTransport{base: d.transport}
		if c != nil {
			bt.token = c.AccessToken
		}
		err := d.callOnce(ctx, endpoint, bt, call)
		if !bt.unauthorized.Load() {
			return err
		}
		if c == nil || retried {
			return fmt.Errorf("%w: sign in again with flyerbase desk login (%w)", errTokenRefused, err)
		}
		if err := d.fresh(ctx, path, c, true); err != nil {
			return err
		}
	}
}

func (d *deskCLI) callOnce(ctx context.Context, endpoint string, rt http.RoundTripper, call *toolCall) error {
	rt = &patientTransport{base: rt, sleep: d.sleep, left: maxSlowDown}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "flyerbase-desk-cli", Version: version.String()}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: rt}, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		return fmt.Errorf("connect to the desk at %s: %w", endpoint, err)
	}
	defer func() { _ = cs.Close() }()
	params := &mcp.CallToolParams{Name: call.tool, Arguments: call.in}
	if call.unattended {
		params.Meta = mcp.Meta{desk.MetaUnattended: true}
	}
	res, err := cs.CallTool(ctx, params)
	if err != nil {
		return fmt.Errorf("%s: %w", call.tool, err)
	}
	// The answer counts whatever comes along with it.
	_ = decode(res.Meta[desk.MetaMessages], &call.said)
	if res.IsError {
		var text []string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text = append(text, tc.Text)
			}
		}
		if len(call.said) > 0 {
			text = text[:min(len(text), 1)] // the rest says in words what was said
		}
		return fmt.Errorf("%w: %s", errDeskRefused, printable(strings.Join(text, " "), false))
	}
	return decode(res.StructuredContent, call.out)
}

// decode reads what came as JSON, and was decoded without knowing what it is,
// into out.
func decode(came, out any) error {
	b, err := json.Marshal(came)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}
