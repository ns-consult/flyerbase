# Image signing, SBOMs and vulnerability scans

Every container image that CI publishes is signed, carries a software bill of
materials (SBOM), and is scanned for known vulnerabilities. This page says what
runs, where the results go, and how to check an image yourself.

## What CI does

The three image workflows (`images.yml` for the platform services,
`demo-images.yml` for the hosted demo, `website-image.yml` for the website)
build and push an image, pin its digest in `deploy/`, and then run the
[`sign-and-scan`](../.github/actions/sign-and-scan/action.yml) action on that
digest:

1. **Sign.** [cosign](https://docs.sigstore.dev/) signs the digest with
   keyless signing. The signing certificate comes from Sigstore's Fulcio and
   is bound to the GitHub Actions OIDC identity of the workflow that built the
   image, so there is no private key to store or leak. The signature is
   recorded in the public Rekor transparency log.
2. **SBOM.** [Syft](https://github.com/anchore/syft) lists every package in
   the image (Go modules, OS packages) as SPDX JSON. cosign attaches it to the
   image as a signed attestation, and the workflow run keeps a copy as the
   `sbom-<name>` artifact for 90 days.
3. **Scan.** [Grype](https://github.com/anchore/grype) scans the SBOM. All
   findings go to the repository's code scanning alerts under the category
   `image-<name>`, and a table is printed in the job log. The job fails when a
   **critical** vulnerability **with a fix available** is found.

Signing and scanning run after the digest is pinned. A Sigstore outage or a
new vulnerability therefore never holds back a rollout of the website or the
demo; it shows up as a failed job on `main` instead.

Pull requests also run [govulncheck](https://go.dev/doc/security/vuln/) in
`ci.yml`. It reports only vulnerabilities in code the module actually calls,
so it catches Go dependency problems before an image is ever built.

## Verify an image

Install [cosign](https://docs.sigstore.dev/cosign/system_config/installation/)
v3 and pick an image by digest, for example from
`deploy/rollouts/kustomization.yaml`:

```sh
IMAGE=us-east1-docker.pkg.dev/flyer-base/flyerbase/flyerbase-rollouts@sha256:...
```

Check the signature. The identity says which workflow on which branch of this
repository built the image:

```sh
cosign verify "$IMAGE" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/ns-consult/flyerbase/\.github/workflows/(images|demo-images|website-image)\.yml@refs/heads/main$'
```

Fetch and check the SBOM attestation, then print the packages:

```sh
cosign verify-attestation "$IMAGE" --type spdxjson \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github.com/ns-consult/flyerbase/\.github/workflows/(images|demo-images|website-image)\.yml@refs/heads/main$' \
  | jq -r '.payload' | base64 -d | jq -r '.predicate.packages[] | "\(.name) \(.versionInfo)"'
```

Scan it yourself with the same tool CI uses:

```sh
cosign download attestation "$IMAGE" --predicate-type https://spdx.dev/Document \
  | jq -r '.payload' | base64 -d | jq '.predicate' > sbom.spdx.json
grype sbom:sbom.spdx.json
```

## Not yet covered

- The cluster does not refuse unsigned images yet. Enforcing signatures at
  admission (Sigstore policy-controller or Kyverno) is a follow-up.
- No SLSA provenance attestation is attached yet.
