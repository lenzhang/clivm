#!/usr/bin/env bash
set -euo pipefail

out=/tmp/clivm-android-fastui/clivm-fastui.jar
if [[ $# == 2 && $1 == --out && -n $2 ]]; then
    out=$2
elif [[ $# != 0 ]]; then
    echo "usage: $0 [--out PATH]" >&2
    exit 2
fi
sdk=${ANDROID_SDK_ROOT:-${ANDROID_HOME:-"$HOME/Library/Android/sdk"}}
android="$sdk/platforms/android-35/android.jar"
[[ -f $android ]] || { echo "Install Android SDK Platform 35 or set ANDROID_SDK_ROOT" >&2; exit 1; }
if [[ -z ${JAVA_HOME:-} ]]; then
    for jdk in /opt/homebrew/opt/openjdk@21 /usr/local/opt/openjdk@21; do
        if [[ -x $jdk/bin/javac ]]; then
            export JAVA_HOME="$jdk"
            break
        fi
    done
fi
if [[ -n ${JAVA_HOME:-} ]]; then export PATH="$JAVA_HOME/bin:$PATH"; fi
d8="$sdk/build-tools/35.0.0/d8"
if [[ ! -x $d8 ]]; then d8=$(command -v d8); fi

tmp=$(mktemp -d /tmp/clivm-fastui.XXXXXXXX)
trap 'rm -rf "$tmp"' EXIT
javac --release 11 -g:none -classpath "$android" -d "$tmp" "$(dirname "$0")/Server.java"
"$d8" --release --min-api 26 --lib "$android" --output "$tmp/fastui.jar" "$tmp"/com/clivm/fastui/*.class
mkdir -p "$(dirname "$out")"
mv "$tmp/fastui.jar" "$out"
