# ADR-0018: WebAssembly functions run as SpinKube SpinApps, outside Knative

| | |
|---|---|
| Status | Proposed, parked: not built until asked for |
| Date | 2026-12-23 |
| Deciders | Backlog routine (spike and draft), Nick to accept |
| Issue | #423 |

## Context

The [spec](../architecture/spec.md) (section 10) names WebAssembly functions
through wasmCloud or SpinKube as a later option for near-zero cold starts. The
`Function` resource already has a `runtime` field, which only accepts
`knative` today. Triggers reach a function as a CloudEvent POSTed by the
dispatcher ([ADR-0006](0006-trigger-dispatcher.md)) to the URL in the
function's status, so any runtime that serves HTTP fits the trigger model.

The spike ran on k3s v1.33 in the cloud sandbox. It used containerd-shim-spin
v0.29.0, spin-operator v0.6.1, Spin v4.4.0, Knative Serving 1.24.2 with
Kourier, and a 4 core VM. Each function was the same handler: read the
CloudEvent, log its type, answer 200. It was written in Rust for Spin and in
Go and Node for containers. Every image was already on the node. The scripts
and the Rust function are in [hack/wasm-spike](../../hack/wasm-spike).

### What was measured

Pod start is the time from `kubectl apply` to the first 200 on the pod IP,
over 5 runs. Memory is the pod's memory cgroup, plus the proportional set
size of the containerd shim processes for that pod.

| Function | Image | Pod start | Memory per replica |
|---|---|---|---|
| Spin component, SpinKube shim | 290 kB | 1.17 to 1.55 s | about 6 MB in the pod, about 26 MB in the Spin shim processes |
| Go container | 7.9 MB | 1.18 to 1.96 s | about 2 MB in the pod, about 5.5 MB in the runc shim |
| Node 22 container | 239 MB | 1.74 to 2.71 s | about 10 MB in the pod, about 5.5 MB in the runc shim |

Under Knative, scale-from-zero is the time of the first request through
Kourier after the service reached zero pods, over 5 runs.

| Function under Knative | Cold request | Warm request |
|---|---|---|
| Go container | 0.92 to 2.21 s | 2 to 3 ms |
| Spin inside an ordinary container (`spin up`) | 3.79 to 6.00 s | 4 to 8 ms |
| Spin component with `runtimeClassName: wasmtime-spin-v2` | does not start | |

### What the numbers say

- On Kubernetes, the pod is the cold start. Kubelet, the sandbox and the
  network take about 1.2 s whether the pod runs a wasm component or a Go
  binary. Wasm does not make a pod start faster.
- Knative and the Spin shim do not work together. A runtime class applies to
  every container in a pod, so Knative's `queue-proxy` sidecar is started by
  the Spin shim and fails. Running `spin up` in an ordinary container works
  under Knative, but its cold start was 2 to 4 times the Go container's,
  because Spin compiles the component at start. Its image was 500 MB.
- What wasm does give us: images of a few hundred kB, a capability sandbox
  per request (a component gets only the hosts and APIs its manifest
  allows), and a fresh instance per request inside a warm host in
  milliseconds.
- Real near-zero cold starts need a host that is already warm and serves many
  functions. wasmCloud is built that way. SpinKube runs one app per pod.

### Triggers

The real dispatcher (`internal/dispatch` with an in-process NATS) delivered 3
of 3 document-created events to a SpinApp's Service URL. There were no
retries and no dead letters. The component saw `ce-type` and the JSON body
exactly as a container function does. Nothing in the trigger model changes.

## Decision

`runtime: wasm` on a `Function` reconciles to a SpinKube `SpinApp` (executor
`containerd-shim-spin`) instead of a Knative Service. The function's status
URL is the SpinApp's Service, so triggers, the dispatcher, dead letters and
workload identity stay as they are.

- The first cut takes an `image`: an OCI image that holds `spin.toml` and the
  component. Building wasm from `source` comes later.
- Scaling is a HorizontalPodAutoscaler with a minimum of 1 replica, so a wasm
  function is always warm. Scale to zero waits for a follow-up (KEDA's HTTP
  add-on is the candidate). Wasm functions trade about 30 MB of memory per
  idle function for no cold start.
- The platform installs spin-operator and the shim through Argo CD. Nodes
  that run wasm get the shim from SpinKube's runtime-class-manager. The
  `wasmtime-spin-v2` RuntimeClass selects those nodes.
- A Rust template joins the function templates, and a JavaScript template
  follows once its toolchain is checked.

## Alternatives considered

- **Spin inside Knative.** Neither way works well. The shim breaks Knative's
  sidecar. `spin up` in a container starts slower than the Go container it
  would replace, and its image is 500 MB.
- **wasmCloud v2 (runtime-operator).** wasmCloud's warm, shared hosts are the
  only design measured or read about that delivers near-zero cold starts. It
  is CNCF Incubating, while SpinKube is Sandbox. But it brings a second
  control plane: hosts, a NATS lattice of its own, and wRPC links between
  components. It also has its own scheduling. Its HTTP entry point would sit
  in front of the dispatcher's URL, which works, but our functions would then
  be managed by two schedulers. The spike read its v2 docs and did not run it.
  It is the first thing to try if cold start becomes the reason for wasm (see
  Reopen condition).
- **No wasm runtime.** Go containers already start as fast as wasm pods.
  Without wasm we would lose small images and the per-request sandbox. The
  spec also lists wasm as a phase 6 goal.

## Consequences

- Easier: tiny function images, and a per-request sandbox, which helps for
  agent-written code. Idle wasm functions stay warm, so their first request
  has no cold start.
- Harder: a second function runtime in the controller and the console, a
  node-level shim to install and upgrade, and no scale to zero for wasm in
  the first cut. GKE nodes need the runtime-class-manager DaemonSet, which
  runs privileged to install the shim.
- Parked (2026-12-23): the case for wasm was faster cold starts, and the
  spike showed it does not give them on Kubernetes. Nothing below is filed or
  built until someone asks for wasm functions. Follow-up work then, one issue
  each:
  1. Add `runtime: wasm` to the `Function` CRD and controller, reconciling to
     a SpinApp, with tests.
  2. Install spin-operator, the shim and the RuntimeClass on the dev cluster
     and GKE.
  3. Add the Rust template and a docs/functions.md section.
  4. Spike scale to zero with KEDA's HTTP add-on.

## Reopen condition

Revisit if cold start, rather than image size or the sandbox, becomes the
reason people ask for wasm. The signal would be idle wasm functions costing
more memory than their traffic justifies, or a request for scale to zero
without a cold start. Then spike wasmCloud's shared hosts and measure the
first request to a component that is not yet running inside a warm host.
