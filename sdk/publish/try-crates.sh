#!/usr/bin/env bash
# Builds the project of `kild components new --lang rust` in an empty folder, with the crate instead of this repository:
#   sdk/publish/try-crates.sh <toolchain> <file.crate or version>
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
toolchain="$1" spec="$2"
[ ! -f "$spec" ] || spec="$(realpath "$spec")"
cd "$(mktemp -d)"
cp -R "$here/../rust/template/." .
if [ -f "$spec" ]; then
  mkdir crate && tar -xzf "$spec" -C crate --strip-components=1
  from='path = "crate"'
else
  from="version = \"=$spec\""
fi
sed -i.old "s/path = \"\.\.\"/$from/" Cargo.toml
grep -qF "$from" Cargo.toml || { echo "sdk/rust/template/Cargo.toml no longer says path = \"..\": change try-crates.sh with it" >&2; exit 1; }
echo '[workspace]' >>Cargo.toml
cargo "+$toolchain" build
echo "kild-component: builds with Rust $toolchain"
