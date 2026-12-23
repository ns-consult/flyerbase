#!/usr/bin/env bash
# Runs the Apple smoke test against a flyerbase-emulator of its own (macOS).
# XCTest has no time limit of its own here, so a run that takes more than
# LIMIT seconds after the build prints the test process's stacks and fails.
set -euo pipefail
cd "$(dirname "$0")"
limit=${LIMIT:-400}
swift --version
swift build --build-tests
# Unbuffered, or a run that hangs doesn't say which test it hangs in.
NSUnbufferedIO=YES ../with-emulator.sh swift test --skip-build "$@" &
pid=$!
for _ in $(seq "$limit"); do
  kill -0 $pid 2>/dev/null || { wait $pid; exit; }
  sleep 1
done
echo "still running after ${limit}s"
tail -n 60 /tmp/firebase-mobile-emulator.log || true
for p in $(pgrep -x xctest); do
  sample "$p" 3 -file /dev/stdout || true
  kill -9 "$p" || true
done
wait $pid || true
exit 1
