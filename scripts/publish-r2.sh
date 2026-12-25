#!/bin/sh
# Publishes a GoReleaser dist/ to a Cloudflare R2 bucket in the layout install.sh and
# the self-updater (core/update) read:
#
# <url>'s path is the key prefix in the bucket: https://cdn.example.com/kild puts everything
# under kild/ (the custom domain serves the bucket's root).
#
#   <url>/install.sh                     the installer, defaulting to <url>
#   <url>/install.ps1                    the Windows CLI installer, defaulting to <url>
#   <url>/<channel>.txt                  "0.3.1": the channel's newest version (written last)
#   <url>/releases.json                  every release with the time it came out; instances on the
#                                        stable channel wait update.stable_delay (48 h) before taking one
#   <url>/v<version>/kild_<version>_linux_<arch>.tar.gz, .deb, .rpm, SHA256SUMS,
#                    kild-cli_<version>_<os>_<arch>.tar.gz (.zip on Windows),
#                    kild-tcp_<version>_<os>_<arch>.tar.gz (.zip on Windows; scripts/package-kild-tcp.sh),
#                    terraform-provider-kild_<version>_<os>_<arch>.zip (scripts/package-terraform.sh),
#                    SHA256SUMS.sigstore.json, *.sbom.json, NOTES.md
#
# Run by .github/workflows/release.yml after `goreleaser release --skip=publish`.
# Environment:
#   VERSION                 the release version without "v" (e.g. 0.3.1, 0.4.0-beta.1)
#   KILD_DOWNLOAD_URL       public URL of the bucket (e.g. https://dl.example.com), no trailing /
#   R2_BUCKET, R2_ACCOUNT_ID
#   AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY   an R2 API token with Object Read & Write on the bucket
#   KEEP_STABLE=3, KEEP_BETA=1, KEEP_NIGHTLY=1
#                           how many releases of each channel to keep (the newest; any a <channel>.txt
#                           names stays too); older ones leave the bucket and releases.json
#   DRY_RUN=1               print the uploads and deletions instead of doing them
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
KEEP_STABLE=${KEEP_STABLE:-3} KEEP_BETA=${KEEP_BETA:-1} KEEP_NIGHTLY=${KEEP_NIGHTLY:-1}
for v in KEEP_STABLE KEEP_BETA KEEP_NIGHTLY; do
	eval "n=\$$v"
	case $n in '' | *[!0-9]* | 0) die "$v=$n must be a whole number of at least 1 (the repository variable KILD_$v)." ;; esac
done
URL=${KILD_DOWNLOAD_URL%/}
PFX=$(printf '%s' "$URL" | sed -E 's#^[a-zA-Z]+://[^/]*/?##')
PFX=${PFX:+$PFX/}
[ -f dist/SHA256SUMS ] || die "dist/SHA256SUMS is missing: run goreleaser first (goreleaser release --clean --skip=publish)."
ls dist/kild_"$VERSION"_linux_*.tar.gz >/dev/null 2>&1 || die "dist/ has no kild_${VERSION}_linux_*.tar.gz: does the tag match VERSION=$VERSION?"
ls dist/kild-cli_"$VERSION"_windows_*.zip >/dev/null 2>&1 || die "dist/ has no kild-cli_${VERSION}_windows_*.zip: the kild-cli build in .goreleaser.yaml did not run (install.ps1 and the CLI's self-update need it)."
# kild-tcp is built before GoReleaser, which only adds its archives to SHA256SUMS (checksum.extra_files).
TCP=$(sh scripts/package-kild-tcp.sh check "$VERSION") || exit 1
for f in $TCP; do
	grep -qxF "$(sha256sum <"$f" | cut -d' ' -f1)  ${f##*/}" dist/SHA256SUMS ||
		die "dist/SHA256SUMS does not cover ${f##*/} as it is in ${f%/*}: goreleaser ran without it or with another build of it. Run goreleaser again with the five kild-tcp archives in place."
done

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
get() { # get <key> <file>: an empty file when the key is missing
	if [ "${DRY_RUN:-0}" = 1 ]; then
		curl -fsS "$URL/$1?date=$(date +%s)" 2>/dev/null >"$2" || : >"$2"
	else
		aws s3 cp "s3://$R2_BUCKET/$PFX$1" "$2" --endpoint-url "https://$R2_ACCOUNT_ID.r2.cloudflarestorage.com" --only-show-errors 2>/dev/null || : >"$2"
	fi
}
IMMUTABLE="public, max-age=31536000, immutable"
FRESH="public, max-age=60"

# Release notes the dashboard shows: the commits since the previous tag.
NOTES=$(mktemp)
trap 'rm -f "$NOTES" "$NOTES.sh" "$NOTES.ps1" "$NOTES.ps1.lf" "$NOTES.json" "$NOTES.keep" "$NOTES.ch"' EXIT
PREV=$(git describe --tags --abbrev=0 --match "v[0-9]*" "v$VERSION^" 2>/dev/null || true)
{
	printf '# Kild %s\n\n' "$VERSION"
	git log --no-merges --pretty='- %s' ${PREV:+"$PREV..v$VERSION"} 2>/dev/null | head -n 200
} >"$NOTES"

