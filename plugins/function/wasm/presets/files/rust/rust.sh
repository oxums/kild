# Builds the crate that has $KILD_ENTRY, for compile.sh. $KILD_MANIFEST is its Cargo.toml,
# $KILD_KIND says whether the entry is a bin or a lib.
# It runs outside of /app, so that no .cargo/config.toml or rust-toolchain.toml of the function's counts.
export CARGO_BUILD_JOBS="$KILD_JOBS" CARGO_TERM_COLOR=never CARGO_TERM_PROGRESS_WHEN=never CARGO_NET_RETRY=1 CARGO_INCREMENTAL=0
json="$KILD_WORK/json" text="$KILD_WORK/text"
no_network='Could not resolve host|failed to download|failed to fetch|spurious network error|network failure|Couldn.t connect to server|Timeout was reached|--offline'

# The versions of a function without a Cargo.lock stay those of its first build.
root=$(cargo locate-project --workspace --message-format plain --manifest-path "$KILD_MANIFEST" 2>/dev/null)
lock="${root%Cargo.toml}Cargo.lock" kept=
if [ -n "$root" ] && [ ! -f "$lock" ]; then
  kept="$KILD_CACHE/Cargo.lock"
  [ ! -f "$kept" ] || cp "$kept" "$lock"
fi

# cargo tells changed files by their time only: a file of an older version may be older than its kept build.
find /app -type f -exec touch {} +

build() { # what a tool says goes to the log, its messages as JSON to $json
  if [ "$KILD_KIND" = lib ]; then set -- rustc --lib --crate-type cdylib "$@"; else set -- build --bins "$@"; fi
  { cargo "$@" --release --target wasm32-wasip2 --manifest-path "$KILD_MANIFEST" --message-format json >"$json"; echo $? >"$KILD_WORK/status"; } 2>&1 | tee "$text"
  return "$(cat "$KILD_WORK/status")"
}
build
code=$?
if [ $code != 0 ] && grep -Eq "$no_network" "$text"; then
  echo 'Trying again with the packages that are here already.'
  build --offline
  code=$?
fi
# Errors first: only the beginning of this file is kept, and a crate can have thousands of warnings.
grep '"reason":"compiler-message"' "$json" >"$KILD_WORK/messages"
grep '"level":"error' "$KILD_WORK/messages" >>"$KILD_DIAGNOSTICS"
grep -v '"level":"error' "$KILD_WORK/messages" >>"$KILD_DIAGNOSTICS"
# The same messages as text, for the log.
awk 'match($0, /"rendered":"(\\.|[^"\\])*"/) {
  s = substr($0, RSTART + 12, RLENGTH - 13)
  gsub(/\\\\/, "\001", s); gsub(/\\n/, "\n", s); gsub(/\\t/, "\t", s); gsub(/\\"/, "\"", s); gsub("\001", "\\", s)
  print s
}' "$KILD_DIAGNOSTICS"
[ $code = 0 ] || exit $code
[ -z "$kept" ] || cp "$lock" "$kept"
wasm=$(grep '"reason":"compiler-artifact"' "$json" | grep -F "\"src_path\":\"/app/$KILD_ENTRY\"" | grep -o '"/kild/cache/target/[^"]*\.wasm"' | tail -n 1 | tr -d '"')
if [ -z "$wasm" ]; then
  echo "cargo built no WebAssembly from $KILD_ENTRY"
  echo 'kild-diagnostic: {"kind":"rust-target","file":"'"$KILD_ENTRY"'"}' >>"$KILD_DIAGNOSTICS"
  exit 1
fi
cp "$wasm" "$KILD_WASM"
