# Releasing the web SDK

`@flyerbase/web` ([sdk/web](../sdk/web)) is published to npm by the
[`web-sdk-release`](../.github/workflows/web-sdk-release.yml) workflow. It
runs only from a `web-v*` tag (`web-v0.1.0` publishes version `0.1.0`) or
by hand, and by hand it is a dry run unless you turn that off. Before it
publishes, it builds the package and runs `npm run pack:check`, which packs
it as npm would, installs the tarball into an empty project, and imports
and type-checks against it. CI runs the same check on every change to the
SDK.

## One-time setup on npm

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
