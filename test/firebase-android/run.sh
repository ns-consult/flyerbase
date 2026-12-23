#!/usr/bin/env bash
# Runs the Android smoke test against a flyerbase-emulator of its own.
set -euo pipefail
cd "$(dirname "$0")"
../with-emulator.sh gradle --no-daemon testDebugUnitTest "$@"
