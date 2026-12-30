# ADR-0007: SeaweedFS locally, Cloud Storage on GKE, one S3 client for both

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-17 |
| Deciders | Claude, under Nick Stoddart's standing go-ahead to act on recommendations |
| Issue | #31 |

## Context

The Storage API ([spec](../architecture/spec.md) section 11) needs an object store
in the kind cluster and in production on GKE. The spec named MinIO, but the
MinIO community repository is archived, so it is no longer a safe default.
Anything we ship in `make dev-up` must have a licence that does not burden
people who run Flyerbase.

## Decision

- **Local and CI: SeaweedFS** (Apache 2.0), single node with its S3 gateway,
  pinned as `SEAWEEDFS_VERSION` in `deploy/dev/versions.env`
  ([manifest](../../deploy/dev/seaweedfs.yaml)).
- **GKE: Google Cloud Storage** through its S3-compatible XML API with HMAC
  keys, so the Storage API keeps a single client.
- The Storage API speaks S3 only (`aws-sdk-go-v2`, path-style, streaming
  uploads signed as `UNSIGNED-PAYLOAD`, V4 presigned GET URLs). One physical
  bucket per project env (`fb-{project}-{env}`); a logical bucket is a key
  prefix.

## Alternatives considered

- **MinIO.** Community repository archived; AGPL server.
- **Garage.** Light and well suited to small clusters, but AGPL.
- **RustFS.** Apache 2.0, but still in beta.
- **Ceph RGW via Rook.** Production grade and CNCF graduated (Rook), far too
  heavy for a laptop cluster.
- **A native GCS client next to S3.** Better GCS feature coverage (object
  generations, notifications) at the cost of two code paths. Not needed for
  the demo.

## Consequences

- Upload events come from the Storage API after the bytes are stored, not
  from the store's own notifications, so they look the same on every backend.
- GCS-only features such as object generations are not used; the event id
  stands in as `generation`.
- Google's front end changes `Accept-Encoding` before Cloud Storage checks a
  signature, and the AWS SDK signs that header. So the clients leave it out
  ([`google.go`](../../internal/storage/google.go), and `s3.compat-mode` for Iceberg), and
  tests run them through a stand-in that changes it as Google does (#1207).
- The workflow `cloud-storage` runs uploads, copies, listings, signed URLs,
  import and hosting against a real bucket every week, once the repository has
  one ([storage](../storage.md#configuration)). Until its first run the GCS path is
  proven only against the stand-in.

## Reopen condition

GCS's XML API rejects something the Storage API needs, or SeaweedFS diverges
from S3 behaviour in a way that hides bugs that GCS would show. Either shows up
as a failing Storage API test against that backend.
