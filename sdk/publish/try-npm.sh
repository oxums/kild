#!/usr/bin/env bash
# Installs packages in an empty folder, as somebody else would, and uses them there:
#   sdk/publish/try-npm.sh <file.tgz or name@version>...
# SIGNED=1 also checks the signatures and where they were built, for packages from the registry.
# TSC=1 also reads their types with TypeScript, which needs a newer Node than the packages do.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
specs=(); for s in "$@"; do [ -f "$s" ] && s="$(realpath "$s")"; specs+=("$s"); done
cd "$(mktemp -d)"
echo '{ "private": true, "type": "module" }' >package.json
npm install --no-audit --no-fund --engine-strict --ignore-scripts "${specs[@]}"
cp "$here/try.mjs" .
node try.mjs
[ ! "${SIGNED:-}" ] || npm audit signatures
[ "${TSC:-}" ] || exit 0
npm install --no-audit --no-fund --ignore-scripts typescript@7.0.2 @types/node@26
for p in node_modules/@kild/*; do
  name="@kild/$(basename "$p")"
  echo "import * as it from \"$name\"; export const all: object = it; // @ts-expect-error it has types
it.noSuchThing;" >"$(basename "$p").ts"
done
npx --no-install tsc --noEmit --strict --module nodenext --target es2022 --types node ./*.ts
echo "types: fine"
