#!/bin/sh
# Writes hello-egress-<version>.kpkg next to this file: the component and its libraries as one zip application.
# KILD names the kild program when it is not on the PATH, PYTHON the interpreter to build with.
# KILD_COMPONENT_SOURCE is for the tests in Kild's own repository: the folder of the SDK there.
# In a project of your own, pyproject.toml names the SDK, and two sources for it are an error.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
build=$here/build dist=$here/dist

fail() {
    echo "pack.sh: $1" >&2
    exit 1
}

kild=${KILD:-kild}
command -v "$kild" >/dev/null || fail "there is no \"$kild\", which writes the package. Install Kild, or say where it is: KILD=/path/to/kild sh pack.sh"

uv=$(command -v uv || true)
python=
for p in ${PYTHON:+"$PYTHON"} python3 python ${uv:+"$("$uv" python find --no-project '>=3.11' 2>/dev/null || true)"}; do
    if "$p" -c 'import sys; sys.exit(sys.version_info < (3, 11))' >/dev/null 2>&1; then
        python=$p
        break
    fi
done
[ -n "$python" ] || fail "there is no Python 3.11 or newer. Install one (\"uv python install 3.13\", or https://www.python.org/downloads/), or name it: PYTHON=/path/to/python3.13 sh pack.sh"

rm -rf "$build" "$dist"
mkdir -p "$build" "$dist/bin"
if [ -n "$uv" ]; then
    # For the lowest Python it runs on, not this one: a library may need another one only there.
    set -- "$uv" pip install --quiet --python "$python" --python-version "$(sed -n 's/^  python: *"\{0,1\}\([0-9.]*\).*/\1/p' "$here/manifest.yaml")"
elif "$python" -m pip --version >/dev/null 2>&1; then
    set -- "$python" -m pip install --quiet --disable-pip-version-check
else
    fail "there is neither uv nor pip, and one of them must fetch the libraries. Install uv (https://docs.astral.sh/uv/), or pip: \"$python -m ensurepip\", on Debian and Ubuntu \"apt install python3-pip\""
fi
"$@" --target "$build" ${KILD_COMPONENT_SOURCE:+"$KILD_COMPONENT_SOURCE"} "$here" || fail "the libraries could not be installed: the lines above say why"

# Compiled for this machine only, and used by the client side of connectrpc or not at all.
rm -rf "$build"/pyqwest* "$build"/protobuf_ext* "$build"/protobuf_py_ext* "$build"/opentelemetry* "$build"/bin "$build"/.lock
find "$build" -name __pycache__ -prune -exec rm -rf {} +
compiled=$(find "$build" -name '*.so' -o -name '*.pyd' -o -name '*.dylib')
[ -z "$compiled" ] || fail "these libraries have parts compiled for this machine, and Python cannot load those from a zip application. Use a library that is only Python, or call a program instead:
$compiled"

"$python" -m zipapp "$build" --compress --main main:main --output "$dist/bin/hello-egress.pyz"
cp "$here/manifest.yaml" "$dist/"
version=$(sed -n 's/^version: *//p' "$here/manifest.yaml")
"$kild" components pack "$dist" --output "$here/hello-egress-$version.kpkg"
