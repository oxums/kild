# Runs the build of one language, sh compile.sh <language>, and leaves in /kild-function:
#   app.wasm  the component, only when it worked
#   out       what went wrong for diagnostics.go, then what the tools printed, cut in the middle
#   code      the exit status
# It ends with 0 whatever the function's code does: the server reads the three files.
cache=/kild/cache
work=/tmp/kild
rm -rf "$work" /kild-function
mkdir -p "$work" "$cache" /kild-function

# BuildKit has no limit for one cache mount. This one starts again when it is over its size, too
# old, or of another toolchain, from what the toolchain image has for everybody. .kild is written
# last: without it the last filling was cut short.
now=$(date +%s) toolchain='' since=''
[ ! -f "$cache/.kild" ] || read -r toolchain since <"$cache/.kild"
case $since in '' | *[!0-9]* | ????????????*) since=0 ;; esac
full=''
if [ "$KILD_CACHE_KB" -gt 0 ] && [ "$(du -sk "$cache" 2>/dev/null | cut -f1)" -gt "$KILD_CACHE_KB" ]; then full=1; fi
if [ "$KILD_CACHE_SECONDS" -gt 0 ] && [ $((now - since)) -gt "$KILD_CACHE_SECONDS" ]; then full=1; fi
if [ -n "$full" ] || [ "$toolchain" != "$KILD_TOOLCHAIN" ] || [ "$since" -gt "$now" ]; then
  find "$cache" -mindepth 1 -delete
  [ ! -d /kild/seed ] || cp -a --reflink=auto /kild/seed/. "$cache/"
  echo "$KILD_TOOLCHAIN $now" >"$cache/.kild"
fi

export KILD_WASM="$work/app.wasm" KILD_DIAGNOSTICS="$work/diagnostics" KILD_WORK="$work" KILD_CACHE="$cache"
: >"$KILD_DIAGNOSTICS"
cd /kild || exit 0
part=$((KILD_LOG_BYTES / 4))
{
  case $1 in
  javascript) node --max-old-space-size="$KILD_MEMORY_MB" /kild/run/javascript.mjs ;;
  python) python -I /kild/run/python.py ;;
  *) sh "/kild/run/$1.sh" ;;
  esac
  echo $? >"$work/code"
} 2>&1 | tee /dev/stderr | {
  head -c "$part" >"$work/first"
  tail -c "$part" >"$work/last"
}

code=$(cat "$work/code" 2>/dev/null)
case $code in '' | *[!0-9]*) code=1 ;; esac
if [ "$code" = 0 ] && { [ ! -f "$KILD_WASM" ] || [ -L "$KILD_WASM" ]; }; then code=1; fi
{
  head -c $((part * 2)) "$KILD_DIAGNOSTICS"
  echo
  cat "$work/first"
  [ "$(wc -c <"$work/last")" -lt "$part" ] || printf '\n[some of the output is left out here]\n'
  tail -c "$part" "$work/last" # of a file: from a pipe, some versions of tail keep more
  [ "$code" = 0 ] || printf '\nkild-exit: %s\n' "$code"
} >/kild-function/out
[ "$code" != 0 ] || cp "$KILD_WASM" /kild-function/app.wasm || code=1
echo "$code" >/kild-function/code
exit 0
