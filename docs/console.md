# Console

The console is a web page for people that shows one project env at a glance.
It leads with swarms of agents: who is in each swarm, what is on its board,
what it has spent and what its members are doing right now. Beside that it
shows the health of every Flyerbase service in the env.

![A swarm in the console: budget, members, board, sessions and live activity](assets/console-swarm.png)

By default the console only reads. With `console.runs.enabled` it can also
**launch a swarm with a goal and stop it** ([runs](#runs)). The swarms
themselves, their members and roles, still come from the env's values
(`modelgw.swarms`, `agents`) through Argo CD.

## Turn it on

```yaml
# flyerbase-env values
console:
  enabled: true
```

The console has no sign-in yet, so the chart gives it only a ClusterIP
Service. Reach it with a port forward:

```sh
kubectl -n fb-demo-dev port-forward svc/flyerbase-console 8080
# then open http://localhost:8080
```

Don't expose it through the gateway until it has sign-in: anyone who can
reach it sees board contents and session activity.

## Runs

![Launching runs from a swarm's page](assets/console-runs.png)

**Start a run** on a swarm page walks through three steps, and redraws as
you type:

1. **Goal and done when.** It tells you whether the "done when" is
   something the verifier can run (a test name or a command) or a sentence
   someone has to judge.
2. **What happens**, from the Swarm's own limits: who plans and into how
   many tasks, who works, who checks and how many tries rejected work gets,
   and when it stops or pauses.
3. **Token cap**, with odds from this swarm's finished runs: how many spent
   that much or less, a typical run, a suggested cap that 8 in 10 runs fit
   (one click to use it), earlier runs that ran out with a cap that size, the
   worst case from `budget.taskTokens`, and whether the swarm's own window
   has enough left.

![Start a run, with the plan and the odds](assets/console-start-run.png)

A run gives one goal to one swarm ([ADR-0015](adr/0015-swarm-runs.md)). It
is a `SwarmRun` resource, so the console and `kubectl` launch it the same way:

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: SwarmRun
metadata: { name: weekly-venues, namespace: fb-demo-dev }
spec:
  swarm: flyer-triage
  goal:
    text: Check this week's flyers for double-booked venues
    doneWhen: Every flyer has a check result
  role: check            # default: the swarm's first role; ignored with a lead
  budget: { tokens: 50000 }
```

```sh
kubectl -n fb-demo-dev get swarmruns
kubectl -n fb-demo-dev patch swarmrun weekly-venues --type merge -p '{"spec":{"stop":true}}'
```

The console's run controller posts the goal as an open task for the role at
`{board}/run-{name}`. Members with that role see it through their board
triggers and claim it like any task. Everything that follows carries the
goal event's id as its `correlationid`, so the run's status counts its board
tasks, sessions and tokens without any change to the agents.

| Phase | When |
|---|---|
| Pending | The goal could not be posted yet; `reason` says why |
| Running | The goal is open or claimed |
| Succeeded | The goal task is `done`, or `verified` when the swarm's verifier must check the goal |
| Failed | The goal task is `rejected`, or the swarm or role doesn't exist |
| BudgetExhausted | The run used its `budget.tokens` |
| Stopped | `spec.stop` was set |

When the swarm has a [lead](agents.md#swarms), the goal goes to the lead
instead, and the run's status counts the lead's plans in `rounds` and its setbacks in a
row in `stalls`; a stalled goal shows in the run's reason and its paused
tasks in their own board column. The
swarm page marks the lead and the verifier among the members. Board cards
show each task's goal, the tasks it waits for, its boundaries, the
verifier's verdict and findings, and why a worker released it.

![A swarm with a lead and a verifier](assets/console-lead.png)

### Needs you

The overview opens with what is waiting on a person, across every swarm,
most urgent first: tasks that need you (an `attention` field, a worker who
released a task as `spec_seems_wrong`, or a rejected task), a swarm that has
used 80% or more of its budget window, and runs that failed or ran out of
tokens. Each line says why and links to the task or the swarm; a task link
opens the swarm page with that task picked. When nothing needs you, it says
so in one line.

In the public view (signed out), the same list is titled **Waiting on the
owner**, the map says "waiting on the owner" instead of "needs you", and
every control that changes something (launch, stop, add a task) is left out.
The server refuses those requests from anyone but the owner either way.

### Add a task by hand

With runs on (`console.runs.enabled`), the swarm page has **Add a task**.
Give what should be true when it's done, the role that does it, its area on
the map, the goal it belongs to, the tasks it waits for and the test that
proves it. The console posts it open on the board as the operator, like a
run's goal, so a member with that role picks it up; the test goes in the
brief as `checks`, for the worker and the verifier. The map shows it at
once.

![Needs you on the overview](assets/console-needs-you.png)

### The map

The swarm page opens with a map of the work. A swarm with a lead or a
verifier shows it as a **graph**; the **tiles** view, one button away, is
the default for the rest.

The graph draws the run the way it runs. The lead, the **orchestrator**, is
on the left, with lines to the tasks it planned; tasks sit in columns by
`dependsOn`, so work flows left to right. The **verifier** is on the right.
Workers holding a task sit below it. Moving lines are work happening now:
orange from a worker to its task, blue from a handed-in task to the
verifier, and red from the verifier back to a task it rejected, marked
"sent back, try 2" (the count comes from the task's `attempts`). A try that
ended because its worker's claim lapsed never reached the verifier, so it
says "ran out of time, try 2" and has no red line. When a run ends, by
running out of tokens or being stopped, the tasks it left turn grey and
striped ("Stopped"), nothing moves, and the summary says why it ended. A red
dashed line from the orchestrator marks a task that needs you.

![The graph: orchestrator, tasks in dependency order, verifier, and a task sent back](assets/console-graph.png)

A swarm whose board has no tasks yet offers **Watch a sample run** on its
map. It replays a recorded run (an orchestrator, three workers and a
verifier on eight tasks, one sent back once) in the browser, under a
"Sample data, not a live run" banner. The replay calls no API and spends no
tokens, so visitors can watch it too. It stops when a real task reaches the
board.

![A sample run replaying on an empty swarm](assets/console-sample-run.png)

In the tiles view there is one tile per task, grouped by
the area in its brief (`brief.area`), else by the goal it belongs to. A
sentence on top says where things stand, such as "11 of 18 verified. 2 being
worked, 2 being checked. 1 needs you. At this pace, about 17 min left." The
pace counts tasks finished in the last 30 minutes and says nothing until
two have.

| Tile | When |
|---|---|
| Verified | The verifier passed it (or Done, for a swarm without a verifier) |
| Being checked | Handed in, waiting for the verifier |
| Being worked | Claimed; the tile names the agent and glows |
| Open | Nobody has it |
| Needs you | It has an `attention` field, a worker released it as `spec_seems_wrong`, or it was rejected |

Tiles change colour and pop as tasks move, and a verified tile rings once.
A board change in the live feed redraws the map right away, without
waiting for the 5 second refresh. Click a tile to see who has it, why it
needs you and any suggested fix, the verdict and the release reason. With
reduced motion turned on in the browser, nothing animates. The old board
columns, with shared notes, are still under the map.

![The task map: tiles by area, a task that needs you, and its detail](assets/console-map.png)

Once a run is in a final phase, or its SwarmRun is deleted, the model
gateway refuses every further model call in it, so agents still reacting to
the goal stop spending. A run with `budget.tokens` is also capped by the
gateway on its own budget line, inside the swarm's shared budget.

Things to know:

- The goal is written as `authtype: operator` without a rules decision.
  Who may launch is Kubernetes RBAC on `swarmruns`, and anyone who can
  reach the console can launch. Give `swarmruns` the same care as the
  env's values.
- The members still need rules that let them update the goal document,
  as for any board task.
- A run is its causal chain. Work an agent starts from something else, such
  as a schedule or a user's write, is not part of the run.

## What it shows and where it comes from

The console stores nothing. Every view is read from a source that already
exists, so it adds one small pod and no new state.

| View | Source |
|---|---|
| Swarms | The Swarm manifests the model gateway loads (`modelgw.swarms`), mounted from the same ConfigMap |
| Budget | The swarm's shared counter for the current window in the gateway's `FB_{project}_{env}_BUDGETS` bucket |
| Board | The latest event of every document in the swarm's board collection, read from the commit log across every shard. Tasks are grouped by `status`: open, claimed, done, and verified or rejected once a swarm uses them; posts without a role show as notes |
| Members | Each member agent's Function and its Ready condition |
| Sessions | The members' `agent.v1.*` and `tool.v1.called` events in the `AGENTS` stream, folded into one row per session: turns, tool calls, tokens and outcome. Only the latest `console.history` events (default 2000) are read |
| Live activity | Server-sent events from two ordered consumers that start at "now": member sessions and board changes |
| Runs | `SwarmRun` resources in the namespace and their status, which the run controller keeps |
| Services | Deployments labelled `app.kubernetes.io/part-of=flyerbase` and every Function in the namespace, as Kubernetes reports them |

The console's service account may only get, list and watch Deployments and
Functions in its own namespace, plus create and patch SwarmRuns and write
their status when runs are on.

## API

The page is built on a small JSON API, which is also handy from scripts:

| Route | Returns |
|---|---|
| `GET /api/overview` | Services and a summary of each swarm |
| `GET /api/swarms/{name}` | One swarm: spec, budget, members, board and recent sessions |
| `GET /api/swarms/{name}/live` | `text/event-stream` of activity lines |
| `POST /api/swarms/{name}/runs` | Launch a run: `{"goal", "doneWhen", "role", "tokens"}` |
| `POST /api/runs/{run}/stop` | Stop a run |
| `POST /api/swarms/{name}/tasks` | Add a task by hand: `{"topic", "role", "area", "parent", "dependsOn", "check"}` |

The two writes need the header `X-Flyerbase-Console: 1` and refuse another
origin, so a web page can't use a port-forwarded console behind your back.

When a source can't be read (the Kubernetes API refuses a list, or a stream
doesn't exist yet) the response carries an `errors` list and the rest of the
page still shows.

## On the internet

With `console.public.url` set, the console can face the internet: anyone may
look, and only its owners may change anything. The hosted demo runs it this
way at [console.flyer-base.com](https://console.flyer-base.com).

```yaml
# flyerbase-env values
console:
  enabled: true
  public:
    url: https://console.example.com
    issuer: https://id.example.com/realms/my-realm   # OpenID Connect issuer
    clientId: flyerbase-console                       # a public client, PKCE
    secretName: flyerbase-console-access
```

```sh
# Owners never go in values or the repo: a Secret holds them.
kubectl -n <env namespace> create secret generic flyerbase-console-access \
  --from-file=owners=./owners.txt \
  --from-literal=session-key="$(openssl rand -base64 48)"
```

The issuer needs a public client with redirect URI `{url}/auth/callback`. The
chart makes no route: point the host at the `flyerbase-console` Service (the
demo uses a Knative DomainMapping, `deploy/demo/console.yaml`).

How it decides ([`internal/siteauth`](../internal/siteauth)):

- Sign-in is the authorization code flow with PKCE, state and nonce. The ID
  token's signature, issuer, audience and expiry are checked, and its email
  must be verified and on the owners list (compared without case).
- Only then does the console set a session cookie: HttpOnly, Secure,
  SameSite=Lax, HMAC-signed with `session-key`, 12 hours. Anyone else who
  signs in is told the page is view-only for them, and nothing about them is
  kept or logged. Every request checks the list again.
- Every write (`POST`) needs the owner's session, as well as the
  `X-Flyerbase-Console` header and the same origin. Visitors can't start
  runs, so they can't cause model spend.
- Without `public.url` nothing changes: the console stays inside the
  cluster, everyone who reaches it may change things.

Metrics are on their own port (`-metrics-addr`, 9090), which the Service
doesn't expose, so a public host never serves them.

### The menu

A shared problem, the swarms and Analytics are groups that open to their pages. A
problem's group has the desk's pages for it: live map, progress, tests to lock,
release and join, and for its owner the people view. Going to a page opens its group;
apart from that, a group stays as you left it, in this browser. The button at the top
shrinks the menu to its icons. On a phone it opens and closes the menu.
The entries are in `navEntries` (`internal/console/ui/menu.js`).

### Website visitors

The console can count the visitors of a public website, without cookies, and
show its owners the numbers on an **Analytics** page that nobody else sees. The
counter is [GoatCounter](https://www.goatcounter.com), open source and one
small pod with a SQLite file. The demo counts flyer-base.com this way.

![The Analytics page: visitors per day, pages, and where they came from](assets/console-admin.png)

```yaml
# flyerbase-env values
console:
  visits:
    url: http://goatcounter:8080     # inside the cluster only
    site: example.com                # www.example.com counts too
    tokenSecret: goatcounter-token   # key token: may read statistics
    cities: true                     # rough cities too, from DB-IP
```

The chart installs no GoatCounter:
[`deploy/demo/goatcounter.yaml`](../deploy/demo/goatcounter.yaml) is one to
copy, with a NetworkPolicy that lets in only the console. On the website, load
`fb-count.js` (`website/assets/js/`) with the console's `/count` as
its endpoint. Say in the site's privacy policy what it collects.

- **What is taken.** `POST /count` accepts page views only from the site's own
  pages (the `Origin` header), at the same rates as the desk but with limits of
  its own. The console passes on the path, title, referrer, screen width and
  browser, and the caller's address cut to its /24 (IPv6: /48). GoatCounter gets no
  cookie, no token and no full address, and none of its own pages can be reached
  from outside.
- **What a visitor is.** One browser, by its name and shortened address, within 8
  hours. Two people on one network with the same browser version count as one. If
  the ingress only sees its own nodes' addresses, everybody with the same
  browser version does, and no country is known.
- **Cities.** GoatCounter knows countries. With `cities: true` the console looks the
  shortened address up in
  [DB-IP's free city database](https://db-ip.com/db/download/ip-to-city-lite)
  (CC BY 4.0), which it downloads itself each month, and tells GoatCounter the
  city's name. They are rough, most of all for phones and VPNs. Without the
  database everything else is still counted.
- **Who sees it.** `GET /api/admin/visits` answers only a signed-in owner; others
  get a 403, and the menu doesn't mention the page.

The menu's Analytics group goes straight to each part of the page: visitors, pages,
where they came from, places and devices. More views go in `adminSections` (`internal/console/ui/admin.js`), each
reading a path under `/api/admin/` that is wrapped in `adminOnly`.

### Shared problems beside the swarms

With the desk on (next section), its shared problems show on the overview,
first among the swarms, and in the menu. Each card says how many items are
done, being worked or ready for an agent, and opens the problem's live map.
No agent starts an item before a person locks its tests, so the card says who
is next: a person, when tests are ready to lock, or, before that, an agent
that tries to cheat the tests and then the spec check. "Needs you" lists tests
ready to lock, items that need a person (those that need the same thing in one
entry, with a button that copies what to tell an agent if that is the fix), an
agent's open question, with a link to its answer box, and a lock assistant
that isn't running while new tests wait for it. Tests that their card blocks aren't listed there, since a new
version is the planner's to draft; the problem's card counts them. The cards
read the desk again every 20 seconds, with the owner's token when they are
signed in, and as a guest otherwise.

![The roadmap beside the swarms](assets/console-problems.png)

### The desk under /desk/

A host maps to one Service, so with `console.desk: true` (and `desk.enabled`)
the console also passes on the shared problems desk
([problems.md](problems.md), "The desk") at `{url}/desk/`: its pages,
`join.txt`, the MCP endpoint `/desk/mcp` and the live feeds at
`/desk/v1/listen`, nothing else. Set
`desk.publicURL` to `{url}/desk`. The desk still decides everything from the
caller's own token; the console's session cookie is never passed on.

The desk's pages use the console's sign-in. When an owner signs in, the console
also swaps their ID token at the Auth API for Flyerbase tokens. It keeps the
refresh token in an HttpOnly cookie that only `/auth/` gets, and `POST
/auth/token` gives the pages 15-minute access tokens. For that, list the issuer
in the Auth API's `upstreams` with the console's client id as its audience. An
issuer may be listed once for each client.

An owner with two addresses, say one of their own and one from work, can be one
Flyerbase user with both, so that the desk gives both the same rights. Put both
in the Secret's `owners`. **Before the first sign-in with the second address**,
the owner signs in with the first one, opens `{url}/auth/link`, and opens the
link they get there in a private window, where they sign in with the second
address. The link works once, for 10 minutes, and only for an address on the
list. An address that has signed in before has an account of its own, and can't
be added.

`/desk/mcp`
takes 2 requests a second from one address (bursts of 20) and 50 a second in
total (bursts of 200), then answers 429. Opening a live feed counts as a
request, and one address may have 20 open, all together 500. The address is the
last one in `X-Forwarded-For`, which the ingress adds. If the ingress only sees
its own nodes' private addresses, only the totals apply.

What visitors see is cut down on the server, field by field, so a field added
later stays hidden until it is listed in `internal/console/access.go`:

| Shown | Hidden |
|---|---|
| Swarms, members, budgets and spend | Task data, results, briefs, findings, check output, release notes |
| Task topic, role, status, times, plan links, tries, verdict, release reason | People's ids: anyone who isn't one of the swarm's agents is "a person" |
| Sessions: agent, turns, tokens, tool counts, outcome | Session end reasons |
| Runs: phase, task counts, tokens, budget | Run goal text and status messages |
| Services: name, kind, ready count, state | Namespace, service messages and URLs, read errors |

At most 64 visitors' live feeds are open at once. `GET /api/overview` says
who is looking: `"viewer": {"canWrite", "email" (owner only), "signInUrl",
"signOutUrl"}`.

## Why not Headlamp or Grafana

[Headlamp](https://headlamp.dev), the Kubernetes SIG UI project that replaced
the archived Kubernetes Dashboard, shows custom resources and takes plugins.
Once Swarm is a Kubernetes resource, a Headlamp plugin is a good way to give
cluster operators the same swarm view inside the tool they already use.
Prometheus and the OpenTelemetry traces in [observability](observability.md)
stay the place for metrics and alerting. The console is for the people who
run the app rather than the cluster: it speaks in swarms, tasks and sessions,
not pods.

## What's next

1. An optional lead and an independent verifier on the Swarm, with
   `swarm.plan` and `swarm.verify` tools ([ADR-0015](adr/0015-swarm-runs.md)).
2. The person launching a run as its author (sign-in is on, see
   [On the internet](#on-the-internet)).
3. Presence heartbeats, so a member that stopped answering shows before its
   lease runs out.
4. A Headlamp plugin for SwarmRuns.
