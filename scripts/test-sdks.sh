#!/bin/sh
# Builds and unit-tests the Rust and Python component SDKs, then drives a component of every SDK through
# sdk/BEHAVIOUR.md (test/sdkcheck). Called by `just test-sdks [go,ts,rust,python]`.
# Without a list, a language whose tools are missing is skipped; a named one must be there.
set -eu
langs="${1:-}"

# wants <language> <tool>: run its part?
wants() {
	case ",${langs:-go,ts,rust,python}," in *",$1,"*) ;; *) return 1 ;; esac
	command -v "$2" >/dev/null && return 0
	if [ -n "$langs" ]; then
		echo "test-sdks: $1 needs $2, which is not on PATH. Install it, or leave $1 out: just test-sdks go" >&2
		exit 1
	fi
	echo "· skipped the $1 SDK: $2 is not on PATH"
	return 1
}

if wants rust cargo; then
	(cd sdk/rust && cargo test --locked --workspace --all-features && cargo build --locked --workspace --all-features --bins --examples)
fi
if wants python uv; then
	(cd sdk/python && uv sync --locked && uv run pytest -q)
fi
KILD_SDK_CHECK="$langs" go test ./test/sdkcheck/ ./sdk/... -count=1 -timeout 10m
