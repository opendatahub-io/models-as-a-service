#!/usr/bin/env bash
# Adds the file of each RHOAI release since 3.5.0 that has none, and compares the existing ones.
# The labels of a released image name the commit it was built from. The Red Hat catalog returns them
# without a login. Needs curl and jq.

set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

image=rhoai/odh-maas-api-rhel9
source=https://github.com/red-hat-data-services/models-as-a-service/archive
catalog=https://catalog.redhat.com/api/containers/v1/repositories/registry/registry.access.redhat.com/repository

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() {
  echo "error: $*" >&2
  exit 1
}

# list_migrations prints the migrations in a directory in the format of db/schema/migrations.sum, lowest
# number first. set -e is off inside an if, so it returns its errors itself.
list_migrations() {
  local file name checksum
  for file in "$1"/*.up.sql; do
    checksum=$(sha256sum <"$file") || return 1
    name=$(basename "$file" .up.sql)
    [[ $name =~ ^[0-9]+_ ]] || return 1
    printf '%04d %s %s\n' "$((10#${name%%_*}))" "${name#*_}" "${checksum%% *}"
  done | sort -n
}

curl -fsSL --retry 3 --max-time 60 "$catalog/$image/images?page_size=100&filter=architecture%3D%3Damd64" >"$work/images.json"
jq -e '.total == (.data | length)' "$work/images.json" >/dev/null || fail "the catalog returned only some of the images"
jq -r '.data[]
  | ([.parsed_data.labels[]? | select(.name == "vcs-ref") | .value][0] // "none") as $commit
  | .repositories[].tags[]?.name
  | select(test("^v[0-9]+[.][0-9]+[.][0-9]+$")) | ltrimstr("v")
  | select((split(".") | map(tonumber)) >= [3, 5, 0])
  | "\(.) \($commit)"' "$work/images.json" | sort -uV >"$work/releases"
[[ -s $work/releases ]] || fail "the catalog returned no releases"

result=0
# problem reports a release that can't be recorded. The loop goes on with the next one.
problem() {
  echo "$1: $2" >&2
  result=1
}

while read -r version commit; do
  if [[ ! $commit =~ ^[0-9a-f]{40}$ ]]; then
    problem "$version" "the image doesn't name its commit"
    continue
  fi
  status=$(curl -sSL --retry 3 --max-time 60 -o "$work/source.tar.gz" -w '%{http_code}' "$source/$commit.tar.gz") || status="no answer"
  if [[ $status == 404 && -f $version.txt ]]; then
    echo "$version: not compared, its commit isn't on GitHub"
    continue
  elif [[ $status == 404 ]]; then
    problem "$version" "its commit isn't on GitHub. Make the file from the source in registry.redhat.io/$image:v$version-source"
    continue
  elif [[ $status != 200 ]]; then
    problem "$version" "GitHub returned $status for its source"
    continue
  fi

  mkdir "$work/$version"
  if ! tar xzf "$work/source.tar.gz" -C "$work/$version" --strip-components=1 "models-as-a-service-$commit/maas-api/db/schema"; then
    problem "$version" "its source has no migrations"
    continue
  fi
  if ! list_migrations "$work/$version/maas-api/db/schema" >"$work/$version.txt"; then
    problem "$version" "its migrations can't be read"
    continue
  fi

  if [[ ! -f $version.txt ]]; then
    cp "$work/$version.txt" "$version.txt"
    echo "$version: added"
  elif diff -u "$version.txt" "$work/$version.txt"; then
    echo "$version: same"
  else
    problem "$version" "differs from the released source"
  fi
done <"$work/releases"
exit "$result"
