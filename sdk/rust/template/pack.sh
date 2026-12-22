#!/bin/sh
# Writes <name>-<version>.kpkg next to this file: the component as static programs for Linux on amd64 and arm64.
# It runs on Linux, macOS and Windows (Git Bash) and needs no C compiler: Rust's own linker does the work.
# KILD names the kild program when it is not on the PATH.
set -eu
cd "$(dirname "$0")"

fail() {
    echo "pack.sh: $1" >&2
    exit 1
}

kild=${KILD:-kild}
command -v "$kild" >/dev/null || fail "there is no \"$kild\", which writes the package. Install Kild, or say where it is: KILD=/path/to/kild sh pack.sh"
command -v cargo >/dev/null || fail "there is no cargo. Install Rust from https://rustup.rs, open a new shell and run this again"
rust=$(rustc --print sysroot)/lib/rustlib
missing=
for target in x86_64-unknown-linux-musl aarch64-unknown-linux-musl; do
    [ -d "$rust/$target" ] || missing="$missing $target"
done
[ -z "$missing" ] || fail "Rust cannot build for$missing yet. Add it, then run this again:
  rustup target add$missing"

name=$(sed -n 's/^name = "\(.*\)"/\1/p' Cargo.toml | head -n 1)
version=$(sed -n 's/^version = "\(.*\)"/\1/p' Cargo.toml | head -n 1)
out=$(cargo metadata --format-version 1 --no-deps | sed 's/.*"target_directory":"\([^"]*\)".*/\1/; s/\\\\/\//g')
export CARGO_TARGET_X86_64_UNKNOWN_LINUX_MUSL_LINKER=rust-lld CARGO_TARGET_AARCH64_UNKNOWN_LINUX_MUSL_LINKER=rust-lld
export CARGO_PROFILE_RELEASE_STRIP=true

rm -rf dist
mkdir -p dist/bin
for arch in x86_64:amd64 aarch64:arm64; do
    target=${arch%:*}-unknown-linux-musl
    cargo build --release --bin "$name" --target "$target" || fail "the build for $target failed: the lines above say why. A crate with C code needs a C compiler for that system, so look for one that is only Rust (rustls with ring needs one, for example)"
    cp "$out/$target/release/$name" "dist/bin/$name-linux-${arch#*:}"
done
sed "s/^version: .*/version: $version/" manifest.yaml >dist/manifest.yaml
"$kild" components pack dist --output "$name-$version.kpkg"
