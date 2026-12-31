# Releasing

## The platform

A release is a tag. Its images, chart, manifests and command line tool have the same
version and belong together. To publish one:

1. Pick a commit of `main` whose checks have passed, and whose
   [CHANGELOG.md](../CHANGELOG.md) has a section for the version. A prerelease uses the
   section of the version it leads to.
2. Tag it and push the tag. A version with a suffix, `v0.1.0-rc.1`, is a prerelease.

   ```sh
   git tag v0.1.0 && git push origin v0.1.0
   ```

3. The [`release`](../.github/workflows/release.yml) workflow refuses a commit that
   isn't on `main`, failed a check or has no such section. It upgrades an install of the
   release before to this one ([upgrade test](dev.md#upgrade-test); before the first
   release, of `main` a week ago) and publishes nothing if that fails. Then it pushes
   the images and the chart, signs them,
   and drafts the [GitHub release](https://github.com/ns-consult/flyerbase/releases).
4. Read the draft, whose notes are the changelog's section, and publish it.

What it publishes:

| What | Where |
| --- | --- |
| An image of each service, amd64 and arm64 | `ghcr.io/ns-consult/flyerbase/<service>:v0.1.0` |
| The charts | `oci://ghcr.io/ns-consult/charts/flyerbase-env` and `.../flyerbase-identity`, version `0.1.0` |
| Controllers for environments and functions, values for NATS | `flyerbase-environments.yaml`, `flyerbase-functions.yaml`, `nats-values.yaml` in the release |
| `flyerbase` and `flyerbase-emulator` for Linux and macOS | `flyerbase-<version>-<os>-<arch>.tar.gz` in the release |
| Checksums of the files, and their signature | `SHA256SUMS`, `SHA256SUMS.sigstore.json` in the release |

Not there yet: the checker's image (for the [problems desk](problems.md)), and
manifests for the rollouts service. Those in `deploy/` still name this project's hosts.

**The first release needs one more step.** GitHub makes a new package private, and only
the web page can change that. The workflow stops at "Anyone can pull them" and names
the packages. Open each under the organization's
[packages](https://github.com/orgs/ns-consult/packages), choose **Package settings**,
**Change visibility**, **Public**, and run the failed job again. A service that is new
in a later release needs it too.

`hack/release.sh files v0.1.0 out/` builds the files on your computer. A pull request
that changes the release's scripts builds everything and publishes nothing.

## The web SDK

`@flyerbase/web` ([sdk/web](../sdk/web)) is published to npm by the
[`web-sdk-release`](../.github/workflows/web-sdk-release.yml) workflow. It
runs only from a `web-v*` tag (`web-v0.1.0` publishes version `0.1.0`) or
by hand, and by hand it is a dry run unless you turn that off. Before it
publishes, it builds the package and runs `npm run pack:check`, which packs
it as npm would, installs the tarball into an empty project, and imports
and type-checks against it. CI runs the same check on every change to the
SDK.

### One-time setup on npm

npm can't trust a workflow for a package that doesn't exist yet, so the
first version is published from a terminal, and every later one from the
workflow with [trusted publishing](https://docs.npmjs.com/trusted-publishers)
(no token to store or rotate).

1. On [npmjs.com](https://www.npmjs.com/), sign in and create a free
   organization named **flyerbase**. That reserves the `@flyerbase` scope.
2. Publish the first version from a checkout of `main` (Node 22 or later):

   ```sh
   npm login
   cd sdk/web && npm ci && npm publish --provenance=false
   ```

   npm asks for your two-factor code. Provenance needs a CI runner, so this
   one version goes without it.
3. On the package's page, open **Settings**, then **Trusted publishing**,
   choose **GitHub Actions**, and enter organization `ns-consult`,
   repository `flyerbase`, workflow `web-sdk-release.yml` and environment
   `npm`.

That's all. From then on a release is: bump `version` in
`sdk/web/package.json` in a PR, merge it, and push the tag:

```sh
git tag web-v0.1.1 && git push origin web-v0.1.1
```

The workflow checks the tag matches `package.json`, and publishes with
provenance, so npm shows which commit and workflow built it.

**Without a terminal**, step 2 can run in the workflow instead: create a
granular access token on npmjs.com (read and write on `@flyerbase`, Bypass
2FA on, the shortest expiry), add it as the repository secret `NPM_TOKEN`,
and push `web-v0.1.0`. After step 3, delete the token and the secret; the
workflow then uses trusted publishing.
