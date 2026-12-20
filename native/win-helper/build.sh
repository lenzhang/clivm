#!/bin/sh
# Cross-compile ClivmWinHelper.exe for Windows 11 ARM64 on macOS or Linux.
# No Windows machine is needed. The result is a self-contained single file.
#
#   native/win-helper/build.sh [OUTPUT_DIR]
#
# Uses dotnet from $DOTNET, then PATH. Without either, installs the .NET 8
# SDK for the current user under ${CLIVM_DOTNET_ROOT:-~/.cache/clivm/dotnet}
# with Microsoft's dotnet-install.sh. Nothing is installed system-wide.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
out=${1:-"$here/.build/publish"}
dotnet=${DOTNET:-}
if [ -z "$dotnet" ] && command -v dotnet >/dev/null 2>&1; then
	dotnet=dotnet
fi
if [ -z "$dotnet" ]; then
	root=${CLIVM_DOTNET_ROOT:-"$HOME/.cache/clivm/dotnet"}
	if [ ! -x "$root/dotnet" ]; then
		echo "Installing the .NET 8 SDK under $root" >&2
		mkdir -p "$root"
		curl -fsSL https://dot.net/v1/dotnet-install.sh -o "$root/dotnet-install.sh"
		bash "$root/dotnet-install.sh" --channel 8.0 --install-dir "$root" --no-path >&2
	fi
	dotnet=$root/dotnet
fi

version=${CLIVM_HELPER_VERSION:-$(git -C "$here" describe --tags --always --dirty 2>/dev/null || echo dev)}
DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1 "$dotnet" publish "$here/ClivmWinHelper.csproj" \
	-c Release -r win-arm64 --self-contained true --artifacts-path "$here/.build/artifacts" \
	-p:PublishSingleFile=true -p:IncludeNativeLibrariesForSelfExtract=true \
	-p:EnableWindowsTargeting=true -p:InformationalVersion="$version" \
	-o "$out" >&2
cp "$here/../../internal/template/specs/windows/setup.ps1" "$out/setup.ps1"
echo "$out/ClivmWinHelper.exe"
