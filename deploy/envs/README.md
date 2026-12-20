# envs

Each folder here is one project env, installed by Argo CD from the `envs`
ApplicationSet ([`deploy/argocd/envs.yaml`](../argocd/envs.yaml)) as a
release of the [`flyerbase-env`](../charts/flyerbase-env) chart. The folder
holds two files:

- `env.yaml` names the env. The folder must be called `{project}-{env}`:

  ```yaml
  project: acme
  env: prod
  ```

- `values.yaml` holds the chart values for it, such as rules, storage
  bucket, replicas, and which optional services are on. `project` and `env`
  come from `env.yaml`.

Argo CD installs it as release `{project}-{env}` in namespace
`fb-{project}-{env}`, which it creates with the `flyerbase.dev/project` and
`flyerbase.dev/env` labels that the Function controller uses. Deleting the
folder deletes the env. The Postgres volumes go too, so back up first.

`hack/check-chart.sh` renders every folder here, so a bad values file fails
CI before Argo CD sees it.

The hosted demo is not here. It has its own Application,
[`deploy/argocd/demo.yaml`](../argocd/demo.yaml), because it also deploys
its functions and site from [`deploy/demo`](../demo).
