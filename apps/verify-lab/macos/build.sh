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
app="$out/CLIVMVerifyLabMac.app"
bin="$app/Contents/MacOS/CLIVMVerifyLabMac"
mkdir -p "$app/Contents/MacOS"
cp "$src/Info.plist" "$app/Contents/"
plutil -lint "$app/Contents/Info.plist"
xcrun --sdk macosx swiftc -swift-version 6 -target "$(uname -m)-apple-macosx14.0" \
    "$src"/../ios/{LabStore,Loopback}.swift "$src"/*.swift -lsqlite3 -o "$bin"
codesign --force --sign - --timestamp=none "$app"
codesign --verify --strict "$app"
python3 "$src/smoke.py" "$bin"
echo "$app"
