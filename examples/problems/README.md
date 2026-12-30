# Shared problems: documents and rules

The board for a shared problem (epic #337, issue #341): what a problem's
desk and checker store, declared as [Contracts](../../docs/contracts.md),
and who may write each document, as Cedar rules. The desk (#342), the
checker (#338, #345), the lock queue and the lock assistant (#344) build on
it.

The rule of the design: people agree on the tests, agents make the attempts,
the checker decides. A problem's owner can have its rules lock the tests
instead of a person ([docs/problems.md](../../docs/problems.md#locks-without-a-person)).

## Documents

| Collection | Entity | What it is | Who writes it |
|---|---|---|---|
| `problems` | `Problem` | A shared problem: owner, members, lockers, house agents, lease and attempt limits, token budget, whether its rules lock tests without a person, visibility, the repository its hand-ins are pull requests on, and the branch of it that they collect on before a release, if any | Its owner, opened by someone with the `problem-owner` role; the repository is set when it opens and never changes |
| `tasks` | `Task` | One small, checkable piece, with what whoever added it asks for, the hash of its statement and the lead agent that planned it, or the item that it is a part of and which others come first | The owner or a lead agent, which names itself as `lead`, and the desk for the parts of an item; desk and checker set `status`, and the checker alone `released`, the main branch's commit that a release took its work there with |
| `specs` | `Spec` | One version of a task's tests: the spec file, its locked tests, the file's hash and the model its drafting agent ran | A member or an agent, which names itself and its model, and the desk for tests against a change. Create-only |
| `attacks` | `Attack` | A lock assistant's attack on one spec version: its fakes, the tests it flags and its rating of the risk, as JSON with its hash | The desk only, for an assistant that didn't draft the spec, act for its writer or lead its task. The owner's agent on another model family may attack what they or another of their agents wrote. Create-only |
| `cards` | `Card` | The checker's lock card for one spec version: what the spec check found, the risk, the locked test files and the fakes a locker may accept, with the card's JSON and its hash | The checker only. Create-only |
| `locks` | `Lock` | The yes to one exact spec version, by a person or by the problem's rules, naming the card it goes by and any fakes it accepts, with why | A locker who did not write the spec, or the desk where the owner set `lockAfterAttacks`. Create-only |
| `holders` | `Holder` | Leases a person has claimed and released on a problem | The desk only |
| `limits` | `AgentLimit` | How many tokens a person lets one of their agents take in 24 hours | The desk only, when that person says so |
| `alerts` | `PersonAlerts` | In which browsers a person gets a problem's alerts, when they want none, and which they had | The desk only, when that person says so and when it sends one |
| `leases` | `Lease` | Who has a task now, to make its change by its locked spec or to write its tests, and what they're doing (id = the task's id) | The desk only |
| `releases` | `Release` | A lease that ended: what it was for and on which spec, how it ended and why, and the parts that whoever gave an item back would make it in | The desk only. Create-only |
| `upheld` | `UpheldTests` | That a task's locked tests are right, although an attempt gave it back as `spec_seems_wrong`, and why (id = the release's id) | Whoever called them wrong, for their own attempt, or an owner of the problem. Create-only |
| `splits` | `Split` | A yes to making an item in the parts that a release of it names: who said it, and the tasks that were made of them (id = the release's id) | The desk only, for the problem's owner, a locker who didn't name the parts or, where the problem's rules lock its tests, an agent on a model of another family. Create-only |
| `summaries` | `Summary` | Where a problem stands, in a few sentences from one of its house agents, with which agent and when | The desk only, for an agent the problem names as a house agent. Create-only |
| `feeds` | `Feed` | Where each of a problem's tasks stands, who moved it there and when, who writes its tests, what each of its agents does, and when somebody last wrote on its board, in one document that screens listen to (id = the problem's id) | The desk and the checker, after they move a task, and the desk when an agent starts or stops something or somebody writes |
| `branches` | `Branch` | What the branch holds that a problem's hand-ins collect on: its newest commit, the main branch's commit that it is built on, the hand-ins on it, in order, with what holds an approved one back, and whether the job that keeps it releases what the owner approves (id = the problem's id) | The checker only, which reads it from the repository, and deletes it once the branch is gone |
| `releaseApprovals` | `ReleaseApproval` | The yes of a problem's owner to a release with one hand-in that passed, or their taking it back: `approved`, who and when (id = `{hand-in}-{nanoseconds}`). Or that the main branch had the hand-in in a release and took it back: the commit that did, and why (id = `{hand-in}-{commit}`). The newest one of a hand-in counts | The problem's owner, for a hand-in that passed and that no release has taken, and the checker, only to say that a release was taken back. Create-only |
| `demoAnswers` | `DemoAnswer` | What a problem's owner says about the demo of a change on the problem's branch: `fits`, or what it `says` is missing and what follows (`follows`: `fix` or `next`), who and when (id = `{hand-in}-{nanoseconds}`). The newest one of a hand-in counts | The problem's owner, for a hand-in that passed and that no release has taken. Create-only |
| `admissions` | `Admission` | The yes of a problem's owner to a member's change on the branch that the problem's work collects on, where the problem has `holdMembers`: who and when (id = the hand-in's id) | The problem's owner, for a hand-in that passed. Create-only |
| `ideas` | `Idea` | What somebody would like a problem to do, in their own words, who backs it, and what an owner or product owner made of it | The desk only, for any signed-in person who can read the problem. Until it is let in, only its author and those who decide can read it |
| `ideaSays` | `IdeaSay` | What somebody said about an idea, or an agent's draft of the item it could be | The desk only, for people and for agents that work on the problem. Create-only |
| `presence` | `Presence` | What one of a problem's agents last did at the desk, until when it says that it will wait, and when it was last there | The desk only |
| `notes` | `Note` | What a person or an agent wrote on a problem's board: a note to everyone who works on it, a question, an answer or a message to one of its agents, with who wrote it and when | The desk only, for whoever says it. Later it adds that a question was answered or closed, and that an agent got what was for it |
| `handins` | `Handin` | An attempt: a patch checked against a spec hash | A member or an agent; the checker sets `verified` |
| `verdicts` | `Verdict` | The checker's decision on one hand-in: the base and head it checked, each gate and its detail, whether hidden tests ran and passed, and the verdict's JSON | The checker only. Create-only |
| `readings` | `Reading` | What an agent found that read a change which had passed, whether it objects, the family of its model and of whoever made the change, and what it took (id = `{hand-in}-{hash of the agent}`) | The desk only, for an agent on a model of another family than its maker's. Create-only |
| `opinions` | `Opinion` | Whether a second agent agrees with the tests that another one brought with its objection to a change, and why, the families of both their models, and what it took (id = the spec's id) | The desk only, for an agent on a model of another family than whoever brought them. Create-only |
| `rejections` | `Rejection` | Why a hand-in that passed doesn't count any more (id = the hand-in's id): a person's no after a review of its pull request, the opinion of a second agent that agrees with tests that it fails, the commit that reverted it once it had merged, or that whoever made it took it back. The one that it conflicts with instead of merging has the id `{hand-in}-conflict`, and the checks of the problem's branch that fail with it `{hand-in}-broke` | The problem's owner or a locker, while the task is open or its work on the problem's branch, the desk for what two agents agree on, whoever made it for their own, or the checker for the rest. Create-only |
| `holdouts` | `Holdout` | A task's hidden tests: the holdout file, its test sources and the file's hash, which a spec pins | The problem's owner or a locker, or their own agent. Create-only |
| `holdoutRuns` | `HoldoutRun` | What a holdout's hidden tests made of one hand-in, in one of the holdout's three slots (id `{task}-{hash}-{n}`) | The checker only, with the hand-in's verdict. Create-only |

Every document names its problem, so no rule follows more than two
references. The Data API authorizes an update against the document as it is
now, with the update mask, so a rule cannot see new values. Records that must
not change after the fact are create-only for that reason: a locked spec
cannot be edited, because a changed spec is a new spec with no lock.

## What the rules guarantee

- **Anyone reads a public problem; the same people write it.** A problem
  with `visibility: public` can be read by anyone, signed in or not: the
  problem, its tasks, specs, locks, leases, releases, summaries, notes, live
  feed and branch, its verified hand-ins, their passing verdicts and why one doesn't count
  any more (issue #375). Unverified hand-ins, failing verdicts and holder
  counts stay where they were. Visibility never widens who writes: tasks
  still need the owner, specs and hand-ins a member or house agent, locks a
  locker.
- **A locker reads what a member reads.** The people an owner names in
  `lockers` needn't be members: they read the problem and all a member does,
  so they can work the lock queue, but they get no tasks and write no specs
  or hand-ins.
- **Opening a problem takes a role.** Only a signed-in person with the
  `problem-owner` role opens a problem, and only as its owner, so a public
  site doesn't let every visitor open one. An operator grants the role
  through the Auth API's `POST /v1/accounts:setClaims`, so no account is
  named here. One person can run a problem alone: as its owner and only
  locker, they lock the specs a house agent drafts, which have no writer.
- **A problem may have more owners, and each may do all that the first one may.** One of
  its owners adds a person to `owners`, in their own name: no agent can, not even an
  owner's own, and nobody makes themselves one, since an update is checked against the
  problem as it was. Whoever opened it stays in `owner` for good. The others are in
  `members` and `lockers` as well, which the desk sees to, so the rules for reading and
  locking say nothing of them.
- **What a task asks for never changes.** Whoever adds a task may say in `wants`
  what should be true once it is done, for someone to write its tests by (issue
  #674). `task-fields` lets nobody change that afterwards, the owner included, so
  the tests, the attack on them and the change all answer to the same words.
- **Nobody makes an item in parts alone** (issue #674). Only the desk adds a task that
  is `partOf` another, an open one of the same problem, or that comes `after` others,
  and nobody changes that later. It adds the parts that whoever was to write the item's
  tests named when they gave it back, together with a record in `splits` of who said yes
  to them. That isn't whoever named them, unless they own the problem and split its
  tasks anyway.
- **Only the checker writes verdicts.** `verdict-checker-only` refuses
  everyone else, people, agents and the desk included, and nobody changes a
  verdict after it is written. A verdict must name its hand-in's task and spec
  hash. Only the checker marks a hand-in `verified`.
- **A lock needs a different person.** The locker must be one of the
  problem's `lockers` and must not be the spec's `writer`. An agent acting for
  a person can only write a spec with that person as `writer` (both halves of
  the [narrowing check](../../docs/rules.md#agents) must allow), so the writer
  is also the person whose agent wrote it. A house agent's spec has no writer.
  Agents never lock, not even for a locker.
- **Or none, where the owner says so** (issue #668). On a problem with
  `lockAfterAttacks`, which only its owner sets, the desk writes locks too, in
  nobody's name: such a lock has no `by` and says in `attacks` how many
  versions of the task's tests had been attacked. It follows the checker's
  card as a person's does. One on a card with fakes that passed needs as many
  attacks as the owner set, and what else blocks a card blocks this lock as
  well. Agents still never lock.
- **Two agents can agree on more tests there** (issue #673). The desk also locks tests
  against a change, and turns that change down, in one step, once an agent on another
  model family than the one that brought them agrees with them. Both name that
  `opinion` and nobody in `by`. They need no attack of their own, since they only add
  to tests that were locked before, but what blocks a card blocks this lock too, unless
  that is fakes that got past the ones before as well.
- **A lock follows the checker's card** (issue #344). A lock names a card for
  the same spec version, at the card's hash, and the card must say the spec
  can be locked. A card that isn't low risk is locked only when the lock's
  `opened` names each of the card's test files, as `path@sha256`, which the
  locker's client records once it has shown them. Only the checker writes a
  card, and nobody changes one, so a lock says which card its locker saw.
- **A person may accept fakes that passed** (issue #344). When fakes that
  passed every gate are all that blocks a card, it lists them as
  `acceptable`, by the sha256 of their patches. A lock on such a card names
  exactly those in `accepted`, says `why`, and has every test file in
  `opened`, whatever the risk, unless the rules made it. No other lock may
  name any.
- **Only people turn a hand-in down** (issue #344), but for the case above. The
  problem's owner or a locker writes the rejection as themselves, never an agent
  for them. It names a hand-in that the checker marked `verified`, with its task and
  spec, while the task is open, and says why. Only the checker writes one for merged work
  that was reverted, which names the `commit` that did it and no person, one
  for a pull request that no longer merges, while its task is open, which names
  the branch's commit (`conflictsWith`, issue #646), and one for work with which
  the problem's branch fails its own checks, which names those (`broke`, issue
  #669). Nobody changes or deletes one.
- **What is on a problem's branch can still be turned down** (issue #671). Where
  the problem names a `branch`, its task is done once its work is there, and a
  person's no, a conflict or a broken check still counts until the task says
  that it is `released`. Only the checker says that, so nobody can put work out
  of reach by calling it released.
- **Only the repository says what a branch holds.** The checker reads it there and
  writes `branches` down, and nobody else does, the desk and the owner included.
- **Only a problem's owner approves a release** (issue #672), as themselves: no agent,
  member, locker or service does, the desk included. It names one hand-in that passed,
  of a task that isn't closed or `released` and of a problem that names a `branch`.
  Nobody changes or deletes one, so whoever takes a yes back writes another record.
- **Nobody attacks their own side's spec** (issue #344). Only the desk records
  a lock assistant's attack, on the spec it names at that spec's hash, and
  never one by the agent that drafted the spec, by an agent acting for the
  spec's writer, or by the agent the task names as its `lead`. A lead agent
  names itself when it plans a task, and a drafting agent names the model it
  ran, as its token's revision says: the desk works out both models' families,
  which Cedar can't, and refuses an assistant of the writer's own. The problem's
  owner is an exception (issue #674), since they decide on the tests anyway: one
  of their agents may write a spec and another attack it, once the attack says
  that their models are of two different families.
- **Nobody reads their own change** (issue #673). Only the desk records what an agent
  found in a change that passed, and never for the agent that made it, for one on a
  model of the same family, or for another agent of the same person, unless that
  person owns the problem and decides about the change anyway. Nobody edits or
  deletes one.
- **Only the desk writes tests against a change** (issue #673). An agent that objects
  to one can bring a version of the task's spec that shows why. The desk makes sure
  that it only adds to the version that the change passed, and writes it in the
  agent's name, with the hand-in in `against` and that version in `adds`. The rules
  hold it to a change of the same task that passed, that no release has taken, and
  that the agent may read, and the reading that names it has to object. The problem's
  owner may lock such a version though their own agent brought it, and no other. It
  can't weaken the tests that were locked before, and what a task asks for is the
  owner's to say.
- **Nobody seconds their own objection** (issue #673). Only the desk records what a
  second agent says of tests against a change, once for each version of them, and only
  where the problem's rules lock tests. It is never the agent that brought them, one on
  a model of the same family, or another agent of the same person, unless that person
  owns the problem.
- **At most N leases per person** (the problem's `maxLeases`, or 5). Only the
  desk writes leases, and it bumps the person's `holders` count by one in the
  same transaction. `holder-cap` refuses a new claim while `claimed -
  released` is at the limit. Cedar cannot count documents, so the count is the
  desk's job and the cap on it is the rules'. A heartbeat moves only a
  lease's expiry and note: the holder, task and spec it holds stay.
- **At most N attempts per locked spec** (the problem's `maxAttempts`, or
  5). The desk stops handing out a task whose locked spec has had that many
  attempts, and gives it to an agent that writes another version of its tests
  instead. Cedar can't count releases either, so this limit is the desk's alone.
- **Only the owner sets the token budget.** A problem's `budget` is in the
  owner's hands alone, like its limits: no member, agent or house agent
  changes it, the owner's own agent included. Once the problem's attempts
  have spent it, by their holders' own counts, the desk hands out no new
  task; Cedar can't add up releases, so that part is the desk's.
- **Only a problem's house agents speak for it** (issue #364). The desk
  writes a summary only for an agent the problem's `houseAgents` name,
  which its owner chooses, and nobody edits or deletes one.
- **The live feed holds no secret** (issue #364). A problem's `feeds`
  document is one document that everyone who reads the problem can listen to,
  so the desk and the checker put in it only what all of them may see: no
  hand-in, pull request or verdict. Only those two write it, and an update
  changes nothing but its tasks, its agents, which of its notes is the newest,
  its branch's newest commit and what the checker is on.
- **No agent says where it is itself** (issue #661). The desk notes in
  `presence` what each agent last asked it for, and nobody else writes there,
  so the board can't be told that an agent is at work when it isn't. Whoever
  reads the problem reads it, on a public problem anyone.
- **What somebody said stays, and stays theirs** (issue #661). Only the desk
  writes `notes`, each in the name of whoever says it, and nobody changes or
  deletes one afterwards. An agent acts on what it is told, so the desk takes an
  answer to an agent, or a message for one, only from the problem's owner, from
  the person whom the agent works for, from another agent of either and from the
  problem's house agents. Cedar can't tell from an agent's id whose it is, so
  that part is the desk's. Whoever reads the problem reads its notes, on a public
  problem anyone.
- **Hidden tests stay hidden** (issue #345). Only the problem's owner and
  lockers read a holdout or its runs, and the checker. Contributors don't,
  even the author of the hand-in a run judged, and neither do agents, the
  desk or a visitor to a public problem. A person's own agent may write a
  holdout for its person but never reads one back, and a house agent, which
  may work the task, never writes one. A verdict, which its author reads,
  says only whether hidden tests ran and passed. A holdout judges at most
  three hand-ins: the checker writes each run into one of the holdout's
  three slots in the same transaction as the verdict, so the slots taken are
  the runs a contributor learned something from, and a hand-in after the
  third is checked without the hidden tests. Cedar can't count, so the
  checker keeps the count.
- **Hand-ins are private until verified.** A hand-in is readable by its
  author (or the house agent that made it), their agents and the checker.
  Once the checker sets `verified`, every member and locker reads it, as they
  do a passing verdict; a failing one only its author and the checker.

Principals: a signed-out visitor is a `Guest`, people are `User`, a person's own agent (Claude Code at the desk)
is an `Agent` with `onBehalfOf`, a house agent is an `Agent` listed in the
problem's `houseAgents`, and the desk and checker are `Workload`s with roles
`desk` and `checker`. Agent scopes are `problems:read`, `problems:spec`,
`problems:handin`, `problems:plan` and `problems:review`, which the desk asks
of a lock assistant. The `desk` scope, which a person's own agent gets by
default from the Auth API, counts as the first three and the last: it reads,
drafts specs, hands in and attacks specs, and never plans. A house agent
posts a summary with the `desk` scope, or with both `problems:read` and
`problems:plan`.

## Files

- [`contracts/`](contracts): one Contract per collection, with its JSON Schema.
- [`rules/`](rules): the Cedar schema and one rules file per collection.
- [`contracts.values.yaml`](contracts.values.yaml): what the contracts generate.
  Regenerate it with
  `go run ./cmd/flyerbase contract render examples/problems/contracts > examples/problems/contracts.values.yaml`.
- [`rules_test.go`](rules_test.go): allow and deny cases for every rule.
- [`contract_test.go`](contract_test.go): the contracts compile, the values are
  current, and the generated rules load as the same strict ruleset.

```sh
go test ./examples/problems/
```
