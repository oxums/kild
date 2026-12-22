#!/bin/sh
# Writes disk-<version>.kpkg next to this file: disk.py in the template's project, packed by the template's pack.sh.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
project=$here/build
rm -rf "$project"
mkdir "$project"
for file in pyproject.toml pack.sh; do
    sed 's/hello-egress/disk/g' "$here/../template/$file" >"$project/$file"
done
cp "$here/disk.py" "$project/main.py"
cp "$here/disk.manifest.yaml" "$project/manifest.yaml"
sh "$project/pack.sh"
mv "$project"/*.kpkg "$here/"
echo "moved to $here"
