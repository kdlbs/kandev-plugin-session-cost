#!/bin/sh
set -eu

if [ "$#" -ne 4 ] && ! { [ "$#" -eq 5 ] && [ "$5" = --debug ]; }; then
	printf '%s\n' 'usage: build-plugin.sh GOOS GOARCH READER_BINARY OUTPUT [--debug]' >&2
	exit 2
fi

goos=$1
goarch=$2
reader_binary=$3
output=$4
asset_dir=server/reader_assets
asset_path=$asset_dir/source-reader.bin

if [ ! -s "$reader_binary" ]; then
	printf 'source reader binary not found: %s\n' "$reader_binary" >&2
	exit 1
fi

mkdir -p "$asset_dir" "$(dirname "$output")"
cleanup() {
	rm -f "$asset_path"
	rmdir "$asset_dir" 2>/dev/null || true
}
trap cleanup EXIT HUP INT TERM
cp "$reader_binary" "$asset_path"
if [ "${5-}" = --debug ]; then
	set --
else
	set -- -trimpath -ldflags="-s -w"
fi
GOOS=$goos GOARCH=$goarch go build "$@" -tags source_reader_embed -o "$output" ./server
