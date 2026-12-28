#!/bin/sh
# The page and the browser that TestRealIncus/display looks at a machine's screen with, in <directory>.
#   sh scripts/test-display.sh <directory>
set -eu
dir=${1:?where to put it}
src=plugins/container/kvm/testdata/display
rm -rf "$dir"
mkdir -p "$dir"
(cd web && bun build "../$src/page.ts" --target browser --outfile "../$dir/page.js")
cp "$src/index.html" "$src/drive.mjs" "$dir/"
(cd "$dir" && echo '{"private":true}' >package.json && bun add --exact playwright-core@1.66.0)
