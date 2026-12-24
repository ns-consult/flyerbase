# ADR-0017: Shared problems: locked task specs, and a checker that decides

| | |
|---|---|
| Status | Proposed |
| Date | 2026-12-23 |
| Deciders | Nick (asked for shared problems inside a company, chose AI-assisted locking), shared problems thread (draft) |
| Issue | #337 |

## Context

Nick asked for what [OpenGoat](https://opengoat.com/) does for open math
problems, inside a company: one problem, often a roadmap item, that people
across the organization contribute code or thought to, with their own
agents and tokens, alongside agents that run unsupervised on a token
budget. Internal to one organization is the main case. Nick then asked for
Flyerbase's own problems to be public to view, with only him adding tasks.
With test-driven development, much of the work should be quick to check.

Swarms ([ADR-0015](0015-swarm-runs.md)) already have a lead that plans
tasks and a verifier that judges them, but the verifier trusts the checks
the worker reports, and every member is an agent the swarm's owner
configured. Contributions from anyone's agent need a check that the
contributor can't change and that doesn't depend on the contributor's own
report.

OpenGoat works because each task is a formal statement and a proof checker
decides. Most company work has no proof checker, but much of it has tests,
and tests can play the same part if the people who own the problem agree on
them before anyone works on the task.

## Decision

Split a problem into small tasks, each with a **task spec** whose tests are
locked before work starts, and let only checks the contributor can't change
decide whether a hand-in counts.

- **The task spec** (`kind: ProblemTask`) holds a brief (objective and
  "done when" clauses), the paths a hand-in may change, locked test files
  pinned by sha256, the tests that must pass, the packages that must keep
  passing, a pinned image and a timeout. Test files, `testdata` and CI are
  always protected. A pull request that finishes a task brings the locked tests
  along as they are, so they stay in the repository and hold for every later
  change. See [docs/problems.md](../problems.md).
- **AI-assisted locking.** An AI drafts each spec's tests. Spec checks run
  them (each must fail on the base and give the same result three times), and
  a lock assistant on a different model family than the writer attacks them
  with fakes: hard-coded answers, special cases for the test inputs, stubs. A
  spec any fake passes goes back to its writer. A person who didn't write the
  spec, and isn't the person the writing agent acts for, then confirms it
  from a lock queue: low-risk cards together with one yes, high-risk ones
  (auth, rules, erasure, billing, deploys, infrastructure) after reading
  their tests. That person may also lock a spec that fakes pass, if nothing
  else blocks it. An assistant that tries for long enough can probably always
  write one more fake, so a person judges when the ones left are for a review
  to catch, and their lock names each and says why. Each lock records who
  confirmed it and the card they saw, and a lock that later lets a wrong
  hand-in through counts against the assistant and the confirmer. A problem's
  owner can have its rules lock specs with no person instead
  ([ADR-0023](0023-agents-between-roadmap-and-release.md)).
- **The checker decides.** It applies the hand-in to a clean checkout of the
  base, refuses out-of-scope changes before any of the hand-in's code runs,
  copies the locked tests in, and requires every must-pass test to report
  passed and everything else to keep passing. The hand-in's code runs in the
  same process as the tests, so the checker then runs them again with each
  made to fail: a result that isn't a failure came from the hand-in, and
  fails it. So does a test that skips with the hand-in and runs without it.
  The verdict names the base, the patch, the spec and every locked test by
  hash, so anyone can run the check again. Checks the platform runs itself go
  in the code sandbox ([ADR-0012](0012-agent-sandbox.md)), each run of the
  tests in a fresh pod, with holdout tests contributors never see.
  Later gates (a policy gate, a reject-only reviewer from another model
  family, sampled human review, the merge queue) can only add rejections. The
  verdict points a reviewer at the lines to read first, such as a comparison
  with a fixed value or code that no test runs, and none of those fails a
  gate. A person who reviews a hand-in's pull request rejects it at the desk:
  its task goes back to the agents with the reason, and the no counts against
  the lock as a failed holdout does. A merge that the branch reverts within
  two weeks goes the same way, with no person needed: the checker reads it
  from the branch. It also sends back a pull request that no longer merges,
  which counts against nobody.
- **One desk for every contributor.** People's own agents, sponsored seats
  and house agents use the same desk, as an MCP endpoint and a CLI: the desk
  picks the next task, holds a lease that lapses without heartbeats, takes
  hand-ins and records releases with a reason. People contribute on their
  own subscriptions through their providers' own clients, so Flyerbase holds
  a desk token and never a model login. Personal plans work public problems
  only, company seats work internal ones, and confidential problems go
  through the model gateway.
- **Public or members-only.** Anyone, signed in or not, reads a public
  problem: its tasks, specs, locks, leases, releases, verified hand-ins and
  passing verdicts. Failing verdicts and unverified hand-ins stay with their
  authors. Visibility never widens who writes: only people with the
  `problem-owner` role open problems, only a problem's owner adds tasks, and
  only the members the owner adds contribute. Flyerbase's own problems start
  public with Nick as their only owner and member; other contributors wait
  for his yes.
- **Two kinds of screen.** Contributors use a signed-in Problems app on
  Hosting (the problem's live map, task attempts and verdicts, the lock
  queue), which shows a public problem to anyone. Operators keep the
  console, which links to it and is never public: it reads sessions, budgets
  and deployments. Both read the same JSON.
- **Pilot on Flyerbase's own roadmap**, worked by the hourly scheduled runs
  and a maintainer's own Claude Code, before any other problem.

## Alternatives considered

- **Trust the worker's report**, as `swarm.verify` does today. Fine inside a
  run whose members one owner configured, but a contributor's agent can
  report anything, and an agent under pressure to pass is the likeliest to
  game a check.
- **A person writes every test.** The strongest lock and far too slow: the
  person becomes the bottleneck for every task. Confirming an attacked
  draft keeps a person's judgment at a fraction of the time.
- **Lock with AI alone.** Fastest, but nobody would be accountable for what
  "done" means, and fakes that both models miss would go straight through.
  Nick chose a person's quick yes on top of the AI's checks, and a day later
  asked for a loop without it, with a person's yes on each release instead:
  see [ADR-0023](0023-agents-between-roadmap-and-release.md).
- **A roadmap item as the unit of work.** Too big to check in one run and
  too big to hand back cleanly. OpenGoat splits one problem into hundreds of
  thousands of lemmas; tasks here are sized to one hand-in.
- **Required CI checks alone.** A pull request can change the workflow that
  checks it, and the desk needs verdicts outside GitHub too. CI is one place
  the checker runs, reading the spec and locked tests from the base
  (#339).
- **Score hand-ins instead of passing or failing them.** Scores invite
  optimizing the scorer. Pass or fail against agreed tests is easier to
  confirm and to dispute.

## Consequences

- Writing and locking specs becomes the work people do, so spec checks, the
  lock assistant and the lock queue have to be fast and pleasant, and the
  pilot measures person-minutes per task.
- A check on a laptop is not a sandbox: the network is open and the tests run
  as the user. [docs/problems.md](../problems.md#what-a-local-check-doesnt-isolate)
  says so, and platform checks move to the sandbox.
- Every hand-in that passes has its tests run twice, so its check takes that
  much longer, and a test that passes only now and then fails more hand-ins.
- The checker runs Go tests only. Other runners need their own result
  parsing and the same refusal of skips and missing results.
- New pieces to build and run: the desk, the lock assistant and queue, the
  Problems app, and the documents and rules behind them (epic #337).

## Reopen condition

Revisit locking if, in the pilot's 20 tasks, a wrong hand-in gets verified
through a locked spec more than once, or confirming a lock takes a person
more than ten minutes on average. Revisit the checker's design if a hand-in
that forges its test results gets past the second run in practice.
