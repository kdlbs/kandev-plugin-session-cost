#!/bin/sh
set -eu

validate_version() {
    python3 - "$1" <<'PY'
import re, sys
from pathlib import Path
v = sys.argv[1]
if not re.fullmatch(r'(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*)){2}-preview\.[1-9]\d*', v, re.ASCII):
    sys.exit('Expected X.Y.Z-preview.N')
current = re.search(r'^version: "([\d.]+)"$', Path('manifest.yaml').read_text(), re.M)[1]
if tuple(map(int, v.split('-')[0].split('.'))) <= tuple(map(int, current.split('.'))):
    sys.exit('Preview must target a future plugin release')
PY
}

case "$1" in
    validate) validate_version "$2"; exit ;;
    package) ;;
    *) exit 2 ;;
esac
version=${PREVIEW_VERSION-0.11.0-preview.1}
validate_version "$version"
target=assemble
mode=full
if [ "$2" = host ]; then
    target=assemble-host
    mode=host
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
sed -E "s/^version: .*/version: \"$version\"/; s/^min_kandev_version: .*/min_kandev_version: \"0.109.1\"/" manifest.yaml > "$tmp/manifest.yaml"
make "$target" VERSION="$version" PACKAGE_MANIFEST="$tmp/manifest.yaml"
file="kandev-session-cost-$version.tar.gz"
mkdir "$tmp/verify"
tar xzf "$file" -C "$tmp/verify"
grep -Fx -e "version: $version" -e "version: \"$version\"" "$tmp/verify/manifest.yaml"
grep -Fx -e 'min_kandev_version: 0.109.1' -e 'min_kandev_version: "0.109.1"' "$tmp/verify/manifest.yaml"
if [ "$mode" = host ]; then
    sh scripts/verify-package.sh "$tmp/verify" host "$(go env GOOS)-$(go env GOARCH)"
else
    sh scripts/verify-package.sh "$tmp/verify" full
fi
test "$(wc -c < "$file")" -le 104857600 || { echo "Archive exceeds Kandev URL size limit" >&2; exit 1; }
sha256sum "$file" > "$file.sha256"
