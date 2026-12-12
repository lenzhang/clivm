#!/bin/bash
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
out=
sim=0
while (($#)); do
    case "$1" in
        --out-dir) out=${2:?missing output directory}; shift 2 ;;
        --ios-simulator) sim=1; shift ;;
        *) echo "Usage: $0 --out-dir DIR [--ios-simulator]" >&2; exit 2 ;;
    esac
done
[[ -n $out ]] || { echo "--out-dir is required" >&2; exit 2; }
mkdir -p "$out"
work=$(mktemp -d "$out/.build.XXXXXXXX")
trap 'rm -rf -- "$work"' EXIT

build() {
    local sdk=$1 target=$2 dest=$3 sysroot name=libCLIVMAppBridgeInject.dylib
    sysroot=$(xcrun --sdk "$sdk" --show-sdk-path)
    xcrun --sdk "$sdk" clang -target "$target" -isysroot "$sysroot" \
        -c "$here/constructor.c" -o "$work/init.o"
    xcrun --sdk "$sdk" swiftc -target "$target" -sdk "$sysroot" -D DEBUG \
        -emit-library -module-name CLIVMAppBridgeInject -framework Network \
        -Xlinker -install_name -Xlinker "@rpath/$name" \
        "$here/../CLIVMAppBridge.swift" "$here/AutoInject.swift" "$work/init.o" \
        -o "$work/$name"
    mkdir -p "$dest"
    mv "$work/$name" "$dest/$name"
    echo "$dest/$name"
}

build macosx arm64-apple-macosx13.0 "$out"
if ((sim)); then
    build iphonesimulator arm64-apple-ios16.0-simulator "$out/iphonesimulator"
fi
