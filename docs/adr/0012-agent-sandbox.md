# ADR-0012: Agent-generated code runs in Agent Sandbox pods behind an MCP broker

| | |
|---|---|
| Status | Accepted |
| Date | 2026-12-21 |
| Deciders | Platform maintainers, following agents.md section 3 (merged by Nick in PR #2). The gVisor default awaits Nick's confirmation. |
| Issue | #243 |

## Context

Agents sometimes need to run code they wrote: to parse a file, do arithmetic
they would otherwise guess at, or check a transformation before writing it.
The [agents companion](../architecture/agents.md) (section 3, "Model access and
isolation") says generated code is untrusted, needs a stronger boundary than a
container, and never runs in the agent's own pod. An agent's pod holds its
delegated token and can reach the Data API, the model gateway and the tool
proxy, so code running there would act with the agent's authority and could
not be told apart from the agent.

Constraints: stay on CNCF and Kubernetes projects where they exist, keep the
agent runtime contract unchanged (A1), keep every tool call a rules decision,
and start fast enough to sit inside one agent step.

## Decision

Generated code runs in [Kubernetes Agent Sandbox](https://agent-sandbox.sigs.k8s.io/docs/)
pods (kubernetes-sigs, SIG Apps, API `agents.x-k8s.io/v1beta1`), reached only
through a broker, `flyerbase-sandbox`, that is an MCP server with one tool,
`run_code`.

- **Grant.** An Agent grants `run_code` like any MCP tool
  (`spec.tools[].mcp`), so each call already goes through `flyerbase-tools`:
  token check, then a Cedar decision on action `callTool` and resource
  `Tool::"{server}#run_code"`. The agent runtime does not change.
- **One sandbox per run.** The broker creates a `SandboxClaim` against a
  `SandboxWarmPool`, waits for it to be ready, sends the program to the
  executor in the pod, and deletes the claim. Nothing carries over between
  runs, so one session cannot leave files or processes for another.
- **Executor.** A small Go binary in the sandbox image runs one program
  (Python, JavaScript or shell) with a wall-clock limit and capped output,
  and reports exit code, output and duration over HTTP.
- **Isolation.** The `SandboxTemplate` sets the pod's `runtimeClassName`.
  The default is gVisor (`runsc`), which GKE runs natively as GKE Sandbox
  and which installs into kind for CI. Kata Containers is a template change.
  The template also sets CPU, memory and pid limits, no service account
  token, a read-only root with a tmpfs work directory, and a NetworkPolicy
  that denies all egress and admits ingress only from the broker.
- **Limits in the broker.** Code size, file size, timeout, output size and
  concurrent runs are bounded before a claim is made, and output is
  truncated again on the way back.
- **Exit codes are results.** A program that fails returns its exit code and
  stderr as a normal result so the model can fix its code. Only refused
  input and infrastructure failures are tool errors.

The broker itself holds no platform credentials. It is reachable only from
`flyerbase-tools` (NetworkPolicy) and only needs RBAC to create, read and
delete `SandboxClaim`s in its namespace.

## Alternatives considered

- **Run code in the agent's pod, or a sidecar.** Shares the agent's network
  identity and token. Ruled out by the companion design.
- **A Job per run.** No warm pool, so seconds of scheduling and image pull per
  call, and we would rebuild what Agent Sandbox already provides.
- **A platform tool (`spec.tools[].platform: code.run`) in the agent runtime.**
  Works, but puts Kubernetes clients and sandbox lifecycle in every agent pod
  and bypasses the tool proxy's single decision point. MCP keeps one path for
  every tool that leaves the agent.
- **WebAssembly (wasmtime, Spin/SpinKube).** Strong isolation and fast start,
  but most generated code is Python with native-extension libraries that do
  not run on WASI today.
- **Hosted code interpreters (E2B, model providers' built-in tools).** Send
  data outside the cluster and outside the rules engine.

## Consequences

- One more service and one more image (the sandbox runtime) to build and
  patch.
- The cluster needs the Agent Sandbox controller and a gVisor node pool on
  GKE; kind needs `runsc` installed in its node for e2e.
- Warm pods cost memory while idle; the pool size is a chart value and can
  be zero.
- Sessions that keep one sandbox across several calls, browsers and
  run-time package installs are left for later. The claim-per-run model can
  grow into them by keying claims on the session's correlation id.

## Reopen condition

Revisit if p95 time from `run_code` call to first byte of output exceeds 3 s
with a warm pool (metric `flyerbase.sandbox.run.duration`), if gVisor breaks
programs agents commonly write (tracked as sandbox failures in e2e and the
golden tests), or if Agent Sandbox stalls (no release for six months).
