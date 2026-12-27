# ADR-0023: People write the roadmap and approve releases, agents do the rest

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-24 |
| Deciders | Nick (asked for as few people in the loop as possible, and a person's yes before a release), shared problems thread (how) |
| Issue | #337, #668 to #674 |

## Context

[ADR-0017](0017-shared-problems.md) has a person confirm the tests of each
task before agents work on it, and merge each pull request that the checker
passes. So every task waits for a person twice, and agents take less time for
their part than people do for theirs. The first three tasks of the pilot showed
that the first wait doesn't end by itself: each round of attacks found another
wrong fix that the tests let through, and a person had to judge whether the
ones left matter.

Nick asked for that person to go. People write the roadmap, AIs write good
specs against it, an AI fits the code to them, and a person then watches a demo,
or something as easy to take in, and approves one or many changes at once. Trying
again is cheap, so what the agents do may go wrong, as long as the main branch
is kept apart from it. A release needs a person, and may be slower than the rest.

## Decision

Two steps stay with people: adding to the roadmap, and approving a release.
What lies between them runs without one.

- **A problem's rules lock its tests.** The problem's owner turns this on by
  saying how many attacks a task's tests get at most (`lockAfterAttacks`). One
  agent writes the tests, and another on a model of a different family attacks
  them. If nothing gets past them, the desk locks them. If a wrong fix does, they
  go back to their writer for a stronger version, which is attacked in turn.
  After the last attack they are locked with whatever still gets past them on
  record. An owner who would rather have that closed than known sets `closeGaps`:
  they go back to their writer once more, and the version that follows is locked
  without another attack, once every wrong fix that was tried on the ones before has
  been tried on it (#896). An attack counts only once three of its fakes ran that no earlier
  version was tried with, so a lazy one locks nothing. What isn't a matter of
  fakes, such as a test that passes before the work is done, still blocks every
  lock. If locked tests turn out to be wrong, the version that mends them goes on
  with their attacks and needs only the last one again. The rules lock Go tests and
  what those read, and no other file, since a spec's locked files get into the
  repository with no person having read them.
  The lock is in nobody's name, and a locker can still lock a task's tests
  before the rules do. See [docs/problems.md](../problems.md#locks-without-a-person)
  (#668).
- **Verified work goes to a beta branch**, not to main. Beta is main plus every
  change that the checker passed, and is built again whenever either moves. A
  change that conflicts with the others or breaks a test stays out of it, and
  its task goes back to the agents with the reason. What runs in production
  follows main (#669, #671).
- **A person approves a release.** One request is always up to date. For each
  change in beta it says in plain words what is new, shows it before and after,
  and names the wrong fixes that its tests are known to let through and the
  lines to look at first. The few that touch sign-in, access rules, deployment or
  another part where a mistake does the most harm stand out (#787). The person approves all of it or picks what goes to
  main, and what they turn down goes back to the agents (#669, #670, #672).
- **What they approve goes to main by itself**, where a repository lets the job that
  builds beta push there. The person approves on the problem's page, and the yes is for
  what that showed them. The job takes exactly those changes, once the CI passes on them
  without the rest, and holds back one that needs more. A yes is good for one time: what
  someone takes off main again needs a new one (#672).

Two more steps make up for the person who is gone from the middle. An agent on
another model family than its writer's reads each finished change. What it finds
stands beside the change for the person who approves the release and stops
nothing, since an agent's word alone settles nothing here. If it objects, it can
bring a test along, and the checker says whether the change fails that. That still
leaves whether the task asks for what the test checks. An agent on another model
family than the one that brought it says so. If it agrees, the test becomes the
task's own, the change goes back and the next one has to pass it, without a person.
A person can do the same at any time (#673). And an agent writes the tests of an item that a person adds to the roadmap
(#674). Those tests are the only thing that says what the person's words were taken to
mean, so the agent that wrote them neither attacks them nor makes the change. The
problem's owner may run all of them, each with an agent of its own.

An item can ask for more than one change should bring, which a person who adds it can't
know. The agent that was to write its tests then names the parts that it would make it
in, and an agent on a model of another family says whether those ask for all of the item
and nothing more. With its yes, each is a task of its own. They go out in their order,
and everyone who works on one reads all of the item, so its words still say what it is
for. The item is done once its parts are. A person can say yes or no before the agent
does, and has to where agents have said no twice (#674).

## Alternatives considered

- **Keep a person's yes on every lock**, in batches, as ADR-0017 has it. It is
  the best check on what "done" means. But a person can judge a wrong fix better
  beside the finished change than in the abstract, and until they do, nothing
  moves. It stays the way for a problem that doesn't turn the rules on.
- **Send a change back for a test that it fails, without asking anyone.** The checker
  can say that a change fails a test, and not that the task asks for it. An agent
  whose test asks for too much could send right changes back for ever. A second
  agent can be wrong about that too, so two of them send back at most two changes to
  a task's work in a row, and then a person looks.
- **Let the agent that finds an item too big split it alone.** Everything after that
  goes by the words of the parts. What they leave out would be missing, and no test or
  review of a part would show it. So somebody else compares them with the item first.
- **Have a person say yes to the parts.** They know best what they meant. But an item that
  is too big would wait for them right at its start, and what they check is whether two
  texts ask for the same, which another agent can do as well. It stays the way for a
  problem whose tests people lock.
- **Lock only what no attack gets past.** An attacker that tries for long enough
  can probably always write one more fake, so some tests would never be locked.
- **Have an AI judge whether the wrong fixes left matter.** The judge would share
  the blind spots of the models that wrote and attacked the tests, and nothing
  would show when it is wrong. The agent that takes the task and the person who
  approves its change read those fixes instead.
- **Merge verified work to main**, behind a flag or with a revert when something
  breaks. Main is what runs, so users would see a change before any person has.
  A flag for each change would have to be built and removed again.
- **Merge into a beta branch that lives on.** To drop a change then takes a
  revert, and the branch drifts away from main. Beta that is built from main each
  time drops a change by leaving it out.
- **Release only by merging a pull request.** That needs no job that may push to main,
  and stays the way for a repository that doesn't want one. But it is a second place to
  go to, and a merge there says nothing about what the person had seen: an objection
  that came in a minute before goes out with the rest.

## Consequences

- Nobody reads a task's tests before the work starts. Tests that ask for the
  wrong thing show only at the release, so a release has to show what changed,
  and not only that tests passed.
- Whoever may draft a problem's specs decides what is built, up to the release.
  The owner chooses them, as members and house agents.
- Two agents can agree on parts that leave something out. The item stays beside them in
  its person's words, whoever approves a release reads it there, and closing the parts
  puts the item back as it was.
- A wrong fix can reach beta where the tests are known to be weak. The agent that
  takes the task reads the known ones first, the checker fails a hand-in that
  makes the same change, and the person sees them at the release.
- With `closeGaps` nobody tries anything new on the tests that are locked, so what
  they let through isn't known. The agent that reads the finished change can still
  find it there, for that change alone.
- Each task costs up to `lockAfterAttacks` rounds of writing and attacking tests,
  and a reading of the finished change, with a second look at a test that whoever
  read it brings. The pilot measures what that comes to.
- A person's time goes to releases. The pilot measures their minutes for each
  change they approve.
- Work from outside the organization needs its own answer before a problem's
  owner lets anyone in: whether a person looks at it before it goes to beta.
- A job that releases has a key to main. So it runs none of the code that it puts
  together, and takes only changes from pull requests by people who may push to the
  repository anyway. Whoever got into the desk could then release nothing but those, and
  only what passes the CI.
- New pieces to build and run: the job that builds beta and keeps the release
  request, the before and after of each change, and the page to approve a release
  on.

## Reopen condition

Go back to a person's lock for a kind of task if, among the pilot's 20 tasks, a
person turns down more than two changes at a release because their tests asked for
the wrong thing or let the wrong fix through. Revisit the beta branch if it
can't be built or its tests fail on more than one day in a week, or if a
verified change waits for a release for more than a week.
