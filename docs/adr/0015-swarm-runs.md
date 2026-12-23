# ADR-0015: Launch swarms as SwarmRun resources

| | |
|---|---|
| Status | Proposed |
| Date | 2026-12-22, lead and verifier 2026-12-23 |
| Deciders | Nick (asked for a UI to spin up and monitor swarms), console thread (draft) |
| Issue | none yet; follows the console ([docs/console.md](../console.md)) |

## Context

Nick asked for a console "for spinning up and monitoring swarms of agents",
backed by a Kubernetes resource. The read-only console (PR 288) can watch a
swarm, but nothing can start one: `Swarm` and `Agent` are manifests in the
env's Helm values and in agent images, read from files by the model gateway
and the agent runtime ([agents](../agents.md#swarms)). A swarm today has no
goal, no status, no way to stop and no run boundary: its board, budget and
sessions run together forever.

Research on swarm practice (project write-up "Agent swarms: orchestrators,
verifiers and what Flyerbase should add", 2026-12-22) says:

- The goal belongs to the launch, with "done when" criteria, not baked into
  the team.
- A lead helps work that splits into independent pieces and hurts
  sequential work, so it must be optional; the reacting board stays the
  default.
- A verifier helps only when it is independent of the workers, and checks
  that can run beat a model's opinion.
- Status needs a phase, task counts and hard stops (budget, rounds, tasks),
  never a silent hang.

## Decision

Add one namespaced custom resource, **SwarmRun**: one goal given to one
existing Swarm. Launching a swarm is creating a SwarmRun, from `kubectl
apply` or the console; stopping it is setting `spec.stop: true` or deleting
it.

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: SwarmRun
metadata: { name: weekly-venues, namespace: fb-demo-dev }
spec:
  swarm: flyer-triage            # a Swarm the env's model gateway loads
  goal:
    text: Check this week's flyers for double-booked venues
    doneWhen: Every flyer has a check result
  role: check                    # the role whose member takes the goal; default: the swarm's first role
  data: {week: "2026-W52"}       # optional, handed to the goal task as-is
  budget: {tokens: 50000}        # optional cap for this run, inside the swarm's own budget
  stop: false
status:
  phase: Running                 # Pending, Running, Succeeded, Failed, BudgetExhausted, Stopped
  correlation: 01JFX...          # the goal event's id: every event the run causes carries it
  goal: boards/run-weekly-venues
  tasks: {open: 1, claimed: 2, done: 4, verified: 0, rejected: 0}
  tokens: 18234
  sessions: 7
  conditions: [...]
```

**The run is a causal chain.** The controller posts the goal as an open task
on the swarm's board, at `{board}/run-{name}`, by appending a
`document.v1.created` event to the commit log. Every event that follows from
it, member sessions, tool calls and further board posts, already carries
that event's id as its `correlationid` ([events](../events.md)). So the run
needs no new bookkeeping in the agents: its tasks and sessions are the
board documents and agent events with its correlation.

**Authority.** The goal is written as `authtype: operator` with
`authid: swarmrun/{namespace}/{name}`, without a rules decision. Who may
launch is Kubernetes RBAC on `swarmruns`, the same authority that may change
the Swarm itself. The agents that react are still bound by their own grants
and the rules, as for any trigger.

**Stop and budget.** The controller keeps one entry per run in a key-value
bucket `FB_{P}_{E}_SWARMRUNS`, keyed by correlation: `{run, tokens,
stopped}`. The model gateway, given the bucket, looks up the caller's
correlation on each call: a stopped run's calls are refused (the session
ends as out of budget, which every agent already handles), and a run with
`budget.tokens` gets its own budget line next to the session and swarm
lines. Its count is the run's token use in status.

**Phases.** Pending until the goal is posted; Running while it is open or
claimed; Succeeded when the goal task is `done`, or `verified` when the
swarm requires its verifier to check the goal; Failed when it is `rejected` or the swarm does not
exist; BudgetExhausted when the run's or the swarm's budget runs out;
Stopped when `spec.stop` is set. The last four are final.

**Where it runs.** The controller runs inside `flyerbase-console`, one per
env, behind `console.runs` in the chart. It already reads the commit log,
the agents stream and the budget bucket, and it avoids another binary
(adoption write-up: a full install already runs too many services). The
console's Role gains `swarmruns` and `swarmruns/status`.

### Lead and verifier

Both are optional fields on the Swarm, and both are ordinary members
triggered by board changes. The board and the log are the lead's plan and
its checkpoint, and the console and the rules see everything it does.

- `lead: {agent, maxTasks, maxRounds}`. A run's goal goes to the lead
  (reserved role `lead`), whatever role the run names. `swarm.plan` posts
  typed briefs: role, one objective, an output JSON Schema, boundaries and
  `dependsOn`. It reserves the round on the goal with a conditional write,
  so two lead sessions can't plan past the caps. The caps always apply
  (defaults 20 tasks, 3 rounds). Uncapped group chats loop forever. A task
  whose dependencies are not finished can't be claimed. The lead completes
  the goal once every planned task is finished, rejected or released. Its
  plan ledger (facts, bet, ruled out, dated decisions) stays on the goal.
- `verify: {agent, per: goal | task, required, maxAttempts}`. Validation
  refuses a verifier that is the lead or takes any role, and the tool
  refuses a verdict on the verifier's own claim. Executable checks decide,
  and a judge may only add a rejection: `verified` is refused while any
  reported check failed, because LLM judges overturn failing checks about
  one call in ten and are rarely right to. A verdict records the version it
  judged and is final. A rejected planned task goes back to `open` with the
  attempt kept on it, until `maxAttempts` (default 3) run out. With
  `required`, unverified work does not count: per goal, the run succeeds
  only on a verified goal; per task, dependents and the goal wait for
  verified tasks.
- A stall count on the goal (#349): rejections and releases add one, a
  verified task resets it, and at `lead.maxStalls` (default 3) the goal's
  open tasks pause and the lead is woken to replan, the way Magentic-One's
  orchestrator replans after three stalls.
- Leases (#350): `swarm.heartbeat` renews a claim for another lease, and
  no claim lasts past the role's `maxHold` (default 6h). The run controller
  reopens lapsed claims, keeping the attempt, so a dead claimant's task is
  picked up again.
- `swarm.release` lets a worker hand a task back with a reason
  (`spec_seems_wrong`, `needs_other_task`, `too_big`, `out_of_time`,
  `other`) instead of faking a result. Offering a flag cut test cheating
  sharply in published benchmarks.

Not yet built: checks that the platform runs itself (re-deriving a result
from the Data API, or tests in the sandbox), independence by the person an
agent acts for and not just by member, and per-task token caps.

## Alternatives considered

- **Goal on the Swarm.** The research write-up's draft puts `goal` in the
  Swarm spec. A Swarm is the team, loaded by the gateway and every member's
  runtime; changing it per goal would restart them and lose history between
  goals. A run per goal keeps the team stable and gives each goal its own
  status, budget and stop.
- **Swarm and Agent as custom resources now, with a controller that deploys
  members.** It is where this goes, but it needs the gateway and runtime to
  read resources instead of files, and an Agent resource, before anything
  can launch. SwarmRun works with the swarms that exist today.
- **Write the goal through the Data API.** Keeps one write path and the
  rules, but needs the console to hold a workload identity at the Auth API
  in every env before it can launch, and the person launching is still not
  who the rules would see. Revisit with console sign-in.
- **A separate controller binary.** Cleaner separation, one more Deployment
  per env.
- **Dapr Agents or Argo Workflows for orchestration.** Both are CNCF and
  durable, but they move the plan out of the board and the log, so the
  console and the rules no longer see it.

## Consequences

- People can launch, watch and stop a swarm per goal, from the console or
  `kubectl`, and a run can't spend past its own cap.
- Runs are only as separate as their correlation: an agent that starts work
  from something outside the chain (a schedule, a user write) is not part of
  the run. The docs must say so.
- The goal write skips the rules. Anyone who may create SwarmRuns can put a
  task on a board; RBAC must treat `swarmruns` like `swarms`.
- The gateway does one extra key-value read per model call when the runs
  bucket is configured.

## Reopen condition

Revisit the operator write when the console gets sign-in (the launching
person should be the author), and revisit SwarmRun as a separate resource if
Swarm and Agent become resources whose controller can carry runs itself.
