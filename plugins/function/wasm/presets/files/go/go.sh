# Builds the Go package of $KILD_ENTRY, for compile.sh. $KILD_MODULE is the folder of its go.mod.
export GOFLAGS="-trimpath -buildvcs=false -tags=timetzdata -p=$KILD_JOBS" GOMEMLIMIT="${KILD_MEMORY_MB}MiB" GOTOOLCHAIN=local GOTELEMETRY=off
wasi=go.bytecodealliance.org/wasi
text="$KILD_WORK/text" kept="$KILD_CACHE/go-module" locked=1
no_network='dial tcp|no such host|i/o timeout|connection refused|network is unreachable|TLS handshake timeout|server misbehaving'
echo "kild-folder: $(dirname -- "$KILD_ENTRY")" >>"$KILD_DIAGNOSTICS"

said() { # runs a command, shows what it says and keeps it in $text
  { "$@"; echo $? >"$KILD_WORK/status"; } 2>&1 | tee "$text"
  return "$(cat "$KILD_WORK/status")"
}
tidy() {
  (cd "$KILD_MODULE" && said env GOFLAGS="$GOFLAGS -mod=mod" go mod tidy) && return
  code=$?
  grep -Eq "$no_network" "$text" || return $code
  echo 'Trying again with the modules that are here already.'
  (cd "$KILD_MODULE" && said env GOFLAGS="$GOFLAGS -mod=mod" GOPROXY=off go mod tidy)
}
folder() { (cd "$KILD_MODULE" && GOFLAGS="$GOFLAGS -mod=mod" go list -m -f '{{.Dir}}' $wasi 2>"$KILD_WORK/why"); }

# The versions of a function without a go.sum stay those of its first build.
if [ ! -f "$KILD_MODULE/go.sum" ] || [ "$KILD_OWN_MODULE" = 0 ]; then
  locked=0
  cp "$KILD_MODULE/go.mod" "$KILD_WORK/go.mod"
  if cmp -s "$kept/asked" "$KILD_WORK/go.mod"; then
    cp "$kept/go.mod" "$kept/go.sum" "$KILD_MODULE/"
  elif [ "$KILD_OWN_MODULE" = 1 ]; then
    tidy
  fi
fi

build() {
  if at=$(folder) && [ -z "$at" ]; then # known, but not downloaded: componentize-go reads the module's WIT files
    (cd "$KILD_MODULE" && go mod download $wasi)
    at=$(folder)
  fi
  if [ ! -d "$at/wit" ] && [ -s "$KILD_WORK/why" ] && ! grep -q 'not a known dependency' "$KILD_WORK/why"; then
    cp "$KILD_WORK/why" "$text" # a broken go.mod, or one that wants a newer Go
    cat "$text"
    return 1
  fi
  if [ ! -d "$at/wit" ]; then
    echo "go.mod does not ask for $wasi, which connects a Go function to HTTP" >"$text"
    cat "$text"
    echo 'kild-diagnostic: {"kind":"go-wasi"}' >>"$KILD_DIAGNOSTICS"
    return 1
  fi
  (cd "/app/$(dirname -- "$KILD_ENTRY")" && said componentize-go -d "$at/wit" -w bytecodealliance:wasi/wasip2 build -o "$KILD_WASM")
}
build
code=$?
if [ $code != 0 ] && [ $locked = 0 ] && grep -Eq 'no required module provides|missing go.sum entry|updates to go.mod needed|does not ask for' "$text"; then
  # The code asks for a module that the kept go.mod does not have yet. diagnostics.go drops what was said before this line.
  echo 'Trying again with the modules that the code asks for.'
  tidy
  sed -i '/"kind":"go-wasi"/d' "$KILD_DIAGNOSTICS"
  build
  code=$?
fi
if [ $code = 0 ] && [ $locked = 0 ]; then
  mkdir -p "$kept"
  cp "$KILD_MODULE/go.mod" "$KILD_MODULE/go.sum" "$kept/"
  cp "$KILD_WORK/go.mod" "$kept/asked"
fi
exit $code
