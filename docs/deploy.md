# Deploy an app

One command takes an app's indexes, rules, functions and sites to an environment, from your
machine or from CI. It ends with a report of what changed.

Say in `flyerbase.yaml` where the parts are. Each may be left out:

```yaml
rules: rules                      # a directory: a Cedar ruleset, or what `flyerbase rules import` wrote
indexes: firestore.indexes.json
functions:
  codebase: shop
  files: [functions]              # Function resources: files, or directories of them
  env: .env                       # variables for all of them, and .env.prod for prod
  prune: true                     # delete the codebase's functions that the files don't have
sites:
  www: {dir: dist, config: firebase.json}
```

```sh
flyerbase deploy -project shop -env prod -url https://api.shop.example
```

```text
PART                 STATE      DETAIL
indexes              unchanged
rules                changed
function nightly     unchanged
function on-order    changed
site www             changed    release 3f1c9a...

shop-prod runs all of this now
```

- **Checked first.** The command reads every part, and asks the cluster and the deploy API what
  would change. If one part isn't right, nothing changes. `-dry-run` stops there.
- **In order, and each until it is live.** First the indexes: every replica of the Data API has
  read the file and the indexes are ready. Then the rules: every replica enforces them. Then
  the functions, until they are ready, and the sites. So code that needs a new index gets no
  traffic before the index can be used.
- **After a failure** the later parts aren't started, and the report says so. What was live
  before stays. Run the same command again: what is done already counts as unchanged.
- **A warning** names each rewrite of a site that leads to a function which neither the
  environment nor the app has. The deploy goes on: the function may come another way.
- **The status** is 0 only if all of the app is live. A second run with the same files changes
  nothing and says so.
- `-timeout` is how long each part may take, 10 minutes by default. Give more for a new index on a large
  collection.

Two parts are the environment's and not the app's: which entity type each collection has
(`data.types` in the chart), and the services' settings. Imported Firestore rules carry their
types with them.

## The report

`-json` prints it for a pipeline, and the progress goes to standard error:

```json
{
  "project": "shop",
  "environment": "prod",
  "live": false,
  "parts": [
    {"kind": "indexes", "state": "unchanged"},
    {"kind": "rules", "state": "changed"},
    {"kind": "function", "name": "on-order", "state": "failed", "message": "deployed, but not ready after 10m0s: ..."},
    {"kind": "site", "name": "www", "state": "not started"}
  ]
}
```

`warnings` is there too if there are any, a list of texts.
`state` is `changed`, `unchanged`, `failed` or `not started`. With `-dry-run`, `changed` is what
would change, and `live` stays false.

## From CI

In GitHub Actions, with a cluster on Google Cloud:

```yaml
jobs:
  deploy:
    runs-on: ubuntu-latest
    environment: production
    permissions:
      contents: read
      id-token: write   # for the cluster and for the deploy API
    steps:
      - uses: actions/checkout@v6
      - run: npm ci && npm run build
      - uses: google-github-actions/auth@v3
        with: {workload_identity_provider: "...", service_account: "..."}
      - uses: google-github-actions/get-gke-credentials@v3
        with: {cluster_name: "...", location: "..."}
      - run: flyerbase deploy -project shop -env prod -namespace fb-shop-prod -url https://api.shop.example -json > report.json
```

