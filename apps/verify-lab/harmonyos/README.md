# Verify Lab for OpenHarmony

Build on Apple Silicon with Node.js, OpenJDK 21 and the OpenHarmony API 26
macOS SDK. The script looks for the unpacked `ets/` and `toolchains/`
directories under `$HOME/.clivm/openharmony`. Set `OHOS_SDK_HOME` to an
absolute SDK directory to override this path.

```sh
./build-hap.sh
```

The script writes `VerifyLab.hap` next to the script or to the path given
as its first argument. It runs the SDK's ArkUI transforms, compiles the
ability and page into one `modules.abc`, packages the Stage manifest and
resources, then signs and verifies the HAP offline. The public OpenHarmony
signing identity is for emulator testing only. No dependency install,
DevEco Studio or account is required.

For a running, unlocked OpenHarmony phone emulator with HDC forwarded to
loopback port 55577, run these commands from this directory.

```sh
hdc="${OHOS_SDK_HOME:-$HOME/.clivm/openharmony}/toolchains/hdc"
target=127.0.0.1:55577
"$hdc" -t "$target" tconn "$target"
"$hdc" -t "$target" install -r "$PWD/VerifyLab.hap"
"$hdc" -t "$target" shell aa start -a EntryAbility -b com.clivm.verifylab
```

Start the nine-step demo on a fresh guest overlay. An upgrade keeps existing
tasks. Both Add Task and Enter insert into the same RDB table, and the count
is restored on launch. Auto Sync is a local UI test switch.

To check persistence after closing the Inspector, leave the app idle and
copy the database and both SQLite sidecars into a temporary directory.

```sh
(
  set -eu
  snapshot=$(mktemp -d)
  trap 'rm -rf "$snapshot"' EXIT
  dir=/data/app/el2/100/database/com.clivm.verifylab/entry/rdb
  for file in verifylab.db verifylab.db-wal verifylab.db-shm; do
    "$hdc" -t "$target" file recv "$dir/$file" "$snapshot/$file"
  done
  sqlite3 -readonly -json "$snapshot/verifylab.db" 'SELECT id, title FROM tasks ORDER BY id'
)
```

The demo saves `Verify OpenHarmony` with Add Task and `ArkUI SQLite Check`
with Enter, in that order.
