#!/bin/sh
set -eu

validate() {
    [ "${#1}" = 40 ] && ! echo "$1" | grep -q '[^0-9a-f]' && [ "$1" = "$2" ] &&
        { [ "$3" = identical ] || [ "$3" = ahead ]; }
}
if [ "$1" = validate ]; then
    validate "$2" "$3" "$4"
    exit $?
fi

pin=$(cat .kandev-preview-ref)
validate "$pin" "$pin" identical || exit 1
core=${KANDEV_PREVIEW_ROOT:-"$PWD/.build/preview-$pin"}
if [ ! -d "$core" ]; then
    mkdir -p "$core"
    git -C "$core" init -q
    git -C "$core" sparse-checkout set pluginsdk
    git -C "$core" remote add origin https://github.com/kdlbs/kandev.git
    git -C "$core" fetch --filter=blob:none --depth=1 origin "$pin"
    git -C "$core" checkout -q --detach FETCH_HEAD
fi
head=$(git -C "$core" rev-parse HEAD)
status=$(gh api "repos/kdlbs/kandev/compare/$pin...main" --jq .status)
validate "$pin" "$head" "$status" || { echo 'Preview requires the pinned commit on Kandev main' >&2; exit 1; }
test -z "$(git -C "$core" status --porcelain --untracked-files=all -- pluginsdk)"
sdk=$(cd "$core/pluginsdk" && pwd -P)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GOWORK=off
export PACK_GOFLAGS="${GOFLAGS-}"
cp go.mod "$tmp/preview.mod"
cp go.sum "$tmp/preview.sum"
export GOFLAGS="${GOFLAGS-} -modfile=$tmp/preview.mod"
module=github.com/kdlbs/kandev/pluginsdk
go mod edit -json | python3 -c 'import json,sys; sys.exit(bool(json.load(sys.stdin)["Replace"]))'
go mod edit -replace "$module=$sdk"
test "$(go list -m -f '{{.Dir}}' "$module")" = "$sdk"
go mod tidy
go mod edit -dropreplace "$module"
diff -u go.mod "$tmp/preview.mod"
grep -v "^$module " go.sum > "$tmp/expected.sum"
diff -u "$tmp/expected.sum" "$tmp/preview.sum"
go mod edit -replace "$module=$sdk"
echo "Verified Kandev $head SDK at $sdk"
case "$1" in
    check) make vet test ;;
    host|full)
        pack=${KANDEV_PACK_ROOT:-../kandev-pack}
        test "$(git -C "$pack" rev-parse HEAD)" = "$(cat .kandev-pack-ref)"
        sh scripts/preview-release.sh package "$1" ;;
    *) exit 2 ;;
esac
