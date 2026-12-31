# Encryption in transit

Which connections inside a Flyerbase install are encrypted, and how to turn
encryption on for the ones to NATS. Every document write, account and function
event passes through NATS, so start there.

## Every connection

| Connection | Encrypted |
|---|---|
| People and apps to the gateway | Yes, HTTPS ([Edge](edge.md)) |
| Services, agents and the CLI to NATS | With `nats.tls.caConfigMap`, set up below. The server's certificate is checked |
| NATS servers to each other | With `deploy/nats-tls/values.yaml`. Both sides' certificates are checked |
| Services to Postgres | Yes by default with the chart's own database, and the certificate is checked. For your own database, see [below](#postgres) |
| Services to the object store | If its endpoint starts with `https://`. Google Cloud Storage and Amazon S3 do. The certificate is checked, also with [a CA of your own](#a-ca-of-your-own) |
| Auth API to the identity provider | If its issuer starts with `https://`. The certificate is checked, also with [a CA of your own](#a-ca-of-your-own) |
| Identity provider (Keycloak) to its Postgres | Yes with [the chart](identity-provider.md) and in [`deploy/identity`](../deploy/identity/README.md), and the certificate is checked |
| Gateway to services, and services to each other | No, plain HTTP. Encrypt it for the whole cluster, as below |
| Pods on one node | No. This traffic does not leave the machine |

## Encrypt the whole cluster's network

For traffic between services, use an option of the cluster. It covers
everything that leaves a node, and there are no certificates to manage:

- **Google Cloud** encrypts traffic between virtual machines of one VPC, and so
  between GKE nodes, [by
  default](https://docs.cloud.google.com/docs/security/encryption-in-transit).
  GKE can add [WireGuard with keys that you
  control](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/enable-inter-node-transparent-encryption).
- **Elsewhere**, Cilium and Calico can encrypt traffic between nodes with
  WireGuard.

This does not prove to a service which server it talks to. TLS with a checked
certificate does.

## Postgres

CloudNativePG makes a CA for each database and replaces it about every three
months. The chart mounts the CA's certificate in each service that uses the
database, and the services read it again for every connection, so nothing has
to restart. `postgres.tls.verify: false` turns the check off.

For a database of your own (`postgres.existingSecret`), put the certificate of
its CA in a Secret under the key `ca.crt` and name it in
`postgres.tls.caSecret`. The host in the connection URI has to be a name that
the server's certificate holds. Without `caSecret`, Flyerbase asks for TLS but
takes any certificate, and connects without TLS if the server has none.

For the CLI and other programs, set `FLYERBASE_PG_CA_FILE` to the path of the
certificate. It counts more than an `sslmode` in the URL.

## A CA of your own

An object store or an identity provider inside a company often has a
certificate that no public CA signed. Put that CA's certificate in a ConfigMap
in the environment's namespace, under the key `ca.crt`:

```sh
kubectl -n fb-shop-prod create configmap company-ca --from-file=ca.crt
```

Then set `tls.caConfigMap: company-ca` in the chart values. Every service and
agent trusts it for all its HTTPS connections, beside the public CAs. The file can
hold several certificates one after the other. The services read it when they
start, so restart them after a change. To replace a CA, let it hold the old and
the new one until the servers have their new certificates.

For the CLI and other programs, set `FLYERBASE_CA_FILE` to the path of the
file, or `FLYERBASE_CA` to its content. NATS and Postgres have settings of
their own, above and below, and trust only the CA that you name there.

The object store has to be reachable by apps too, which upload and download with signed
URLs. Their devices need to trust the same CA, or `storage.s3.publicEndpoint`
has to be an address with a public certificate.

## NATS with TLS

You need [cert-manager](https://cert-manager.io). These commands are for a new
install:

```sh
kubectl create namespace nats
kubectl apply -f deploy/nats-tls/certificates.yaml
kubectl -n nats wait certificate/nats-tls --for=condition=Ready --timeout=5m
```

Install NATS as you would have, and add `-f deploy/nats-tls/values.yaml` after
your own values. It then refuses clients without TLS, and servers without a
certificate of the same CA.

Give each environment the CA's certificate, which is not a secret:

```sh
kubectl -n nats get secret nats-tls -o jsonpath='{.data.ca\.crt}' | base64 -d > ca.crt
kubectl -n fb-shop-prod create configmap nats-ca --from-file=ca.crt
```

Then set `nats.tls.caConfigMap: nats-ca` in the environment's chart values.
Every service and agent now connects over TLS only. A server without TLS, with
a certificate of another CA or with one for another name is refused.

For programs outside the chart, set `FLYERBASE_NATS_CA_FILE` to the path of
`ca.crt`, or `FLYERBASE_NATS_CA` to its content:

- The CLI: `kubectl -n nats port-forward svc/nats 4222`, and connect to
  `nats://localhost:4222`. The certificate holds the name `localhost`, not
  `127.0.0.1`.
- The Environment controller of a [shared cluster](projects.md), and an Auth
  API or rollouts service that you run on its own. Add the variable to their
  Deployments, from a ConfigMap in their namespace.

### In a running install

NATS servers with TLS can't talk to servers without it, so all of them have to
restart together. Writes are refused until they are back, and what was
acknowledged stays on their disks. We test TLS on new clusters only, so try
this on a copy first:

1. Make the certificates, and the ConfigMap `nats-ca` in each environment, but
   don't set the chart value yet.
2. Upgrade NATS with `deploy/nats-tls/values.yaml` and
   `--set config.nats.tls.merge.allow_non_tls=true`, which still accepts
   clients without TLS. Then restart all servers at once:
   `kubectl -n nats delete pod -l app.kubernetes.io/component=nats`.
3. Set `nats.tls.caConfigMap` in each environment.
4. Upgrade NATS again without `allow_non_tls`.

### Certificates change by themselves

Server certificates live 90 days. cert-manager replaces them 30 days before
their end, and NATS takes the new ones without a restart. Open connections stay
up. CI replaces them while it writes, and checks that every acknowledged write
is still there.

The CA lives 10 years. To replace it earlier, let everybody trust both CAs
first:

1. Put the old and the new certificate, one after the other, in a ConfigMap in
   namespace `nats` and name it in `tlsCA.configMapName` of the NATS values, in
   place of `tlsCA.secretName`. Put both in `ca.crt` of each environment's
   `nats-ca` too.
2. Restart the environments' services, which read the CA when they start.
3. Issue the servers' certificates from the new CA.
4. Take the old certificate out of the ConfigMaps, and restart the services
   again.
