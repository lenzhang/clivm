#!/usr/bin/env bash
# Offline OpenHarmony API 26 build. The SDK's public test keys are for emulators only.
set -euo pipefail
src=$(cd "$(dirname "$0")" && pwd)
sdk=${OHOS_SDK_HOME:-"$HOME/.clivm/openharmony"}
loader="$sdk/ets/build-tools/ets-loader"
lib="$sdk/toolchains/lib"
if [[ -n ${JAVA_HOME:-} ]]; then
  export PATH="$JAVA_HOME/bin:$PATH"
elif [[ -x /opt/homebrew/opt/openjdk@21/bin/java ]]; then
  export PATH="/opt/homebrew/opt/openjdk@21/bin:$PATH"
fi
output=${1:-"$src/VerifyLab.hap"}
[[ $output = /* ]] || output="$PWD/$output"
work=$(mktemp -d "${TMPDIR:-/tmp}/verifylab.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
cd "$work"
mkdir out ets
"$sdk/toolchains/restool" -i "$src" -j "$src/module.json" -p com.clivm.verifylab \
  -o "$work/out" -r "$work/ResourceTable.txt" -f
node "$src/compile.cjs" "$loader"
"$loader/bin/ark/build-mac/bin/es2abc" --module --merge-abc --target-api-version 26 \
  --output ets/modules.abc @files.txt

node - "$lib" <<'JS'
const fs = require('node:fs')
const { app, module: entry } = require('./out/module.json')
const { bundleName, bundleType, versionName: name, versionCode: code } = app
const { name: moduleName, type: moduleType, installationFree, deliveryWithInstall, deviceTypes: deviceType } = entry
const distro = { moduleName, moduleType, installationFree, deliveryWithInstall }
const apiVersion = { compatible: app.minAPIVersion, releaseType: app.apiReleaseType, target: app.targetAPIVersion }
const abilities = entry.abilities.map(({ name, label }) => ({ name, label }))
const summary = {
  app: { bundleName, bundleType, version: { name, code } },
  modules: [{ mainAbility: entry.mainElement, deviceType, abilities, distro, apiVersion }]
}
const packages = [{ deviceType, moduleType, deliveryWithInstall, name: moduleName + '-default' }]
fs.writeFileSync('pack.info', JSON.stringify({ summary, packages }))

const profile = require(process.argv[2] + '/UnsgnedReleasedProfileTemplate.json')
profile['bundle-info']['bundle-name'] = bundleName
profile.validity['not-after'] = 2145916800
profile.acls['allowed-acls'] = []
// Keep the two CA certificates and use the SDK's CA-issued application leaf.
const chain = fs.readFileSync(process.argv[2] + '/OpenHarmonyProfileRelease.pem', 'utf8')
fs.writeFileSync('app.cer', chain.slice(0, chain.lastIndexOf('-----BEGIN CERTIFICATE-----')) +
  profile['bundle-info']['distribution-certificate'])
fs.writeFileSync('profile.json', JSON.stringify(profile))
JS

java -Djava.awt.headless=true -jar "$lib/app_packing_tool.jar" --mode hap --json-path out/module.json \
  --resources-path out/resources --index-path out/resources.index --ets-path ets \
  --pack-info-path pack.info --out-path unsigned.hap --force true

sign() {
  java -Djava.awt.headless=true -jar "$lib/hap-sign-tool.jar" "$@" -mode localSign -signAlg SHA256withECDSA \
    -keystoreFile "$lib/OpenHarmony.p12" -keystorePwd 123456 -keyPwd 123456
}
sign sign-profile -keyAlias 'OpenHarmony Application Profile Release' \
  -profileCertFile "$lib/OpenHarmonyProfileRelease.pem" -inFile profile.json -outFile profile.p7b
sign sign-app -keyAlias 'OpenHarmony Application Release' -appCertFile app.cer \
  -profileFile profile.p7b -inFile unsigned.hap -outFile signed.hap -compatibleVersion 26
java -Djava.awt.headless=true -jar "$lib/hap-sign-tool.jar" verify-app -inFile signed.hap \
  -outCertChain verified.cer -outProfile verified.p7b
cp signed.hap "$output"
echo "Built $output"
