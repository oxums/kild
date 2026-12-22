#!/bin/sh
# Guards the slim CLI build (D175): `go build -tags usercli ./cmd/kild` must link
# no server code. Fails when the build pulls core/api, core/store, core/deploy,
# core/agent or any plugin, and names the import chain to cut.
#   sh scripts/check-usercli.sh
# Fix: gate the file with `//go:build !usercli`, or read the server type through
# a local view struct (cmd/kild/cli_views.go) instead of importing its package.
set -eu
cd "$(dirname "$0")/.."
bad='/(core/(api|store|deploy|agent)(/|$)|plugins/)'
deps=$(go list -deps -tags usercli ./cmd/kild)
hits=$(printf '%s\n' "$deps" | grep -E "$bad" || true)
if [ -n "$hits" ]; then
	echo "x the slim CLI build (-tags usercli) links server packages:" >&2
	printf '  %s\n' $hits >&2
	echo "  who imports them:" >&2
	go list -deps -tags usercli -f '{{.ImportPath}}: {{join .Imports " "}}' ./cmd/kild |
		grep -E "^github.com/lu2000luk/kild/" | grep -E " [^ ]*/(core/(api|store|deploy|agent)|plugins)( |/|\$)" | sed 's#github.com/lu2000luk/kild/##g; s/^/    /' | cut -c1-200 >&2
	echo "  fix: gate the file with //go:build !usercli, or use a local view struct (cmd/kild/cli_views.go)" >&2
	exit 1
fi
go vet -tags usercli ./cmd/kild
echo "ok: the usercli build links no server code ($(printf '%s\n' "$deps" | grep -c '^github.com/lu2000luk/kild/') kild packages)"
