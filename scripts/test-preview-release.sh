#!/bin/sh
set -eu
check() { sh scripts/preview-release.sh validate "$1"; }
check 0.11.0-preview.1
for version in 0.11.0 0.11.0-preview.0 0.11.0-preview.01 0.11.0-preview.1/x 0.10.0-preview.2 v0.11.0-preview.1; do
    if check "$version"; then exit 1; fi
done
if sh scripts/verify-release-version.sh v0.11.0-preview.1 2>/dev/null; then exit 1; fi
grep -q "'!v\*-preview\.\*'" .github/workflows/release.yml
echo 'Preview release checks passed'

# Exercise the exact publication step with a local GitHub CLI double.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
sed -n '/^      - name: Publish verified preview/,${s/^          //p;}' .github/workflows/build.yml | sed -n '/^set -euo pipefail/,$ p' > "$tmp/publish"
test -s "$tmp/publish"
cat > "$tmp/gh" <<'MOCK'
#!/bin/sh
set -eu
echo "$*" >> requests
case "$*" in
    "api repos/kdlbs/kandev/releases/latest "*) echo v0.109.0 ;;
    "api repos/$GH_REPO/commits/main "*) echo "$GITHUB_SHA" ;;
    "api repos/$GH_REPO/git/matching-refs/"*) echo "${EXISTING-}" ;;
    "api repos/$GH_REPO/releases/latest "*) echo v0.10.0 ;;
    "release create "*) test -z "${INTERRUPT-}" ;;
    "release download "*) mkdir verify; cp *.tar.gz* verify/ ;;
    "release edit "*) echo public >> result ;;
    *) exit 1 ;;
esac
MOCK
chmod +x "$tmp/gh"
cd "$tmp"
export PATH="$tmp:$PATH" VERSION=0.11.0-preview.1 GH_REPO=example/plugin
export CORE=646780c2ebfc1aee72c57e29e9b9678f1246d198 GITHUB_SHA=example GITHUB_STEP_SUMMARY=summary
file="kandev-session-cost-$VERSION.tar.gz"
echo package > "$file"
sha256sum "$file" > "$file.sha256"
DIGEST=$(cut -d' ' -f1 "$file.sha256")
export DIGEST
if EXISTING=v1 bash publish; then exit 1; fi
if INTERRUPT=yes bash publish; then exit 1; fi
if DIGEST=$(printf '%064d' 0) bash publish 2>/dev/null; then exit 1; fi
test ! -f result
bash publish
test "$(cat result)" = public
grep -q 'release edit .*--prerelease --latest=false' requests
