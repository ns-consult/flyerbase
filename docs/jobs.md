# Jobs

A function answers within [10 minutes](functions.md#timeouts). A job is for work that takes
longer: an export, an import, an hour with a model. It is a container that runs to its end,
for up to a day. Server code starts a run, can watch and cancel it, and gets an event when
the run has ended. On Google Cloud this would be a Cloud Run job.

## Switch it on

Jobs are off until all three are done:

1. The cluster has the kinds `BatchJob` and `BatchRun`. `kubectl apply --server-side -k
   deploy/functions` brings them with the Function controller. If you add the kinds to a
   cluster whose controller runs already, restart the controller.
2. The environment's chart has `jobs.enabled: true`. It needs the dispatcher.
3. The [rules](rules.md#jobs) say who may start, read and cancel runs. Without a rule, every
   call is refused.

## Declare a job

```yaml
apiVersion: flyerbase.dev/v1alpha1
kind: BatchJob
metadata:
  name: export                  # at most 50 characters
  namespace: fb-demo-dev
spec:
  image: ghcr.io/acme/export@sha256:...
  args: ["-format=csv"]
  env:
    - name: BUCKET
      value: exports
  serviceAccountName: export    # its identity, as for a function
  resources:
    limits: {memory: 2Gi}
  timeout: 6h                   # 1 hour if you leave it out, 24 hours at most
  retries: 1                    # none if you leave it out, 10 at most
```

This starts nothing. A change counts for the runs that start after it.

The container finds in its environment:

| Variable | What |
|---|---|
| `FLYERBASE_RUN` | The run's id |
| `FLYERBASE_RUN_DATA` | The JSON that the run was started with, or nothing |
| `FLYERBASE_JOB`, `FLYERBASE_PROJECT`, `FLYERBASE_ENV` | Where it is |
| `FLYERBASE_SA_TOKEN_FILE` | A token to [exchange at the Auth API](auth-api.md), as in a function |

Status 0 means that all went well. Any other status is a failure, and starts the container
again if there are `retries` left. **A run can begin more than once**: with `retries`, or
when its machine is lost and there are some left. Have it note how far it got, or do the same
work again without harm.

## Start, watch and cancel a run

```http
POST /v1/jobs/export/runs
{"id": "2026-12", "data": {"month": 12}}
```

The answer is the run, with status 201:

```json
{"job": "export", "id": "2026-12", "state": "pending", "createdAt": "2026-12-31T10:28:00Z"}
```

- **`id`** is yours to choose: up to 128 letters, digits, `-` and `_`. A second start with the
  same id starts nothing and gets the run that is there, with status 200. So a function that
  starts a job for an event uses the event's `ce-id` as the id, and an event that is
  delivered twice makes one run. Without an id, each call starts a run.
- **`data`** is any JSON up to 32 KB. Put more into a document or a file, and its name here.

`GET /v1/jobs/export/runs/2026-12` reads the run, and
`POST /v1/jobs/export/runs/2026-12/cancel` stops it. The states:

| State | Means |
|---|---|
| `pending` | It waits for a place in the cluster, or for its next try |
| `running` | Its container runs |
| `succeeded` | The container ended with status 0 |
| `failed` | It ended otherwise and no try is left, or it couldn't start. `reason` says why |
| `timedOut` | It took longer than `timeout`, and was stopped |
| `canceled` | It was stopped as you asked |

A canceled run gets SIGTERM and 30 seconds to end. Until its container is gone, its state
stays as it was, with `cancelRequested`. So `canceled` means that nothing of it runs any
more. A run that has ended by then keeps the state it ended with.

A run can be read, and its id is taken, for 30 days after its last change.

## When a run has ended

Every end is an event, `dev.flyerbase.job.v1.finished`, whichever way the run ended:

```json
{"job": "export", "run": "2026-12", "state": "succeeded",
 "createdAt": "2026-12-31T10:28:00Z", "startedAt": "2026-12-31T10:28:04Z", "endedAt": "2026-12-31T12:10:31Z"}
```

A function gets it with a trigger on the job, and delivery works
[as for any event](functions.md#response):

```yaml
trigger:
  job:
    name: export
```

## Limits

- `timeout` counts from when the cluster takes the run up, which is `startedAt`. It includes the wait for a machine
  and all tries.
- A job has no limit of its own for how many runs go at once. The namespace's quota has the
  last word: a run that would go past the number of Kubernetes Jobs it allows fails, and one
  whose container finds no place waits, until its `timeout`.
- Each run has its container's logs in the cluster for a day after its end:
  `kubectl logs -l flyerbase.dev/job=export`.
- A run can't be paused, and it keeps nothing when it is started again. For work in many steps
  that must go on where it stopped, write each step's result to a document, or use a
  [task queue](functions.md#task-queues) with one task per step.
- A job's image is one that you build. [Building from source](functions.md#from-source) is for
  functions only.
- `flyerbase-emulator` takes the declaration of a trigger, but runs no jobs.

## How it works

The Data API writes each run into a NATS key-value bucket, `FB_{P}_{E}_RUNS`, and never talks to
the cluster. The dispatcher reads the bucket and makes a `BatchRun` of each run, which is all
that it may do in the cluster. The Function controller makes a Kubernetes Job of that, with the
job's declaration as it is then. The dispatcher writes back how the run goes, and publishes its
end to the stream `FB_{P}_{E}_JOBS`. Each of these steps can be done again, by another replica
or after a restart, without a second run or a second event.

If somebody deletes a `BatchRun` by hand, its container is stopped and the run has failed.
