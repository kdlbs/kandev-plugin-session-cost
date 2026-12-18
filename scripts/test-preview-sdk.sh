#!/bin/sh
set -eu
pin=$(cat .kandev-preview-ref)
sh scripts/preview-sdk.sh validate "$pin" "$pin" identical
for values in "main $pin ahead" "$pin 0000 ahead" "$pin $pin diverged" "$pin $pin behind"; do
  if sh scripts/preview-sdk.sh validate $values; then exit 1; fi
done
if sh scripts/preview-sdk.sh validate '' '' identical; then exit 1; fi
echo 'Preview pin checks passed'
