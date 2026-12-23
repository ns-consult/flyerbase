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

## Attacks by new models

We also attack Flyerbase ourselves with each new frontier model, against a
throwaway install (see [docs/redteam.md](docs/redteam.md)). Confirmed findings from
those runs are published as issues labeled `redteam` as soon as they are confirmed.

## Supported versions

Flyerbase is in early development and has no stable release yet. Fixes land on
`main` only.

## Scope

This policy covers the code in this repository and the images it builds. The hosted
demo at `demo.flyer-base.com` is a showcase, not a service: report problems with it
the same way, but please do not load test it or try to reach other users' data.