# 1. The version directory: everything a host needs before any pointer names it.
for f in dist/*.tar.gz dist/*.zip dist/*.deb dist/*.rpm dist/*.sbom.json dist/SHA256SUMS* $TCP bin/terraform/terraform-provider-kild_"$VERSION"_*; do # goreleaser --clean: only this version
	[ -f "$f" ] || continue
	put "$f" "v$VERSION/${f##*/}" "$IMMUTABLE"
done
put "$NOTES" "v$VERSION/NOTES.md" "$IMMUTABLE" "text/markdown; charset=utf-8"

# 2. The release history (a re-run keeps a release's first time, so its wait doesn't restart),
#    trimmed to the versions kept: the newest KEEP_<CHANNEL> of each channel, this one, and every
#    channel's pointer.
get releases.json "$NOTES.json"
: >"$NOTES.ch"
for ch in stable beta nightly; do
	[ "$ch" = "$CHANNEL" ] && continue # its pointer becomes this version
	get "$ch.txt" "$NOTES"
	head -n 1 "$NOTES" | tr -d '[:space:]' >>"$NOTES.ch"
	echo >>"$NOTES.ch"
done
python3 - "$NOTES.json" "$VERSION" "$NOTES.ch" "$NOTES.keep" "$KEEP_STABLE" "$KEEP_BETA" "$KEEP_NIGHTLY" <<'PY'
import json, sys, datetime
path, version, pointers, out = sys.argv[1:5]
keep = dict(zip(("stable", "beta", "nightly"), map(int, sys.argv[5:8])))
raw = open(path).read().strip()
doc = json.loads(raw) if raw else {"releases": []}
if not any(r.get("version") == version for r in doc["releases"]):
    now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    doc["releases"].append({"version": version, "published": now})

def order(v):  # semver precedence: a prerelease sorts before its release
    core, _, pre = v.partition("-")
    nums = [int(x) if x.isdigit() else 0 for x in (core.split(".") + ["0", "0"])[:3]]
    parts = [(0, int(p), "") if p.isdigit() else (1, 0, p) for p in pre.split(".")] if pre else []
    return (nums, 1 if not pre else 0, parts)

def channel(v):  # as core/update (Version.Channel)
    pre = v.partition("-")[2]
    return "nightly" if pre.startswith("nightly") else "beta" if pre else "stable"

names = sorted({r["version"] for r in doc["releases"]}, key=order, reverse=True)
kept = {version} | {p for p in open(pointers).read().split() if p}
for ch, n in keep.items():
    kept |= set([v for v in names if channel(v) == ch][:n])
doc["releases"] = sorted((r for r in doc["releases"] if r["version"] in kept), key=lambda r: order(r["version"]))
open(path, "w").write(json.dumps(doc, indent=1) + "\n")
open(out, "w").write("".join(v + "\n" for v in sorted(kept)))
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
	# install.ps1 (Windows CLI): the same two lines, in PowerShell. The checkout has CRLF
	# (.gitattributes), which would hide the lines from the $-anchored patterns: edit it as LF.
	tr -d '\r' <scripts/install.ps1 >"$NOTES.ps1.lf"
	sed -e "s|^\( *\$DefaultBase = \)'[^']*' # kild-release: base\$|\1'$URL' # kild-release: base|" \
		-e "s|^\( *\$ScriptUrl = \)'[^']*' # kild-release: script\$|\1'$URL/install.ps1' # kild-release: script|" \
		<"$NOTES.ps1.lf" >"$NOTES.ps1"
	grep -q "DefaultBase = '$URL' # kild-release: base\$" "$NOTES.ps1" || die "could not point install.ps1 at $URL: its 'kild-release: base' line changed."
	sed -i 's/$/\r/' "$NOTES.ps1" # back to CRLF, as .gitattributes keeps .ps1 files
	put "$NOTES.ps1" install.ps1 "$FRESH" "text/plain; charset=utf-8"
fi

# 4. Last: the channel pointer. Hosts see the release only once everything above is in place.
printf '%s\n' "$VERSION" >"$NOTES"
put "$NOTES" "$CHANNEL.txt" "$FRESH" "text/plain; charset=utf-8"
printf 'published kild %s to %s (%s channel)\n' "$VERSION" "$URL" "$CHANNEL"

# 5. Retention: remove release directories that are no longer kept (after the pointer moved).
if [ "${DRY_RUN:-0}" = 1 ]; then
	printf 'would keep: %s\n' "$(tr '\n' ' ' <"$NOTES.keep")"
	exit 0
fi
aws s3 ls "s3://$R2_BUCKET/${PFX}" --endpoint-url "https://$R2_ACCOUNT_ID.r2.cloudflarestorage.com" |
	sed -n 's#^ *PRE v\(.*\)/$#\1#p' | while read -r old; do
	grep -qxF "$old" "$NOTES.keep" && continue
	aws s3 rm "s3://$R2_BUCKET/${PFX}v$old/" --recursive --endpoint-url "https://$R2_ACCOUNT_ID.r2.cloudflarestorage.com" --only-show-errors
	printf 'removed kild %s (keeping %s stable, %s beta, %s nightly)\n' "$old" "$KEEP_STABLE" "$KEEP_BETA" "$KEEP_NIGHTLY"
done
