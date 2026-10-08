#!/usr/bin/env bash
# Keeps the newest KEEP build-* images of a GHCR container package (and the
# one "latest" points at) and deletes every other version: a private
# repository has a small packages quota and every push to main publishes an
# image. A multi-platform image is an index with a manifest per platform
# (and attestations), all versions of their own: the children of a kept
# index are kept, everything else goes, the children of a deleted one too.
#
#   OWNER=Octanium91 PACKAGE=home-bot-go KEEP=5 scripts/release/ghcr-prune.sh
#
# Needs gh (GH_TOKEN with packages: write), jq, and docker logged in to
# ghcr.io (to read the indexes).
set -euo pipefail

owner=${OWNER:?OWNER is the user that owns the package}
package=${PACKAGE:?PACKAGE is the name of the container package}
keep=${KEEP:-5}
image="ghcr.io/${owner,,}/$package"
api="/users/$owner/packages/container/$package/versions"

# id <TAB> digest <TAB> tags (comma separated)
versions=$(gh api --paginate "$api?per_page=100" \
  --jq '.[] | [.id, .name, ((.metadata.container.tags // []) | join(","))] | @tsv')

tagged() { # the digest of the version tagged $1
  printf '%s\n' "$versions" | awk -F'\t' -v t="$1" '{n = split($3, a, ","); for (i = 1; i <= n; i++) if (a[i] == t) print $2}'
}

builds=$(printf '%s\n' "$versions" | awk -F'\t' '{print $3}' | tr ',' '\n' \
  | grep -E '^build-[0-9]+$' | sort -t- -k2 -n | tail -n "$keep" || true)

kept=()
for tag in $builds latest; do
  digest=$(tagged "$tag")
  [ -n "$digest" ] || continue
  kept+=("$digest")
  while read -r child; do
    [ -n "$child" ] && kept+=("$child")
  done < <(docker buildx imagetools inspect --raw "$image@$digest" | jq -r '.manifests[]?.digest')
done
if [ ${#kept[@]} -eq 0 ]; then
  echo "nothing tagged build-* or latest: nothing deleted"
  exit 0
fi

deleted=0
while IFS=$'\t' read -r id digest tags; do
  [ -n "$id" ] || continue
  if printf '%s\n' "${kept[@]}" | grep -qxF "$digest"; then
    continue
  fi
  echo "delete $digest ${tags:-(untagged)}"
  gh api -X DELETE "$api/$id" >/dev/null
  deleted=$((deleted + 1))
done <<< "$versions"
echo "kept ${#kept[@]} versions (builds: $(echo $builds)), deleted $deleted"
