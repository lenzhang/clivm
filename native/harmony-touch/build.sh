#!/bin/sh
# Compile clivm-touch.so with the native SDK that comes with DevEco Studio.
#
#   native/harmony-touch/build.sh [OUTPUT]
#
# The result is part of the repository, so that building CLIVM does not need
# DevEco. Run this after a change to touch.c.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
ndk=${OHOS_NDK:-/Applications/DevEco-Studio.app/Contents/sdk/default/openharmony/native}
"$ndk/llvm/bin/clang" --target=aarch64-linux-ohos --sysroot="$ndk/sysroot" -std=gnu11 -Wall -Wextra -Werror \
	-Os -shared -fPIC -fvisibility=default -s -Wl,--build-id=none -Wl,-z,relro,-z,now \
	-o "${1:-$here/../../internal/adapters/harmony/clivm-touch.so}" "$here/touch.c"
