#!/bin/sh
# Builds the checked-in components: run it after changing guests/src. rustup
# takes the toolchain and its wasm32-wasip2 target from ../rust-toolchain.toml.
#   sh build.sh
set -eu
cd "$(dirname "$0")"
for name in starter probe wasi03 events component component-http spin; do
	cargo build --release --locked --target wasm32-wasip2 --features "$name"
	cp target/wasm32-wasip2/release/guests.wasm "../tests/guests/$name.wasm"
done
# The one a new function starts with is embedded in the server.
cp ../tests/guests/starter.wasm ../../../core/functions/starter/wasm/starter.wasm
ls -l ../tests/guests
