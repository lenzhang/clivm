#!/usr/bin/env bash
# Publish a new immutable bundle. Never replace the backing file of a live overlay.
set -euo pipefail
usage() { echo "Usage: $0 --template-dir DIR  (or set CLIVM_TEMPLATE_DIR)"; }
templates=${CLIVM_TEMPLATE_DIR:-}
while (($#)); do
    case $1 in
        --template-dir) templates=${2:?missing template directory}; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *) usage >&2; exit 2 ;;
    esac
done
[[ -n $templates ]] || { usage >&2; exit 2; }
mkdir -p -- "$templates"
templates=$(cd -- "$templates" && pwd -P)
for dest in "$templates/hvf-guest-arm64" "$templates/unixnu-mobile-arm64"; do
    [[ ! -e $dest && ! -L $dest ]] || { echo "$dest already exists. Use a fresh template directory." >&2; exit 1; }
done
cd "$(dirname "$0")/.."
work=$(mktemp -d /tmp/clivm-stage.XXXXXXXX)
publish=
cleanup() {
    rm -rf -- "$work"
    if [[ -n $publish ]]; then rm -rf -- "$publish"; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM HUP
export TMPDIR=$work GOCACHE=$work/go-cache
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -ldflags='-s -w' -o "$work/agent" ./cmd/clivm-guest-agent
cd "$work"
mkdir bundle
# Alpine 3.22.8. Pin both moving netboot URLs together so mismatched
# modules or an unexpected upstream update fail before publication.
base=https://dl-cdn.alpinelinux.org/alpine/v3.22/releases/aarch64/netboot
for file in vmlinuz-virt initramfs-virt; do
    curl -fsSL --retry 3 --max-time 180 "$base/$file" -o "$file"
done
shasum -a 256 -c <<'HASH'
ebf299aa6829b15166008db24b076ac0a8b3e778c72ed66be488742aaf05d741  vmlinuz-virt
0f7da92ca19e6b87b8f0a250e3ce84cc8335c16b2369b18d96f68cc486d638b8  initramfs-virt
HASH
cat >init <<'INIT'
#!/bin/sh
set -eu
export PATH=/sbin:/bin:/usr/sbin:/usr/bin
/bin/busybox mkdir -p /usr/bin /usr/sbin /proc /sys /dev /tmp /run /mnt/data
/bin/busybox --install -s
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
exec >/dev/ttyAMA0 2>&1
# Some virtio drivers are built in. Wait for the actual devices below.
for module in virtio_pci virtio_mmio virtio_blk virtio_net virtio-rng vfat simpledrm virtio_gpu; do
    /sbin/modprobe "$module" || echo "optional or built-in: $module"
done
for _ in $(seq 1 100); do
    if [ -b /dev/vda ] && [ -d /sys/class/net/eth0 ] && [ -c /dev/fb0 ]; then break; fi
    sleep 0.05
done
mount -t vfat -o sync,noexec,nodev,nosuid /dev/vda /mnt/data
hostname "clivm-$(cut -c1-8 /proc/sys/kernel/random/boot_id)"
ip link set lo up
ip link set eth0 up
# Only the guest-local slirp subnet is needed for loopback host forwarding.
cat >/run/lease <<'LEASE'
#!/bin/sh
case "$1" in
    bound|renew) ip addr add "$ip/24" dev "$interface" ;;
esac
LEASE
chmod +x /run/lease
udhcpc -i eth0 -q -n -s /run/lease
# The agent resolves clivm.profile= directly from /proc/cmdline.
# The agent prints CLIVM_GUEST_READY only after opening state and binding TCP.
exec /usr/local/bin/clivm-guest-agent -listen 0.0.0.0:7733 -state /mnt/data/state.json
INIT

python3 - <<'PY'
import gzip, struct
from pathlib import Path

# Direct -kernel boot needs the arm64 Image payload inside the EFI zboot stub.
kernel = Path("vmlinuz-virt").read_bytes()
if kernel[4:8] == b"zimg" and kernel[24:28] == b"gzip":
    offset, size = struct.unpack_from("<II", kernel, 8)
    kernel = kernel[offset:offset+size]
if gzip.decompress(kernel)[56:60] != b"ARMd":
    raise SystemExit("unexpected arm64 kernel format")
