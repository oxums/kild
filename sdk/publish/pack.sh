#!/usr/bin/env bash
# Builds the packages the way they are uploaded (sdk/PUBLISHING.md): sdk/publish/pack.sh <folder> [npm|pypi|crates]
# Writes npm/*.tgz, pypi/*.whl with *.tar.gz, and crates/*.crate. Nothing in the repository changes.
set -euo pipefail
[ $# -ge 1 ] || { echo "Say where the packages go: sdk/publish/pack.sh <folder> [npm|pypi|crates]" >&2; exit 2; }
mkdir -p "$1"
out="$(cd "$1" && pwd)"
only="${2:-npm pypi crates}"
cd "$(dirname "$0")/.."

npm_packages() {
  (cd ts && bun install --frozen-lockfile)
  local tsc="$PWD/ts/node_modules/.bin/tsc" dir stage types
  mkdir -p "$out/npm"
  for dir in kv/ts queue/ts workflows/ts ts; do
    stage="$out/stage/$dir"
    rm -rf "$stage" && mkdir -p "$stage"
    types=(); [ "$dir" != ts ] || types=(--types node)
    (cd "$dir" && "$tsc" src/index.ts --ignoreConfig --rootDir src --outDir "$stage/dist" --declaration --strict \
      --target es2022 --lib es2023,dom,dom.iterable,dom.asynciterable --module nodenext --skipLibCheck "${types[@]}")
    if [ "$dir" = ts ]; then # already JavaScript with types (just gen)
      cp -R ts/src/gen "$stage/dist/gen"
      (cd "$stage/dist/gen/kild" && rm -r agent guest live node) # how Kild's own parts talk, nothing for a component
    fi
    cp LICENSE "$dir/README.md" "$stage/"
    # Inside the repository the packages are their sources, outside they are JavaScript.
    sed -e '/"types"/s#\./src/index\.ts#./dist/index.d.ts#' -e 's#\./src/index\.ts#./dist/index.js#' -e 's#"\./src/#"./dist/#' \
      "$dir/package.json" >"$stage/package.json"
    (cd "$stage" && npm pkg delete scripts devDependencies && npm pack --silent --pack-destination "$out/npm")
  done
  # It tells Kild its own version.
  grep -q "VERSION = \"$(node -p 'require("./workflows/ts/package.json").version')\"" workflows/ts/src/index.ts ||
    { echo "VERSION in sdk/workflows/ts/src/index.ts is not the version in its package.json. Make them the same." >&2; exit 1; }
}

pypi_packages() {
  local dir
  for dir in kv/python queue/python python; do
    uv build "$dir" --out-dir "$out/pypi" --build-constraints publish/build.txt --require-hashes
  done
  rm -f "$out/pypi/.gitignore"
}

crates_packages() { # try-crates.sh compiles it: no code of others runs beside finished packages
  mkdir -p "$out/crates"
  (cd rust && cargo package --locked --no-verify -p kild-component --target-dir "$out/target")
  cp "$out"/target/package/*.crate "$out/crates/"
}

for registry in $only; do "${registry}_packages"; done
