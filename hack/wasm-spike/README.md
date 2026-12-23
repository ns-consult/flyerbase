# WebAssembly runtime spike (#423)

Scripts and the sample function behind
[ADR-0018](../../docs/adr/0018-wasm-functions-spinkube.md). They ran on k3s
v1.33 in the cloud sandbox with containerd-shim-spin v0.29.0, spin-operator
v0.6.1, Spin v4.4.0 and Knative Serving 1.24.2.

- `fbhello/`: a Rust Spin component that answers a Flyerbase event delivery
  (CloudEvents binary mode). Build it with
  `cargo build --release --target wasm32-wasip2`, copy
  `target/wasm32-wasip2/release/fbhello.wasm` next to `spin.toml`, then
  `docker build -t local/wasm-hello:1 .`. The image is the component and the
  manifest only (290 kB); the shim runs it.
- `pod-start.sh spin|container N`: applies a SpinApp or a Deployment, times
  apply to first HTTP 200 on the pod IP, then reads the pod's memory cgroup.
  Edit the container image in the script to compare Go and Node.
- `knative-cold.sh NAME N`: waits for Knative Service NAME to scale to zero,
  then times the first request through `kourier-internal`. Set
  `stable-window` and `scale-to-zero-grace-period` to `6s` in
  `config-autoscaler` first, or each round waits about 90 seconds.

To run a SpinApp the node needs the shim and a `spin` runtime handler. On k3s,
put `containerd-shim-spin-v2` in `/usr/local/bin` before starting k3s and it
adds the handler itself.
