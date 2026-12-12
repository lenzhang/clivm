#!/bin/bash
set -euo pipefail
src=$(cd "$(dirname "$0")" && pwd)
out=/tmp/clivm-verify-lab-apple
if [[ $# == 2 && $1 == --out-dir && -n $2 ]]; then
    out=$2
elif [[ $# != 0 ]]; then
    echo "Usage: $0 [--out-dir DIR]" >&2
    exit 2
fi
app="$out/CLIVMVerifyLab.app"
mkdir -p "$app"
cp "$src/Info.plist" "$app/"
plutil -lint "$app/Info.plist"
xcrun --sdk iphonesimulator swiftc -swift-version 6 -D DEBUG \
    -target arm64-apple-ios18.0-simulator -sdk "$(xcrun --sdk iphonesimulator --show-sdk-path)" \
    "$src"/*.swift -lsqlite3 -o "$app/CLIVMVerifyLab"
codesign --force --sign - --timestamp=none "$app"
codesign --verify --strict "$app"
loads=$(xcrun otool -lv "$app/CLIVMVerifyLab")
grep -A 5 'cmd LC_BUILD_VERSION' <<<"$loads" | grep -Ei 'platform[[:space:]]+(IOSSIMULATOR|7)$'
echo "$app"