Rules, indexes and functions go through the Kubernetes API with the job's kubeconfig. Sites go
through the [deploy API](hosting.md#deploying-from-ci) with the job's own identity token, so the
Auth API's config must allow it `hosting:www`. In the environment's namespace the job needs:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: deploy-app
  namespace: fb-shop-prod
rules:
  - apiGroups: [flyerbase.dev]
    resources: [functions]
    verbs: [get, list, create, update, delete]
  - apiGroups: [""]
    resources: [configmaps]
    resourceNames: [flyerbase-project-rules, flyerbase-project-indexes]
    verbs: [get, update]
  - apiGroups: [apps]
    resources: [deployments]
    resourceNames: [flyerbase-data, flyerbase-rules]
    verbs: [get]
  - apiGroups: [""]
    resources: [services]   # for the warning about rewrites
    verbs: [get]
  - apiGroups: [""]
    resources: [pods]
    verbs: [list]
  - apiGroups: [""]
    resources: [pods/portforward]
    verbs: [create]
```

To hear before the deploy of a [secret](functions.md#secrets) that isn't set, the job would also have to `get`
the Secret `{codebase}-secrets`, and so could read its values. Without that right it goes ahead, and the function
that lacks the secret doesn't get ready.

Whoever has this decides who may read which document and what code runs in the environment. Give
it to a protected branch only. Without `-namespace` the command looks the environment up and wakes
it if it sleeps, for which the job must also be allowed to `get` and `patch` `environments`. With
`shares`, it must be allowed to `get` the ConfigMap that holds them.

## To the hosted Flyerbase

An app on [built.flyer-base.com](https://built.flyer-base.com) takes the same command. In the app's folder:

```sh
flyerbase deploy          # app/, rules/ and functions/ go to the app's beta
flyerbase deploy -pull    # only brings the folder up to date with what is online
```

- The key of the app is in `.flyerbase/key`, where `online.mjs` put it, or in `$FLYERBASE_KEY` for a CI job, with
  `-hosted`. `online.mjs` and this command can take turns in one folder.
- What others put online since your last deploy is merged in, and comes into your folder. Where you both changed the
  same lines nothing goes online, and the files have both versions.
- A person releases the beta on the app's Release page. An app without a beta is online for everybody at once.
- `functions/` has `onCall` and `onRequest` functions as for Firebase, if the hosted Flyerbase runs them for your app. Run
  `npm install` there first: the files of the packages that the code imports go along, in `functions/npm-packages.json`. Packages with
  a native part don't work, and all of it may have 512 KiB when packed.
- `functions/.env` has variables for the app and its beta, and `functions/.env.beta` others for the beta. Whoever works on the app
  reads them, so the command refuses a value that looks like a key. Other hidden files are never sent.

Keys are secrets, which are in no file and no version:

```sh
flyerbase functions secrets set STRIPE_KEY             # asks for the value, for the beta; -env prod is for the app
flyerbase functions secrets get                        # names, never a value
flyerbase functions secrets destroy STRIPE_KEY
```

The key in the folder is not enough to set one, since the AI tools that work there have it too. So the command shows an
address and a number, and somebody of the app's team says yes there in the browser. The app's Settings page does the same without
a command. Nobody can read a value back. But the code of a function can, whoever wrote it, an AI tool too. So give
the beta a key for trying things out, and look at what changed before you release code that uses the real one. A release doesn't bring the beta's secrets along, and its page says which ones the app lacks.

## Another environment

The same files go to another environment with another `-env`. For a test or a preview, make one
before and remove it afterwards:

```sh
flyerbase projects create shop -env pr-12
flyerbase deploy -project shop -env pr-12 -url https://api-pr-12.shop.example
flyerbase projects delete shop -env pr-12 -confirm shop-pr-12
```

## What the environment needs

[`flyerbase projects create`](projects.md#create) sets it up. For an environment made before this
command existed, run it once more. If you install the chart yourself, keep the rules and the
index file in ConfigMaps of your own, since Helm would take back a change of what its values
hold:

```sh
kubectl -n fb-shop-prod create configmap shop-rules --from-file=rules
kubectl -n fb-shop-prod create configmap shop-indexes --from-file=indexes.json=firestore.indexes.json
helm upgrade ... --set rules.existingConfigMap=shop-rules --set data.indexesConfigMap=shop-indexes
```

Other ways stay as they are, and the command says so where it can't be used:

- Rules that are released step by step go through [rollouts](rollouts.md), and signed bundles
  through [the chart](rules.md#bundles).
- An environment that has its app in `spec.app` takes the rules
  [from there](projects.md#apps-without-helm).
