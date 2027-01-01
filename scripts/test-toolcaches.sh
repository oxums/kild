#!/bin/sh
# The build tools whose folders Kild keeps (D470), each for real in its own image: it installs in an empty home, its
# folder goes to the gateway, and in a second empty home, filled from there, it installs again without the internet.
# Those with compiled dependencies (-compiled) build a project at some commits, each on an empty machine: the program
# has to be that of the commit, and the dependencies are compiled once.
# Needs Linux, Docker and Go; all together about a minute.
#   sh scripts/test-toolcaches.sh              all of them
#   sh scripts/test-toolcaches.sh npm hex      some
set -u
cd "$(dirname "$0")/.."
images='npm node:24-alpine
yarn node:24-alpine
bun oven/bun:1-alpine
deno denoland/deno:alpine
cargo rust:1-slim
go golang:1.26-alpine
pip python:3.13-slim
uv ghcr.io/astral-sh/uv:python3.13-alpine
composer composer:2
bundler ruby:3.4-alpine
maven maven:3-eclipse-temurin-21-alpine
gradle gradle:8-jdk21-alpine
nuget mcr.microsoft.com/dotnet/sdk:8.0-alpine
hex elixir:1.18-alpine
rebar3 erlang:27-alpine
dart dart:3
cargo-compiled rust:1-slim
cargo-compiled-old rust:1.88-slim
mix-compiled elixir:1.20-alpine
mix-compiled-old elixir:1.17
rebar3-compiled erlang:27-alpine'
[ $# -gt 0 ] || set -- $(printf '%s\n' "$images" | cut -d' ' -f1)
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
CGO_ENABLED=0 GOOS=linux go test -c -o "$dir/toolcache.test" ./core/toolcache || exit 1
for t in "$@"; do
	image=$(printf '%s\n' "$images" | awk -v t="$t" '$1 == t {print $2}')
	[ -n "$image" ] || { echo "test-toolcaches: no image for $t here" >&2; exit 1; }
	(
		docker pull -q "$image" >/dev/null 2>&1 || docker pull -q "$image" >/dev/null
		docker run --rm -v "$dir/toolcache.test:/toolcache.test:ro" -e KILD_TEST_TOOLS="$t" -w /tmp --entrypoint /toolcache.test "$image" -test.v -test.run '^TestRealTools$' -test.timeout 4m >"$dir/$t.log" 2>&1
		echo $? >"$dir/$t.exit"
	) &
done
wait
bad=0
for t in "$@"; do
	if [ "$(cat "$dir/$t.exit" 2>/dev/null)" = 0 ]; then
		echo "ok   $t"
	else
		bad=1
		echo "FAIL $t"
		sed 's/^/     /' "$dir/$t.log" 2>/dev/null
	fi
done
exit $bad
