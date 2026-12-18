#!/bin/sh
set -eu
tag=${1:?expected a preview tag}
repo=kdlbs/kandev-plugin-session-cost
version=${tag#v}
test "$tag" = "v$version"
sh scripts/preview-release.sh validate "$version"
file="kandev-session-cost-$version.tar.gz"
base="https://github.com/$repo/releases/download/$tag"
test "$(gh api "repos/$repo/releases/tags/$tag" --jq '.prerelease and (.draft | not)')" = true
test "$(gh api "repos/$repo/releases/latest" --jq .tag_name)" != "$tag"
dest=${PREVIEW_DOWNLOAD_DIR:-.build/download}
mkdir -p "$dest"
cd "$dest"
curl -fsSL --retry 3 "$base/$file" -o "$file"
curl -fsSL --retry 3 "$base/$file.sha256" -o "$file.sha256"
sha256sum "$file" | cmp - "$file.sha256"
test "$(wc -c < "$file")" -le 104857600
tar -xOf "$file" manifest.yaml | grep -Fx -e "version: $version" -e "version: \"$version\""
sha256sum "$file"
echo "$base/$file"
