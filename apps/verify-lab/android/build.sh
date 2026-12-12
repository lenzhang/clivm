#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"

sdk=${ANDROID_SDK_ROOT:-${ANDROID_HOME:-"$HOME/Library/Android/sdk"}}
tools="$sdk/build-tools/35.0.0"
platform="$sdk/platforms/android-35/android.jar"
export JAVA_HOME="${JAVA_HOME:-/opt/homebrew/opt/openjdk@21}"
export PATH="$JAVA_HOME/bin:$PATH"
if [[ ! -f "$platform" || ! -x "$tools/aapt2" || ! -x "$JAVA_HOME/bin/javac" ]]; then
    echo "Set ANDROID_SDK_ROOT (platform 35, build-tools 35.0.0) and JAVA_HOME (JDK 21)." >&2
    exit 1
fi

mkdir -p build
work=$(mktemp -d build/work.XXXXXXXX)
trap 'rm -rf "$work"' EXIT
mkdir "$work/classes"
"$tools/aapt2" compile --dir res -o "$work/res.zip"
"$tools/aapt2" link -I "$platform" --manifest AndroidManifest.xml --java "$work/gen" \
    -o "$work/app.apk" "$work/res.zip"
pkg=com/clivm/verifylab
"$JAVA_HOME/bin/javac" --release 11 -encoding UTF-8 -classpath "$platform" -d "$work/classes" \
    "$work/gen/$pkg/R.java" src/"$pkg"/*.java
"$tools/d8" --min-api 26 --lib "$platform" --output "$work" "$work/classes/$pkg"/*.class
zip -qj "$work/app.apk" "$work/classes.dex"
"$tools/zipalign" -f 4 "$work/app.apk" "$work/aligned.apk"

# Keep the signing identity local so rebuilds can upgrade the installed APK.
if [[ ! -f build/debug.keystore ]]; then
    (
        umask 077
        openssl rand -hex 24 > build/debug.pass
        "$JAVA_HOME/bin/keytool" -genkeypair -keystore build/debug.keystore \
            -storepass:file build/debug.pass -alias verifylab -dname "CN=Verify Lab Debug" \
            -keyalg EC -groupname secp256r1 -validity 10000
    )
fi
"$tools/apksigner" sign --ks build/debug.keystore --ks-pass file:build/debug.pass \
    --v4-signing-enabled false --out "$work/signed.apk" "$work/aligned.apk"
mv "$work/signed.apk" build/verify-lab.apk
echo "Built build/verify-lab.apk"
