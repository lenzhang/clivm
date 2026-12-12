#!/bin/sh
# Install from the current checkout or the latest GitHub release.
set -eu

CLIVM_REPO="${CLIVM_REPO:-lenzhang/clivm}"
dest="${CLIVM_BIN_DIR:-$HOME/.local/bin}"
force=${CLIVM_FORCE:-0}
release=0

die() {
    printf '%s\n' "$*" >&2
    exit 1
}

for arg in "$@"; do
    case "$arg" in
        --force) force=1 ;;
        --release) release=1 ;;
        *) die "Usage: sh install.sh [--release] [--force]" ;;
    esac
done

check_wrapper() {
    if [ "$force" != 1 ] && [ -f "$dest/clivm" ] && head -c 2 "$dest/clivm" | grep -q '^#!'; then
        die "Refusing to overwrite the script at $dest/clivm. Set CLIVM_BIN_DIR to another directory or pass --force (CLIVM_FORCE=1)."
    fi
}
check_wrapper
tmp=$(mktemp -d "${TMPDIR:-/tmp}/clivm.XXXXXXXX")
stage=
cleanup() {
    rm -rf "$tmp"
    if [ -n "$stage" ]; then rm -rf "$stage"; fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
mkdir "$tmp/bin"

build() {
    command -v go >/dev/null 2>&1 || die "Building CLIVM requires Go 1.25 or later."
    (cd "$1" && go build -trimpath -o "$tmp/bin/" ./cmd/clivm ./cmd/clivmd ./cmd/clivm-relay)
}

download() {
    code=$(curl -fsSL -o "$tmp/$1" -w '%{http_code}' "$url/$1") || return 1
    [ "$code" = 200 ]
}

verify_archive() {
    expected=$(awk -v file="$archive" '$2 == file {print $1}' "$tmp/checksums.txt")
    if command -v sha256sum >/dev/null 2>&1; then
        hash=$(sha256sum "$tmp/$archive")
    elif command -v shasum >/dev/null 2>&1; then
        hash=$(shasum -a 256 "$tmp/$archive")
    else
        die "Install sha256sum or shasum to verify $archive."
    fi
    [ "$expected" = "${hash%% *}" ] || die "SHA-256 verification failed for $archive. Nothing installed."
}

if [ "$release" = 0 ] && [ -f go.mod ] && [ -f cmd/clivm/main.go ]; then
    build .
else
    case $(uname -s) in
        Darwin|darwin) os=darwin ;;
        Linux|linux) os=linux ;;
        *) die "This installer supports macOS and Linux. Download Windows ZIPs from GitHub Releases." ;;
    esac
    case $(uname -m) in
        arm64|aarch64) arch=arm64 ;;
        x86_64|amd64) arch=amd64 ;;
        *) die "Unsupported CPU architecture: $(uname -m)" ;;
    esac
    archive="clivm_${os}_${arch}.tar.gz"
    url="https://github.com/$CLIVM_REPO/releases/latest/download"
    if command -v curl >/dev/null 2>&1 && download "$archive"; then
        download checksums.txt || die "Cannot download checksums.txt. Nothing installed."
        verify_archive
        tar -xzf "$tmp/$archive" -C "$tmp/bin"
    else
        if ! command -v git >/dev/null 2>&1 || ! command -v go >/dev/null 2>&1; then
            die "No release download available. Install Git and Go 1.25 or later to build from source."
        fi
        echo "Release unavailable. Building $CLIVM_REPO from source." >&2
        git clone --depth 1 "https://github.com/$CLIVM_REPO.git" "$tmp/src"
        build "$tmp/src"
    fi
fi

# Stage on the destination filesystem so each rename is atomic.
mkdir -p "$dest"
stage=$(mktemp -d "$dest/.clivm.XXXXXXXX")
for name in clivm clivmd clivm-relay clivm-macos-helper clivm-vz-runner clivm-vz.entitlements; do
    src="$tmp/bin/$name"
    case "$name" in
        clivm|clivmd|clivm-relay) ;;
        *) [ -f "$src" ] || continue ;;
    esac
    [ -f "$src" ] && [ ! -L "$src" ] || die "Missing or invalid file: $name"
    [ ! -d "$dest/$name" ] || die "Cannot replace directory: $dest/$name"
    cp "$src" "$stage/$name"
    case "$name" in
        *.entitlements) chmod 0644 "$stage/$name" ;;
        *) chmod 0755 "$stage/$name" ;;
    esac
done
check_wrapper
for file in "$stage"/*; do
    mv -f "$file" "$dest/"
done
printf 'Installed CLIVM in %s\n' "$dest"
case ":${PATH:-}:" in
    *:"$dest":*) ;;
    *) printf 'Add %s to your PATH before running clivm.\n' "$dest" ;;
esac
