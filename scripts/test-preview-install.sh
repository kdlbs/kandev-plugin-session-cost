#!/bin/sh
set -eu
version=${1:?expected a preview version}
sh scripts/preview-release.sh validate "$version"
plugin=$PWD
host=${KANDEV_HOST_ROOT:?set KANDEV_HOST_ROOT to the prepared Kandev source checkout}
export SESSION_COST_PACKAGE_PATH=${SESSION_COST_PACKAGE_PATH:-"$plugin/kandev-session-cost-$version.tar.gz"}
export SESSION_COST_EXPECT_ACTION=1 KANDEV_SERVER_HOST=127.0.0.1
export E2E_PORT_OFFSET=${E2E_PORT_OFFSET:-51}
export NODE_OPTIONS=--import=tsx TSX_TSCONFIG_PATH="$host/apps/web/tsconfig.json"
cd "$host/apps/web"
pnpm exec playwright test --config "$plugin/test/host-action-smoke.playwright.config.mjs" \
    --project=chromium --workers=1 --retries=0 historical-import-smoke.spec.mjs
