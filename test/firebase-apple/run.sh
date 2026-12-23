#!/usr/bin/env bash
# Runs the Apple smoke test against a flyerbase-emulator of its own (macOS).
set -euo pipefail
cd "$(dirname "$0")"
swift --version
../with-emulator.sh swift test "$@"
