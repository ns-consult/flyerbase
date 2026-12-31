# Image signing, SBOMs and vulnerability scans

Every container image that CI publishes is signed, carries a software bill of
materials (SBOM), and is scanned for known vulnerabilities. This page says what
runs, where the results go, and how to check an image yourself.

## What CI does

The image workflows (`release.yml` for a [release](releasing.md), `images.yml` for the platform services,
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

`images.yml` also builds the checker image from `deploy/checker/Dockerfile` and
signs and scans it the same way. It pins that image's digest only once the scan
has passed, since the image runs other people's code. GitHub's container
registry keeps its layers for the next build, and its SBOM is made from a copy
on the build machine with the pushed digest: Google bills what leaves the
registry, and this image is over 1 GB. Every build still takes the newest base
images, and git as of that day. A manual run uses no cached layer.

For the other images, signing and scanning run after the digest is pinned. A
Sigstore outage or a new vulnerability therefore never holds back a rollout of
the website or the demo; it shows up as a failed job on `main` instead.

Pull requests also run [govulncheck](https://go.dev/doc/security/vuln/) in
`ci.yml`. It reports only vulnerabilities in code the module actually calls,
so it catches Go dependency problems before an image is ever built.

## Verify an image

A release's images are signed by its tag:

```sh
cosign verify ghcr.io/ns-consult/flyerbase/flyerbase-data:v0.1.0 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/ns-consult/flyerbase/.github/workflows/release.yml@refs/tags/v0.1.0
```

The same identity signs the chart (`ghcr.io/ns-consult/charts/flyerbase-env:0.1.0`) and
the checksums of the files, which `cosign verify-blob --bundle SHA256SUMS.sigstore.json
SHA256SUMS` checks. What follows is for the images that `main` builds.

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

## Checks in the cluster

[Sigstore policy-controller](https://docs.sigstore.dev/policy-controller/overview/)
(Argo CD app `image-policy`, namespace `cosign-system`) checks the signature
of every image from the project's Artifact Registry repository when a pod,
Deployment or Knative Service is admitted, against the same identity as
`cosign verify` above ([the policy](../deploy/image-policy/flyerbase-images.yaml)).

It is **warn-only** for now:

- The policy has `mode: warn`: an unsigned image, or one signed by another
  identity, is admitted with a warning.
- Images no policy covers (upstream operators, NATS, Postgres, Keycloak,
  Knative's queue-proxy) are admitted with a warning too
  (`no-match-policy: warn`). They are not CI's images, so they are left out
  of the policy rather than listed.
- The webhooks fail open (`failurePolicy: Ignore`): a down webhook never
  blocks a deploy. A check that takes longer than 10 seconds is skipped too, and
  nothing says so but the missing `Validated` line in the webhook's log.
- Only namespaces labelled `policy.sigstore.dev/include: "true"` are
  checked: `website` and `rollouts`, whose images are all pinned by digest.
  policy-controller rewrites image tags to digests in the namespaces it
  checks, which Argo CD would see as drift on an image pinned by tag, so
  add a namespace only once its own images are pinned by digest.

Why policy-controller and not Kyverno: it does only this, runs as one small
pod, and checks only the namespaces that opt in. Kyverno 1.20 needs its new
`ImageValidatingPolicy` API for this, and several controllers.

To read the findings, look at the webhook's warnings. Argo CD shows them in
a sync's result, `kubectl apply` prints them, and the webhook logs each one:

```sh
kubectl -n cosign-system logs deploy/image-policy-policy-controller-webhook | grep -i warn
```

The webhook's metrics (port 9090) are scraped by Prometheus, with the
admission request counts.

The webhook reads signatures from Artifact Registry as its Kubernetes
service account, `cosign-system/image-policy-policy-controller-webhook`,
which needs `roles/artifactregistry.reader` on the repository
(flyerbase-infra `bootstrap/images.tf`). Without it every image gets a
"could not fetch signatures" warning and nothing is refused.

The policy asks for the signature as an attestation of the type
`https://sigstore.dev/cosign/sign/v1` in a bundle, which is how cosign 3 stores it.
policy-controller 0.13 doesn't find such a signature otherwise. To try a change of the
policy, build the tester in policy-controller's repository and give it an image that you may
read. In warn mode it only logs what it would refuse, so try it with `mode: enforce`:

```sh
git clone --depth 1 -b v0.13.1 https://github.com/sigstore/policy-controller && cd policy-controller
go run ./cmd/tester -policy flyerbase-images.yaml -image IMAGE@DIGEST
```

Switching to enforce mode is a follow-up, once warn mode has run clean.

## Not yet covered

- Unsigned images are reported in the cluster, not refused (see above).
- No SLSA provenance attestation is attached yet.
