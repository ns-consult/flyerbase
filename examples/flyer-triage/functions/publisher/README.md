# Flyer publisher

Plain code, not an agent, in TypeScript. It publishes an event document by
setting `published` and `publishedAt`, the only fields Cedar rule
[`04-publish.cedar`](../../rules/04-publish.cedar) lets the `publisher` role
write.

| Trigger | When it publishes |
|---|---|
| `document.v1.updated` on `events/{id}` | The checker set `status` to `ok`. |
| `approval.v1.granted` on `approvals/{id}` | A person approved a `flagged` event. The write carries `Ce-Approvalid`, which the rule checks names a granted approval for that very event. |

Every write passes the trigger's causality headers (`Ce-Correlationid`,
`Ce-Causationid`, `Ce-Hops`, `Ce-Taint`, `Ce-Approvalid`), so the
`document.v1.updated` it causes joins the upload's chain, and an audit can
walk from the flyer to the post.

Delivery is at least once, so the handler is idempotent. An event already
published is left alone, which also covers the update its own write
triggers. `publishedAt` is the trigger's time, so a retry writes the same
values, and the optional webhook (`PUBLISH_WEBHOOK_URL`) gets the trigger id
as its `Idempotency-Key`. A 403 from the Data API dead-letters the event,
since retrying won't change the rules' answer; other failures retry.

## Run

| Variable | Meaning |
|---|---|
| `FLYERBASE_DATA_URL` | Data API base URL. Run it with `-approvals approvals`. |
| `FLYERBASE_AUTH_URL` | Auth API base URL, for exchanging the service account token. |
| `FLYERBASE_SA_TOKEN_FILE` | Service account token projected with audience `flyerbase-auth`. Default `/var/run/secrets/flyerbase/token`. |
| `FLYERBASE_TOKEN` | A fixed token instead, for local runs. |
| `PUBLISH_WEBHOOK_URL` | Optional: where to POST each published event. |

Register the workload with the Auth API so its token has the `publisher`
role:

```json
{"workloads": [{"name": "publisher", "workload": "system:serviceaccount:fb-demo-dev:publisher", "roles": ["publisher"]}]}
```

[`function.yaml`](function.yaml) deploys it from source as two `Function`
resources, one per trigger, which the Function controller builds with Cloud
Native Buildpacks (`BP_NODE_RUN_SCRIPTS=build` compiles the TypeScript). The
[`Dockerfile`](Dockerfile) builds the same image by hand for `spec.image`.

```sh
npm ci && npm test
```

The same trigger contract in Go and Python is in the
[function templates](../../../../templates/functions).
