#!/bin/zsh
# Build livesub-apple-stt into ~/Library/Application Support/livesub-apple-stt/bin (or $1).
# Info.plist is embedded (__TEXT,__info_plist) so the binary has a stable bundle id; ad-hoc signed.
set -e
D=${0:A:h}
OUT=${1:-$HOME/Library/Application Support/livesub-apple-stt/bin}
mkdir -p "$OUT"
xcrun swiftc -O -swift-version 5 -o "$OUT/livesub-apple-stt" "$D/main.swift" \
  -Xlinker -sectcreate -Xlinker __TEXT -Xlinker __info_plist -Xlinker "$D/Info.plist"
codesign -s - -f -i com.matchacake.livesub-apple-stt "$OUT/livesub-apple-stt"
echo "built $OUT/livesub-apple-stt"
