#!/bin/sh
# Publishes a GoReleaser dist/ to a Cloudflare R2 bucket in the layout install.sh and
# the self-updater (core/update) read:
#
# <url>'s path is the key prefix in the bucket: https://cdn.example.com/kild puts everything
# under kild/ (the custom domain serves the bucket's root).
#
#   <url>/install.sh                     the installer, defaulting to <url>
#   <url>/<channel>.txt                  "0.3.1": the channel's newest version (written last)
#   <url>/releases.json                  every release with the time it came out; instances on the
#                                        stable channel wait update.stable_delay (48 h) before taking one
#   <url>/v<version>/kild_<version>_linux_<arch>.tar.gz, .deb, .rpm, SHA256SUMS,
#                    SHA256SUMS.sigstore.json, *.sbom.json, NOTES.md
#
# Run by .github/workflows/release.yml after `goreleaser release --skip=publish`.
# Environment:
#   VERSION                 the release version without "v" (e.g. 0.3.1, 0.4.0-beta.1)
#   KILD_DOWNLOAD_URL       public URL of the bucket (e.g. https://dl.example.com), no trailing /
#   R2_BUCKET, R2_ACCOUNT_ID
#   AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY   an R2 API token with Object Read & Write on the bucket
#   DRY_RUN=1               print the uploads instead of doing them
set -eu

die() { printf 'publish-r2: %s\n' "$*" >&2; exit 1; }
# Values pasted into the GitHub settings often carry a trailing newline; none of these may hold whitespace.
for v in VERSION KILD_DOWNLOAD_URL R2_BUCKET R2_ACCOUNT_ID AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY; do
	eval "[ -z \"\${$v+x}\" ] || $v=\$(printf '%s' \"\$$v\" | tr -d '[:space:]')"
done
export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY 2>/dev/null || :
for v in VERSION KILD_DOWNLOAD_URL R2_BUCKET R2_ACCOUNT_ID; do
	eval "[ -n \"\${$v:-}\" ]" || die "$v is not set. Set it in the repository (Settings → Secrets and variables → Actions); see site/src/content/docs/guides/releasing.mdx."
done
VERSION=${VERSION#v}
URL=${KILD_DOWNLOAD_URL%/}
PFX=$(printf '%s' "$URL" | sed -E 's#^[a-zA-Z]+://[^/]*/?##')
PFX=${PFX:+$PFX/}
[ -f dist/SHA256SUMS ] || die "dist/SHA256SUMS is missing: run goreleaser first (goreleaser release --clean --skip=publish)."
ls dist/kild_"$VERSION"_linux_*.tar.gz >/dev/null 2>&1 || die "dist/ has no kild_${VERSION}_linux_*.tar.gz: does the tag match VERSION=$VERSION?"

# The channel rule matches core/update (Version.Channel): -nightly… is nightly, any other prerelease is beta.
case $VERSION in
*-nightly*) CHANNEL=nightly ;;
*-*) CHANNEL=beta ;;
*) CHANNEL=stable ;;
esac

# R2 rejects the checksum headers aws-cli 2.23+ sends by default.
export AWS_REQUEST_CHECKSUM_CALCULATION=when_required AWS_RESPONSE_CHECKSUM_VALIDATION=when_required
export AWS_DEFAULT_REGION=auto
put() { # put <file> <key> <cache-control> [content-type]
	set -- "$1" "$2" "$3" "${4:-}"
	if [ "${DRY_RUN:-0}" = 1 ]; then
		printf 'would upload %s → s3://%s/%s%s (%s)\n' "$1" "$R2_BUCKET" "$PFX" "$2" "$3"
		return
	fi
	aws s3 cp "$1" "s3://$R2_BUCKET/$PFX$2" --endpoint-url "https://$R2_ACCOUNT_ID.r2.cloudflarestorage.com" \
		--cache-control "$3" ${4:+--content-type "$4"} --only-show-errors
}
IMMUTABLE="public, max-age=31536000, immutable"
FRESH="public, max-age=60"

# Release notes the dashboard shows: the commits since the previous tag.
NOTES=$(mktemp)
trap 'rm -f "$NOTES" "$NOTES.sh" "$NOTES.json"' EXIT
PREV=$(git describe --tags --abbrev=0 "v$VERSION^" 2>/dev/null || true)
{
	printf '# Kild %s\n\n' "$VERSION"
	git log --no-merges --pretty='- %s' ${PREV:+"$PREV..v$VERSION"} 2>/dev/null | head -n 200
} >"$NOTES"

# 1. The version directory: everything a host needs before any pointer names it.
for f in dist/*.tar.gz dist/*.zip dist/*.deb dist/*.rpm dist/*.sbom.json dist/SHA256SUMS*; do # goreleaser --clean: only this version
	[ -f "$f" ] || continue
	put "$f" "v$VERSION/${f#dist/}" "$IMMUTABLE"
done
put "$NOTES" "v$VERSION/NOTES.md" "$IMMUTABLE" "text/markdown; charset=utf-8"

# 2. The release history (a re-run keeps a release's first time, so its wait doesn't restart).
S3="s3://$R2_BUCKET/${PFX}releases.json"
if [ "${DRY_RUN:-0}" = 1 ]; then
	curl -fsS "$URL/releases.json" 2>/dev/null >"$NOTES.json" || : >"$NOTES.json"
else
	aws s3 cp "$S3" "$NOTES.json" --endpoint-url "https://$R2_ACCOUNT_ID.r2.cloudflarestorage.com" --only-show-errors 2>/dev/null || : >"$NOTES.json"
fi
python3 - "$NOTES.json" "$VERSION" <<'PY'
import json, sys, datetime
path, version = sys.argv[1], sys.argv[2]
raw = open(path).read().strip()
doc = json.loads(raw) if raw else {"releases": []}
if not any(r.get("version") == version for r in doc["releases"]):
    now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    doc["releases"].append({"version": version, "published": now})
open(path, "w").write(json.dumps(doc, indent=1) + "\n")
PY
put "$NOTES.json" releases.json "$FRESH" "application/json"

# 3. The installer, defaulting to this site (only on stable, so `curl … | sh` installs stable code).
if [ "$CHANNEL" = stable ]; then
	sed -e "s|^DEFAULT_BASE_URL=.* # kild-release: base\$|DEFAULT_BASE_URL=$URL # kild-release: base|" \
		-e "s|^SCRIPT_URL=.* # kild-release: script\$|SCRIPT_URL=\${KILD_SCRIPT_URL:-$URL/install.sh} # kild-release: script|" \
		scripts/install.sh >"$NOTES.sh"
	grep -q "^DEFAULT_BASE_URL=$URL # kild-release: base\$" "$NOTES.sh" || die "could not point install.sh at $URL: its 'kild-release: base' line changed."
	sh -n "$NOTES.sh" || die "the rewritten install.sh does not parse."
	put "$NOTES.sh" install.sh "$FRESH" "text/x-shellscript; charset=utf-8"
fi

# 4. Last: the channel pointer. Hosts see the release only once everything above is in place.
printf '%s\n' "$VERSION" >"$NOTES"
put "$NOTES" "$CHANNEL.txt" "$FRESH" "text/plain; charset=utf-8"
printf 'published kild %s to %s (%s channel)\n' "$VERSION" "$URL" "$CHANNEL"
