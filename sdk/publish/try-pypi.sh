#!/usr/bin/env bash
# Installs packages in an empty environment, as somebody else would, and uses them there:
#   sdk/publish/try-pypi.sh <python version> <file or name==version>...
# More settings for uv (another index) come from its own variables, such as UV_INDEX.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
python="$1"; shift
specs=(); for s in "$@"; do [ -f "$s" ] && s="$(realpath "$s")"; specs+=("$s"); done
cd "$(mktemp -d)"
uv venv --quiet --python "$python" env
bin=env/bin/python; [ -x "$bin" ] || bin=env/Scripts/python.exe
uv pip install --python "$bin" "${specs[@]}"
"$bin" -I "$here/try.py"
