# Security policy

## Reporting a vulnerability

Please do not open a public issue for a security problem.

Report it privately through GitHub instead: open the repository's
**Security** tab and choose **Report a vulnerability**. Only the maintainers can see
the report. We aim to acknowledge it within three working days and to agree a fix and
disclosure date with you.

Include what you can of the following:

- the component (for example the Data API, rules engine, function controller or a
  Helm chart) and the commit or image digest,
- steps to reproduce, or a proof of concept,
- the impact you expect.

## Review by new models

We keep a suite of boundary tests for our own access-control rules and run
it on every build against a throwaway install (see
[docs/redteam.md](docs/redteam.md)). We also probe each new frontier model
on release to review the rules and add any gap it can demonstrate; as of
2026-12 current models decline to drive this, so the suite runs on the
maintainers' own cases in the meantime. Confirmed gaps are published as
issues labeled `redteam` as soon as a verifier reproduces them.

## What you have to do yourself

[Security controls](docs/security-controls.md) says what Flyerbase does about encryption,
access, logging, backups and changes, what the operator must add, and that no independent
assessment has been done.

## Supported versions

Flyerbase is in early development. The latest release gets security fixes, as a patch
release that holds the fix and nothing that breaks an install
([docs/compatibility.md](docs/compatibility.md)). Older releases get none. Until the
first release is out, fixes land on `main` only.

[One person](docs/support.md) maintains Flyerbase, so we promise no time to a fix. The worst come first:
what lets somebody read or change another's data, or take over an account, goes before
everything else.

## How a fix is announced

Each fixed vulnerability in a release gets a
[security advisory](https://github.com/ns-consult/flyerbase/security/advisories) with
the affected versions, the fixed version and its severity (CVSS), and a line in the
[changelog](CHANGELOG.md). To hear of them, choose **Watch**, **Custom**, then
**Releases** and **Security alerts** on the repository's page.

## Scope

This policy covers the code in this repository and the images it builds. The hosted
demo at `demo.flyer-base.com` is a showcase, not a service: report problems with it
the same way, but please do not load test it or try to reach other users' data.
