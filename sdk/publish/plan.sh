#!/usr/bin/env bash
# Says what an upload would be, for the workflow packages.yml: sdk/publish/plan.sh <folder of pack.sh> "<registry> <package>"
# Prints registry, package, version, environment and the checksums as GitHub's outputs, and refuses what cannot work.
set -euo pipefail
cd "$1"
read -r registry package <<<"$2"
no() { echo "::error::$1" >&2; exit 1; }
[ "${GITHUB_REF:-}" = refs/heads/master ] || no "Packages are only uploaded from master, and this is ${GITHUB_REF:-not GitHub}. Choose the branch master under Run workflow."
environment="$registry"
case "$registry" in
  npm)
    name="${package#@}"; name="${name/\//-}"
    files=(npm/"$name"-[0-9]*.tgz); version="${files[0]#npm/"$name"-}"; version="${version%.tgz}"
    page="https://registry.npmjs.org/${package/\//%2f}/$version" ;;
  pypi | test.pypi)
    name="${package//-/_}"
    files=(pypi/"$name"-*.whl pypi/"$name"-*.tar.gz); version="${files[1]#pypi/"$name"-}"; version="${version%.tar.gz}"
    environment="pypi-$package"
    page="https://$registry.org/pypi/$package/$version/json" ;;
  crates.io)
    files=(crates/"$package"-[0-9]*.crate); version="${files[0]#crates/"$package"-}"; version="${version%.crate}"
    page="https://crates.io/api/v1/crates/$package/$version" ;;
  *) no "No registry is called $registry" ;;
esac
for f in "${files[@]}"; do [ -f "$f" ] || no "$f was not built: is $package in sdk/publish/pack.sh?"; done
status="$(curl -sS -o /dev/null -w '%{http_code}' --retry 3 -A 'package release check' "$page")"
case "$status" in
  404) ;;
  200) no "$package $version is already on $registry, and a version can never be uploaded twice. Raise the version first (sdk/PUBLISHING.md)." ;;
  *) no "$registry answered $status to the question whether $package $version is there. Run this again later." ;;
esac
# GitHub makes a missing environment by itself, and then nobody is asked.
rules="$(curl -sSf --retry 3 ${GITHUB_TOKEN:+-H "Authorization: Bearer $GITHUB_TOKEN"} "https://api.github.com/repos/$GITHUB_REPOSITORY/environments/$environment" | jq -r '[.protection_rules[].type] | join(" ")')" || rules=
case " $rules " in *" required_reviewers "*) ;; *) no "The environment $environment asks nobody for an approval. Add a required reviewer: repository settings > Environments (sdk/PUBLISHING.md)." ;; esac
echo "registry=$registry"
echo "package=$package"
echo "version=$version"
echo "environment=$environment"
echo "sums<<END"
sha256sum "${files[@]}"
echo "END"
