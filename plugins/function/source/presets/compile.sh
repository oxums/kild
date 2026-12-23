# Kild runs a function's compiler through this: sh compile.sh <setting> <its value in MB> <command...>
# Its output comes at the end, and when it failed, the user's file and line come first.
setting=$1 mb=$2
shift 2
log=$(mktemp)
"$@" >"$log" 2>&1
code=$?
if [ "$code" != 0 ]; then
  # file:line[:column]: message, from what each compiler writes:
  #   go      ./function.go:12:5: undefined: x
  #   rustc   error[E0425]: cannot find value `x`   and in the next line   --> /app/src/lib.rs:12:5
  #   javac   /app/Function.java:12: error: ';' expected
  #   maven   [ERROR] /app/src/main/java/Function.java:[12,5] ';' expected
  #   dotnet  /app/Function.cs(12,5): error CS0103: The name 'x' does not exist [/app/function.csproj]
  first=$(awk '
    /^error(\[[A-Z0-9]+\])?: / { rust = $0 }
    /^ +--> / && rust != "" { sub(/^ +--> /, ""); print $0 ": " rust; exit }
    /^\[ERROR\] .*:\[[0-9]+,[0-9]+\] / { sub(/^\[ERROR\] /, ""); sub(/:\[/, ":"); sub(/,/, ":"); sub(/\] /, ": "); print; exit }
    /\([0-9]+,[0-9]+\): error / { sub(/ \[[^][]*proj\]$/, ""); sub(/^ +/, ""); at = match($0, /\([0-9]+,[0-9]+\): error /); pos = substr($0, at + 1); sub(/,/, ":", pos); sub(/\)/, "", pos); print substr($0, 1, at - 1) ":" pos; exit }
    /^[^ ].*\.(go|java):[0-9]+(:[0-9]+)?: / { print; exit }
  ' "$log" | sed -e 's|^/app/||' -e 's|^\./||')
  [ -z "$first" ] || printf '%s\n\n' "$first"
  # An error at a line is one of the code, which may well be about an OutOfMemoryError.
  if [ "$code" = 137 ] || { [ -z "$first" ] && grep -Eq 'OutOfMemory|out of memory|memory allocation of [0-9]+ bytes failed|Cannot allocate memory|signal: killed|signal:? 9|SIGKILL|insufficient memory|Killed$' "$log"; }; then
    echo "The compiler ran out of memory. It may use $mb MB: $setting in Settings > Components > Source functions."
    echo "If its own limit stopped it (OutOfMemory), raise $setting. If the server's memory ran out (killed), lower it or give the server more memory."
    echo
  fi
fi
cat "$log"
rm -f "$log"
exit "$code"
