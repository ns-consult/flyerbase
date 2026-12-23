#!/usr/bin/env bash
# Clones SlateDB at the commit the spike was measured with and builds the
# native library its Go binding links against. The SlateDB releases carry no
# prebuilt library for the binding, so it builds from source (a few minutes,
# needs a Rust toolchain).
set -euo pipefail
cd "$(dirname "$0")"
commit=786e8ee
if [ ! -d slatedb ]; then
  git clone -q https://github.com/slatedb/slatedb.git slatedb
fi
git -C slatedb checkout -q "$commit"
(cd slatedb && cargo build -q -p slatedb-uniffi --release)
lib=$PWD/slatedb/target/release
echo "export CGO_ENABLED=1 CGO_LDFLAGS=-L$lib LD_LIBRARY_PATH=$lib"
