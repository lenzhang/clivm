#!/bin/bash
# Headless Verify Lab. Only the daemon sees the temporary runtime shims.
set -euo pipefail
if [[ $# != 2 || $1 != --out-dir || -z $2 ]]; then
    echo "Usage: $0 --out-dir DIR" >&2
    exit 2
fi
mkdir -p "$2"
out=$(cd "$2" && pwd)
cd "$(dirname "$0")/.."
work=$(mktemp -d /tmp/clivm-apple.XXXXXXXX)
trap 'rm -r -- "$work"' EXIT
ios=apps/verify-lab/ios
mac=apps/verify-lab/macos

"$ios/build.sh" --out-dir "$work"
xcrun simctl list runtimes -j > "$work/runtimes.json"
runtime=$(python3 - "$work/runtimes.json" <<'PY'
import json, sys
from pathlib import Path
runtimes = [r for r in json.loads(Path(sys.argv[1]).read_text())["runtimes"]
            if r["isAvailable"] and ".iOS-" in r["identifier"]]
if runtimes:
    latest = max(runtimes, key=lambda r: tuple(map(int, r["version"].split("."))))
    if int(latest["version"].split(".")[0]) < 18:
        sys.exit("Verify Lab requires iOS Simulator 18 or newer")
    print(latest["identifier"])
PY
)
"$mac/build.sh" --out-dir "$work"
mkdir "$work/bin" "$work/template"
go build -o "$work/bin/" ./cmd/clivm ./cmd/clivmd
for name in edk2.fd boot.img systemos.img data-store.img; do
    printf 'Verify Lab\n' > "$work/template/$name"
done

# Bind the first hostfwd (the GuestBridge) directly in the AppKit process.
# Only the QMP lease handshake is emulated. The provider owns its lifetime.
cat > "$work/bin/qemu-system-aarch64" <<'PY'
#!/usr/bin/env python3
import json, os, re, signal, socket, subprocess, sys
from pathlib import Path

work = Path(os.environ["LAB_WORK"])
qmp = sys.argv[sys.argv.index("-qmp") + 1].split(",")[0][5:]
net = sys.argv[sys.argv.index("-netdev") + 1]
port = re.search(r"hostfwd=tcp:127\.0\.0\.1:(\d+)-:7733", net)[1]
args = [work / "CLIVMVerifyLabMac.app/Contents/MacOS/CLIVMVerifyLabMac"]
if (work / "ios-documents").exists():
    args.extend(["--read-only", "--data-dir", (work / "ios-documents").read_text()])
else:
    args.extend(["--data-dir", work / "mac-data", "--record-dir", work / "macos"])
    (work / "mac-port").write_text(port)

def stop(*_):
    raise SystemExit

signal.signal(signal.SIGINT, stop)
signal.signal(signal.SIGTERM, stop)
with socket.socket(socket.AF_UNIX) as listener:
    listener.bind(qmp)
    listener.listen()
    listener.settimeout(0.25)
    app = subprocess.Popen(args, env=dict(os.environ, CLIVM_MACOS_BRIDGE_PORT=port))
    try:
        while app.poll() is None and os.getppid() != 1:
            try:
                conn, _ = listener.accept()
            except socket.timeout:
                continue
            with conn, conn.makefile("rb") as requests:
                conn.sendall(b'{"QMP":{"version":{}}}\n')
                for line in requests:
                    req = json.loads(line)
                    reply = {"qmp_capabilities": {}, "query-status": {"running": app.poll() is None}}
                    conn.sendall((json.dumps({"id": req["id"], "return": reply[req["execute"]]}) + "\n").encode())
    finally:
        app.terminate()
        app.wait()
PY
chmod +x "$work/bin/qemu-system-aarch64"

if [[ -z $runtime ]]; then
    echo 'No iOS runtime. Using the Swift portrait WDA host.'
    host="$work/Portrait.app/Contents"
    mkdir -p "$host/MacOS"
    cp "$mac/Info.plist" "$host/"
    plutil -replace CFBundleIdentifier -string com.clivm.verifylab.portrait "$host/Info.plist"
    plutil -replace CFBundleExecutable -string Portrait "$host/Info.plist"
    xcrun --sdk macosx swiftc -swift-version 6 -D DEBUG -target arm64-apple-macosx14.0 \
        "$mac/Headless.swift" "$ios"/{LabStore,Loopback,WDA}.swift "$ios"/host/*.swift \
        -lsqlite3 -o "$host/MacOS/Portrait"
    codesign --force --sign - --timestamp=none "$work/Portrait.app"

    # The runner is already listening before the provider's first graphics
    # canary. Screenshots, PID and sandbox all refer to that same process.
    cat > "$work/bin/xcrun" <<'SH'
#!/bin/bash
set -eu
[[ $1 == simctl ]] || exit 2
if [[ $2 == clone && $3 == "$CLIVM_IOS_TEMPLATE_UDID" ]]; then
    echo portrait
    exit
fi
[[ $3 == portrait ]] || exit 2
case "$2" in
    boot|bootstatus|delete) ;;
    install) [[ $4 -ef "$LAB_WORK/CLIVMVerifyLab.app" ]] ;;
    launch) kill -0 "$LAB_PID"; echo "$4: $LAB_PID" ;;
    io) [[ $4 == screenshot ]]; cat "$LAB_WORK/ios/frame_00001.png" ;;
    get_app_container) echo "$LAB_WORK/ios-data" ;;
    *) echo "Unsupported host simctl command $2" >&2; exit 2 ;;
esac
SH
    chmod +x "$work/bin/xcrun"
fi

cd "$work"
unset CLIVM_SESSION CLIVM_HOST CLIVM_UNIXNU_KSM
export CLIVM_ANIMATE_INPUT=1 SIMCTL_CHILD_CLIVM_ANIMATE_INPUT=1
export CLIVM_SOCKET="$work/control.sock" LAB_WORK="$work"
export CLIVM_UNIXNU_TEMPLATE_DIR="$work/template" CLIVM_UNIXNU_BACKEND=qemu-hvf CLIVM_UNIXNU_OVERLAY_MODE=clone
python3 -u - "$out" "$runtime" <<'PY'
import http.client
import json
import os
import shutil
import signal
import socket
import subprocess
import sys
import time
from contextlib import contextmanager, ExitStack
from pathlib import Path

work = Path.cwd()
out = Path(sys.argv[1])
runtime = sys.argv[2]
mac_id = "com.clivm.verifylab.mac"
ios_id = "com.clivm.verifylab"
simctl = ["xcrun", "simctl"]


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def cli(*args):
    result = subprocess.run(["bin/clivm", "--json", *args], stdout=subprocess.PIPE, text=True)
    check(result.returncode == 0, f"clivm {args} failed: {result.stdout[:600]}")
    return json.loads(result.stdout)


@contextmanager
def process(args, *, env=None, stop=signal.SIGTERM):
    proc = subprocess.Popen(args, env=env)
    try:
        yield proc
    finally:
        if proc.poll() is None:
            proc.send_signal(stop)
        try:
            proc.wait(timeout=15)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
            raise


@contextmanager
def lease(target, provider, app_id, *options):
    session = cli("up", "--target", target, "--provider", provider, "--app-id", app_id, *options)
    try:
        check(session["provider"] == provider and session["target"] == target, session)
        yield session
    finally:
        cli("down", session["identity"]["session_id"])


def wait_ready(test, description, timeout=10):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if test():
            return
        time.sleep(0.08)
    raise RuntimeError(f"{description} not ready")


def wda_ready():
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
    try:
        conn.request("GET", "/status")
        return json.load(conn.getresponse())["value"] == {"ready": True}
    except (OSError, http.client.HTTPException):
        return False
    finally:
        conn.close()


def exercise(target, mark):
    mac = target == "macos"
    selector = "--name" if mac else "--test-id"
    tasks = ["Verify macOS AppKit", "Hardware Enter Mac"] if mac else ["Verify iOS Swift 6", "Hardware Enter iOS"]

    def ui():
        snapshot = cli("ui", "--budget", "4096")
        check(not snapshot.get("truncated"), "Truncated UI")
        return {n["name" if mac else "test_id"]: n for n in snapshot["nodes"]}

    def act(kind, element=None, *params):
        args = [selector, element] if element else []
        print(target, kind, element or "", *params)
        result = cli("act", kind, *args, *params, "--wait", "ack")
        check(result["execution"]["status"] == "applied", result["execution"])
        time.sleep(0.55)
        return ui()

    def expect(nodes, key, value):
        actual = nodes.get(key, {}).get("value")
        check(value == actual, f"{key}: expected {value!r}, got {actual!r}")

    initial = ui()
    check(len(initial) >= 20 and "item_01" in initial
          and all(f"item_{i}" not in initial for i in range(10, 17)), list(initial))
    expect(initial, "tv_counter", "Counter: 0")
    expect(initial, "tv_tasks_summary", "Tasks: 0")
    expect(initial, "switch_dark", "Dark Theme Off" if mac else "0")
    expect(initial, "switch_sync", "Auto Sync Off" if mac else "0")
    time.sleep(0.75)
    mark()
    expect(act("tap", "btn_inc1"), "tv_counter", "Counter: 1")
    expect(act("tap", "btn_inc5"), "tv_counter", "Counter: 6")
    mark()
    expect(act("type", "input_task", "--text", tasks[0]), "input_task", tasks[0])
    mark()
    expect(act("tap", "btn_submit"), "tv_tasks_summary", "Tasks: 1")
    expect(act("type", "input_task", "--text", tasks[1]), "input_task", tasks[1])
    expect(act("key", None, "Enter"), "tv_tasks_summary", "Tasks: 2")
    mark()
    expect(act("tap", "switch_dark"), "switch_dark", "Dark Theme On" if mac else "1")
    settings = act("tap", "switch_sync")
    expect(settings, "switch_sync", "Auto Sync On" if mac else "1")
    mark()
    rect = settings["scroll_list"]["bounds"]
    x, y = rect["x"] + rect["w"] // 2, rect["y"] + rect["h"] - 22
    scrolled = act("swipe", "scroll_list", "--from", f"{x},{y}", "--to", f"{x},{y-490}")
    check("item_12" in scrolled and "item_01" not in scrolled, list(scrolled))
    expect(act("tap", "item_12"), "tv_selected", "Selected: Item #12")
    mark()
    modal = act("tap", "btn_inspector")
    details = modal["tv_inspector_details"]["value"]
    check("inspector_modal" in modal and "btn_inc1" not in modal
          and all(s in details for s in ("Counter: 6", "Tasks: 2", "Dark Theme: On", "Selected: Item #12")), details)
    mark()
    time.sleep(0.65)
    dismissed = act("back")
    check("inspector_modal" not in dismissed, "Back failed")
    expect(dismissed, "tv_selected", "Selected: Item #12")
    mark()
    time.sleep(0.35)
    return {"initial_nodes": len(initial), "inspector": details, "tasks": tasks, "steps_verified": 8}


def verify_sql(report):
    query = "SELECT title FROM tasks ORDER BY id"
    rows = cli("state", "sql", "--source", "sandbox", "--root", "@sandbox",
               "--db", "verifylab.sqlite", "--query", query)["rows"]
    check(rows == [{"title": t} for t in report["tasks"]], rows)
    report.update(steps_verified=9, persisted_tasks=len(rows))
    print("Verified persisted tasks", rows)


def record(target, device=None):
    # Capture each montage cell at its checked UI state, independent of boot
    # or encoder speed. Avoid reading the PNG currently being written.
    frames = work / target
    cells = work / (target + "-cells")
    cells.mkdir()
    count = 0
    last_frame = 0

    def mark():
        nonlocal count, last_frame
        count += 1
        path = cells / f"{count}.png"
        if device:
            subprocess.run([*simctl, "io", device, "screenshot", "--type=png", path], check=True)
        else:
            files = sorted(frames.glob("frame_*.png"))
            check(len(files) >= last_frame + 2, f"{target} recorder stalled at cell {count}")
            last_frame = len(files)
            shutil.copyfile(files[-2], path)

    if device:
        with process([*simctl, "io", device, "recordVideo", "--codec=h264", "phone.mp4"],
                     stop=signal.SIGINT) as video:
            time.sleep(1)
            check(video.poll() is None, "simctl recordVideo failed to start")
            report = exercise(target, mark)
            check(video.poll() is None, "simctl recordVideo exited early")
    else:
        report = exercise(target, mark)
        if target == "macos":
            conn = http.client.HTTPConnection("127.0.0.1", int(Path("mac-port").read_text()), timeout=3)
            conn.request("POST", "/record/stop")
            check(json.load(conn.getresponse())["frames"] >= 80, "AppKit recorder stopped early")
            conn.close()
    check(count == 8, "Missing montage cells")
    return report


def encode(target, report):
    mac = target == "macos"
    name = "macos-appkit" if mac else "ios"
    width, height = (960, 620) if mac else (430, 932)
    movie, strip = f"{name}-verify.mp4", f"{name}-strip.png"
    source = ["-i", "phone.mp4"] if runtime and not mac else [
        "-framerate", "15", "-start_number", "1", "-i", f"{target}/frame_%05d.png"]
    ffmpeg = ["ffmpeg", "-nostdin", "-loglevel", "error", "-xerror"]
    subprocess.run([*ffmpeg, *source, "-an", "-vf", f"fps=15,scale={width}:{height}:flags=lanczos,setsar=1",
                    "-c:v", "libx264", "-crf", "16", "-pix_fmt", "yuv420p", "-movflags", "+faststart", movie],
                   check=True)
    scale = "480:310" if mac else "280:607"
    subprocess.run([*ffmpeg, "-start_number", "1", "-i", f"{target}-cells/%d.png",
                    "-vf", f"scale={scale}:flags=lanczos,setsar=1,tile=4x2:padding=6:margin=6:color=0x30303a",
                    "-frames:v", "1", "-update", "1", strip], check=True)
    stream = json.loads(subprocess.check_output([
        "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries",
        "stream=codec_name,pix_fmt,width,height,avg_frame_rate,nb_frames,duration", "-of", "json", movie
    ]))["streams"][0]
    check(stream["codec_name"] == "h264" and stream["pix_fmt"] == "yuv420p"
          and (stream["width"], stream["height"]) == (width, height) and stream["avg_frame_rate"] == "15/1"
          and int(stream["nb_frames"]) >= 80 and float(stream["duration"]) >= 5, stream)
    report.update(video=movie, strip=strip, stream=stream)
    print(movie, stream)


def interrupt(*_):
    raise KeyboardInterrupt


signal.signal(signal.SIGTERM, interrupt)
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
env = dict(os.environ, PATH=f"{work}/bin:{os.environ['PATH']}", CLIVM_IOS_WDA_URL=f"http://127.0.0.1:{port}",
           SIMCTL_CHILD_CLIVM_WDA_PORT=str(port), CLIVM_IOS_TEMPLATE_UDID="portrait-template")
with ExitStack() as stack:
    if runtime:
        template = subprocess.check_output([*simctl, "create", f"lab-{work.name}",
            "com.apple.CoreSimulator.SimDeviceType.iPhone-15-Pro-Max", runtime], text=True).strip()
        stack.callback(subprocess.run, [*simctl, "delete", template], check=True)
        env["CLIVM_IOS_TEMPLATE_UDID"] = template
    else:
        runner = stack.enter_context(process(["Portrait.app/Contents/MacOS/Portrait", "ios-data/Documents", "ios"],
                                            env=dict(os.environ, CLIVM_WDA_PORT=str(port))))
        env["LAB_PID"] = str(runner.pid)
        wait_ready(wda_ready, "Portrait host")
    stack.enter_context(process(["bin/clivmd", "--work-dir", str(work / "instances"), "--share-listen="], env=env))
    wait_ready(Path("control.sock").is_socket, "clivmd")
    device = None
    with lease("ios", "apple-simctl", ios_id, "--artifact", str(work / "CLIVMVerifyLab.app")) as session:
        wait_ready(wda_ready, "Verify Lab WDA")
        if runtime:
            devices = json.loads(subprocess.check_output([*simctl, "list", "devices", "-j"]))["devices"][runtime]
            device, = [d["udid"] for d in devices if d["name"] == "clivm-" + session["identity"]["instance_id"]]
        ios = record("ios", device)
        ios.update(provider="apple-simctl", runtime=runtime or "offscreen-wda-host", bundle="arm64-iphonesimulator")
        # Simulator.QuerySQLiteReadOnly returns errors.ErrUnsupported. Attach a
        # read-only GuestBridge to this live sandbox for the SQL command only.
        roots = cli("state", "roots")["roots"]
        documents = Path(next(r["real_path"] for r in roots if r["alias"] == "@sandbox")) / "Documents"
        check((documents / "verifylab.sqlite").is_file(), "Missing iOS database")
        Path("ios-documents").write_text(str(documents))
        with lease("ios", "unixnu-virt", ios_id):
            verify_sql(ios)
        Path("ios-documents").unlink()
        ios["sql"] = "clivm state roots + read-only unixnu-virt GuestBridge"
    if not runtime:
        runner.terminate()
        check(runner.wait(timeout=5) == 0, "Portrait recorder failed")
    with lease("macos", "unixnu-virt", mac_id):
        mac = record("macos")
        verify_sql(mac)
        mac.update(provider="unixnu-virt", runtime="offscreen-appkit", sql="GuestBridge")

summary = {"ios": ios, "macos": mac}
for target, report in summary.items():
    encode(target, report)
Path("apple-summary.json").write_text(json.dumps(summary, indent=2) + "\n")
for report in summary.values():
    for key in ("video", "strip"):
        shutil.copyfile(report[key], out / report[key])
shutil.copyfile("apple-summary.json", out / "apple-summary.json")
PY
