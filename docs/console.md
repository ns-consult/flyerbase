# Console

The console is a web page for people that shows one project env at a glance.
It leads with swarms of agents: who is in each swarm, what is on its board,
what it has spent and what its members are doing right now. Beside that it
shows the health of every Flyerbase service in the env.

![A swarm in the console: budget, members, board, sessions and live activity](assets/console-swarm.png)

This first version is **read-only**. Starting and stopping swarms from the
console needs Swarm to become a Kubernetes resource with a controller, which
is the next step. Until then, change swarms through the env's values
(`modelgw.swarms`, `agents`) and Argo CD.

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
| Services | Deployments labelled `app.kubernetes.io/part-of=flyerbase` and every Function in the namespace, as Kubernetes reports them |

The console's service account may only get, list and watch Deployments and
Functions in its own namespace.

## API

The page is built on a small JSON API, which is also handy from scripts:

| Route | Returns |
|---|---|
| `GET /api/overview` | Services and a summary of each swarm |
| `GET /api/swarms/{name}` | One swarm: spec, budget, members, board and recent sessions |
| `GET /api/swarms/{name}/live` | `text/event-stream` of activity lines |

When a source can't be read (the Kubernetes API refuses a list, or a stream
doesn't exist yet) the response carries an `errors` list and the rest of the
page still shows.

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

1. Swarm as a Kubernetes resource and a controller that runs its members, so
   the console (and `kubectl apply`) can launch a swarm with a goal, and stop
   it.
2. Sign-in through the Auth API, so the console can be exposed and can write.
3. Presence heartbeats, so a member that stopped answering shows before its
   lease runs out.
