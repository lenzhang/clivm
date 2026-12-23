#!/bin/bash
# Builds the app for the iOS Simulator, or with --device as an IPA for iPhones.
set -euo pipefail
src=$(cd "$(dirname "$0")" && pwd)
out=/tmp/clivm-verify-lab-apple
platform=iphonesimulator
while (($#)); do
    if [[ $1 == --device ]]; then
        platform=iphoneos
        shift
    elif [[ $# -ge 2 && $1 == --out-dir && -n $2 ]]; then
        out=$2
        shift 2
    else
        echo "Usage: $0 [--device] [--out-dir DIR]" >&2
        exit 2
    fi
done
target=arm64-apple-ios18.0-simulator
number='IOSSIMULATOR|7'
app="$out/CLIVMVerifyLab.app"
if [[ $platform == iphoneos ]]; then
    target=arm64-apple-ios18.0
    number='IOS|2'
    app="$out/device/Payload/CLIVMVerifyLab.app"
fi
mkdir -p "$app"
cp "$src/Info.plist" "$app/"
[[ $platform == iphonesimulator ]] || plutil -replace CFBundleSupportedPlatforms -json '["iPhoneOS"]' "$app/Info.plist"
plutil -lint "$app/Info.plist"
xcrun --sdk $platform swiftc -swift-version 6 -D DEBUG \
    -target $target -sdk "$(xcrun --sdk $platform --show-sdk-path)" \
    "$src"/*.swift -lsqlite3 -o "$app/CLIVMVerifyLab"
codesign --force --sign - --timestamp=none "$app"
codesign --verify --strict "$app"
loads=$(xcrun otool -lv "$app/CLIVMVerifyLab")
grep -A 5 'cmd LC_BUILD_VERSION' <<<"$loads" | grep -Ei "platform[[:space:]]+($number)\$"
if [[ $platform == iphoneos ]]; then
    ipa="$out/CLIVMVerifyLab.ipa"
    rm -f "$ipa"
    ditto -c -k --norsrc --noextattr --keepParent "$out/device/Payload" "$ipa"
    app=$ipa
fi
echo "$app"