Path("bundle/vmlinuz-virt").write_bytes(kernel)

# Linux extracts concatenated gzip/newc members in order. The second /init
# replaces Alpine's sysroot discovery while preserving BusyBox and kmod.
archive = bytearray()
def entry(name, mode, data=b""):
    name = name.encode() + b"\0"
    fields = (len(archive)+1, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name), 0)
    archive.extend(b"070701" + b"".join(b"%08x" % x for x in fields))
    for chunk in (name, data):
        archive.extend(chunk)
        archive.extend(bytes(-len(archive) % 4))

for directory in ("usr", "usr/local", "usr/local/bin"):
    entry(directory, 0o40755)
entry("usr/local/bin/clivm-guest-agent", 0o100755, Path("agent").read_bytes())
entry("init", 0o100755, Path("init").read_bytes())
entry("TRAILER!!!", 0)
with open("bundle/initramfs-clivm.cpio.gz", "wb") as out:
    out.write(Path("initramfs-virt").read_bytes())
    out.write(gzip.compress(archive, compresslevel=6, mtime=0))

# A sparse, partitionless FAT16 volume. Alpine netboot ships vfat but
# omits ext4. Four sectors per cluster, two 128-sector FATs, 512 root entries.
sector = bytearray(512)
sector[:11] = b"\xeb\x3c\x90CLIVM   "
struct.pack_into("<HBHBHHBHHHII", sector, 11,
                 512, 4, 1, 2, 512, 0, 0xf8, 128, 32, 64, 0, 131072)
struct.pack_into("<BBBI11s8s", sector, 36, 128, 0, 0x29, 1, b"NO NAME    ", b"FAT16   ")
sector[510:] = b"\x55\xaa"
with open("data.raw", "wb") as disk:
    disk.truncate(64 << 20)
    disk.write(sector)
    for start in (1, 129):
        disk.seek(start * 512)
        disk.write(b"\xf8\xff\xff\xff")
PY
qemu-img convert -f raw -O qcow2 data.raw bundle/disk.qcow2
# The private direct-boot launcher in record-multi-platform-demo.sh maps
# UniXNU's four image slots to kernel, initrd, command line and data. These
# are Linux payloads, not UEFI firmware or a proprietary OS distribution.
mkdir mobile
ln bundle/vmlinuz-virt mobile/edk2-aarch64.fd
ln bundle/initramfs-clivm.cpio.gz mobile/boot.img
ln bundle/disk.qcow2 mobile/data-store.img
echo 'console=ttyAMA0 panic=-1 vt.global_cursor_default=0 clivm.profile=mobile video=432x864' >mobile/systemos.img
publish_bundle() {
    dest=$templates/$1
    cd "$work/$2"
    python3 - <<'PY'
import hashlib, json, pathlib
files = {p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in pathlib.Path(".").iterdir()}
pathlib.Path("manifest.json").write_text(json.dumps({"alpine":"3.22.8", "sha256":files}, sort_keys=True, indent=2)+"\n")
PY
    publish=$(mktemp -d "$templates/.clivm-stage.XXXXXXXX")
    # Copy bytes only. Some NAS mounts reject macOS extended attributes.
    python3 - "$publish" "$dest" <<'PY'
import hashlib, json, os, pathlib, shutil, sys
staging, dest = map(pathlib.Path, sys.argv[1:])
hashes = json.loads(pathlib.Path("manifest.json").read_text())["sha256"]
for name in [*hashes, "manifest.json"]:
    target = staging / name
    shutil.copyfile(name, target)
    target.chmod(0o444)
    if target.stat().st_mode & 0o222:
        print(f"Warning: mount ignores read-only mode for {name}. Use read-only QEMU backing nodes.", file=sys.stderr)
    expected = hashes.get(name) or hashlib.sha256(pathlib.Path(name).read_bytes()).hexdigest()
    if hashlib.sha256(target.read_bytes()).hexdigest() != expected:
        raise SystemExit(f"NAS readback failed for {name}")
os.rename(staging, dest)
PY
    publish=
    echo "Staged $dest"
    cat manifest.json
}
publish_bundle hvf-guest-arm64 bundle
publish_bundle unixnu-mobile-arm64 mobile
