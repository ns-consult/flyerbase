# Security controls: what Flyerbase does, and what you add

If you keep financial or personal data, somebody will audit how you protect it. On a
managed backend most controls are the provider's. Here you run the platform, so many are
yours. For each control this page says what Flyerbase does, what you have to do, and what
you can show an auditor. It is not a certificate, and Flyerbase has none.

**No independent security assessment of Flyerbase has been done.** If one is, its summary
will be linked here. What exists are [our own attacks on every build](redteam.md) and what
people [report](../SECURITY.md).

## At a glance

| Control | Flyerbase | You |
|---|---|---|
| [Encryption at rest](#encryption-at-rest) | Nothing of its own | Encrypt the volumes, the buckets and the cluster's Secrets |
| [Encryption in transit](#encryption-in-transit) | HTTPS at the edge, TLS to Postgres. TLS to NATS when you turn it on | Turn on TLS for NATS, encrypt the cluster's network |
| [Operators' access](#operators-access) | A key per environment | Limit who reaches the cluster and its Secrets, with your own sign-in and second factor |
| [Record of administrative actions](#record-of-administrative-actions) | An event with who did it, for the commands below | Kubernetes audit logs, and a copy that operators can't change |
| [Access to data](#access-to-data) | Rules on every request through an API, and an event for every change | Write the rules and review them. Reads aren't logged |
| [Backup and restore](#backup-and-restore) | Archive, state copies and Postgres backups when you turn them on, alerts, tested runbooks | Turn them on, keep the bucket apart, practice a restore |
| [Change management](#change-management) | Signed images, staged rollouts, one command back | Review and approve changes in your own repository |
| [Vulnerabilities](#vulnerabilities) | Scans of code and images, advisories | Take new releases, patch the cluster and what runs beside Flyerbase |
| [Deleting personal data](#deleting-personal-data) | Erasure with a ledger | Say which data belongs to a person, answer requests |

## Encryption at rest

Flyerbase encrypts nothing before it stores it. The storage below it has to. Google Cloud
[encrypts disks and buckets by
default](https://docs.cloud.google.com/docs/security/encryption/default-encryption);
other clouds and your own machines may not, so check each of these:

| Store | What is in it | How to encrypt it |
|---|---|---|
| NATS volumes | Everything: every document change, accounts, function events, flags | An encrypted `StorageClass`. NATS can also [encrypt its streams itself](https://docs.nats.io/running-a-nats-service/nats_admin/jetstream_admin/encryption_at_rest) with a key that you keep. We don't test that |
| Postgres volumes | The current documents | An encrypted `StorageClass`. The same for a sign-in database |
| Buckets | Uploaded files, sites, the [archive](archive.md) of all changes, copies of accounts, Postgres backups | The object store's setting, with your own key if you need one. The bundled SeaweedFS is for development |
| Kubernetes Secrets | The environments' NATS keys, signing keys, database passwords | [Encryption of the cluster's own database](https://kubernetes.io/docs/tasks/administer-cluster/encrypt-data/), which many managed clusters offer with a key of yours |
| Files that commands write | `flyerbase users export` has addresses in it, and from Firebase also password hashes | Yours: encrypt or delete them |

**To show:** the `StorageClass`, the bucket's settings and the cluster's settings, from your
cloud or your infrastructure code.

## Encryption in transit

[Encryption in transit](encryption.md) lists every connection, says which are encrypted,
and how to turn on the rest. Two are open until you act: services to NATS, and services to
each other.

**To show:** the chart's values (`nats.tls.caConfigMap`, `postgres.tls`), and
the CI run of the e2e workflow, whose cluster runs with TLS on NATS.

## Operators' access

- **There are no operator accounts in Flyerbase.** Whoever can read an environment's
  Secrets, or write to its namespace, controls that environment: its NATS key opens all
  of its streams, accounts included. It doesn't open [another
  environment](projects.md#what-separates-two-environments).
- So operators are authenticated by your cluster. Use its sign-in with a second factor,
  give people access to single namespaces, and nobody a standing right to read Secrets
  who can work without it.
- A CI job can have a credential that [only deploys what you name](projects.md#deploy-from-ci):
  sites, flag sets and rollouts. It is no secret to keep, and `flyerbase deployers` lists them.
  Other operator commands still need the environment's key, which opens everything in it.
- The [console](console.md) shows without a sign-in unless you set one up. Then only the
  owners on your list can change anything.
- The [rollouts API](rollouts.md#who-may-start-a-rollout) trusts who reaches port 8283 of its
  pod, which is whoever may use `kubectl port-forward` there.

**To show:** the cluster's role bindings, and your identity provider's log.

## Record of administrative actions

These commands work with an environment's own keys. Each change is an event in the log, and
the event's `operator` says who ran the command (for `schedules run`, a header of its
message):

| Command | Event |
|---|---|
| `flyerbase users disable`, `enable`, `roles`, `import` | `auth.v1.userUpdated`, `userCreated` |
| `flyerbase config publish`, `rollback` | `config.v1.updated` |
| `flyerbase hosting deploy`, `release`, `rollback`, `remove` | `hosting.v1.released`, `removed` |
| `flyerbase storage import` | `object.v1.finalized`, none with `-no-event` |
| `flyerbase schedules run` | `schedule.v1.fired` |
| `flyerbase erase` | `erasure.v1.requested`, with `-by` as its `authid` |

```sh
flyerbase changes -project acme -env prod -since 90d
flyerbase changes -project acme -env prod -by ann -json
```

```text
2026-12-30T09:12:44Z  ann@laptop                                auth.v1.userUpdated  users/u1
2026-12-30T10:03:10Z  github:ben@acme/app/actions/runs/5211     hosting.v1.released  sites/www/channels/live
```

**Who that is.** The command takes `FLYERBASE_OPERATOR` if you set it. In a GitHub Actions
job it takes who started the job, and the run. Otherwise it is the account and the name of
the machine. That is what the machine says, not a proof: someone with the environment's key
can write any name. The proof is in your cluster's own log of who reached the key.

**What it leaves out:**

- Changes through the Auth API, such as `accounts:setClaims`, are by a workload with a
  checked token. Their events name that workload as `authid`.
- `flyerbase projection`, `functions` (sending failed events again, or dropping them),
  `state`, `log` and `rollout` write no event that says who ran them.
- What people do with `kubectl` and `helm` is in the [Kubernetes audit
  log](https://kubernetes.io/docs/tasks/debug/debug-cluster/audit/), which you turn on in
  the cluster.
- The log keeps the newest 100 revisions of a flag set and the newest 50 moves of a site's
  channel. Older ones are gone from the list.
- Whoever has the key can also delete events. If the record has to survive a dishonest
  operator, send `flyerbase changes -json` to a store that they can't write to, on a
  schedule.

## Access to data

Every read and write through an API is decided by [your rules](rules.md), and nothing is
allowed that no rule allows. Each change is an event that says who made it and which
revision of the rules allowed it (`flyerbase data history` prints them for a document).
**Reads are not logged.** If you have to show who looked at a record, log that in your app
or at your edge.

**To show:** the rules with their tests in your repository, and a document's history.

## Backup and restore

The archive, the copies of accounts and other state, and the Postgres backups are off until
you give the chart a bucket ([archive](archive.md),
[operations](operations.md#restore-postgres-from-a-backup)). Then alerts tell you when [a
backup is late or fails](operations.md#a-backup-is-late-or-fails). `make drills` runs the
restores on a test cluster, also in CI, and checks that every acknowledged write survives.

You: keep the bucket in another account or project than the cluster, forbid deleting from it
for as long as you need the backups, and restore a copy of your own data once in a while.

**To show:** the backups' metrics and alerts, `kubectl get backups.postgresql.cnpg.io`, the
CI run of the upgrade workflow, and notes of your own restores.

## Change management

- **Flyerbase itself:** every change passes the tests on a pull request, and images are
  [signed, with a list of their parts](supply-chain.md). A [release](releasing.md) says
  [what changed](../CHANGELOG.md) and what [stays compatible](compatibility.md). One
  person maintains Flyerbase, so no second person approves its changes.
- **Your app:** keep rules, functions and chart values in Git, and ask for reviews there.
  Rules, functions and prompts can go out [step by step](rollouts.md), and back by
  themselves when a check fails.

**To show:** your repository's reviews, `helm history`, and `flyerbase changes`.

## Vulnerabilities

CI scans Go code and every image, and a critical finding with a fix fails the build
([supply chain](supply-chain.md)). [SECURITY.md](../SECURITY.md) says how to report one,
which versions get fixes and how you hear of them.

You: subscribe to the repository's security alerts, take new releases, and keep the cluster,
NATS, CloudNativePG, Knative, Envoy Gateway and Keycloak up to date. Flyerbase's scans don't
cover those.

**To show:** the signature and the list of parts of each image that you run
([how](supply-chain.md#verify-an-image)), and dates of your upgrades.

## Deleting personal data

`flyerbase erase` deletes a person's data from the log, the projection and the archive, and
its ledger keeps the proof and names what it didn't reach ([erasure](erasure.md)). It finds only what your personal data
map names, and copies that left Flyerbase are yours to delete. The names in
`flyerbase changes` are your own staff's, and stay in the log.

**To show:** `flyerbase erase status` of a request, which has its dates and counts.
