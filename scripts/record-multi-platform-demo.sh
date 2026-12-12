#!/usr/bin/env bash
# Run the stock CLIVM control plane in a private directory. Only video capture,
# the desktop read-only SQL probe and the relay viewer use the data plane.
set -euo pipefail
usage() { echo "Usage: $0 --template-dir DIR --out-dir DIR [--skip-android]"; }
templates=${CLIVM_TEMPLATE_DIR:-}
out=
skip=0
while (($#)); do
    case $1 in
        --template-dir) templates=${2:?missing directory}; shift 2 ;;
        --out-dir) out=${2:?missing directory}; shift 2 ;;
        --skip-android) skip=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) usage >&2; exit 2 ;;
    esac
done
[[ -n $templates && -n $out ]] || { usage >&2; exit 2; }
templates=$(cd "$templates" && pwd -P)
mkdir -p -- "$out"
out=$(cd "$out" && pwd -P)
root=$(cd "$(dirname "$0")/.." && pwd -P)
export CLIVM_VERIFY_APK=${CLIVM_VERIFY_APK:-$root/apps/verify-lab/android/build/verify-lab.apk}
export ANDROID_SDK_ROOT=${ANDROID_SDK_ROOT:-${ANDROID_HOME:-$HOME/Library/Android/sdk}}
export PATH="$ANDROID_SDK_ROOT/emulator:$ANDROID_SDK_ROOT/platform-tools:$PATH"
export CLIVM_REAL_QEMU
CLIVM_REAL_QEMU=$(command -v qemu-system-aarch64)
work=$(mktemp -d /tmp/clivm-lab.XXXXXXXX)
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/bin"
for tool in clivmd clivm clivm-relay; do
    if [[ -x $root/bin/$tool ]]; then
        ln -s "$root/bin/$tool" "$work/bin/$tool"
    else
        (cd "$root" && go build -trimpath -o "$work/bin/$tool" "./cmd/$tool")
    fi
done

# Only clivmd sees this launcher. Both providers own their local qcow2
# overlays, QMP sockets, ports and PIDs. For the mobile payload only, translate
# the Apple disk slots to direct Linux boot, retaining the provider's data drive.
cat >"$work/bin/qemu-system-aarch64" <<'PY'
#!/usr/bin/env python3
import os, re, sys
from pathlib import Path

args = sys.argv[1:]
def option(key):
    return args[args.index(key)+1]

if option("-display") != "none" or option("-accel") != "hvf" or option("-cpu") != "host":
    raise SystemExit("expected headless HVF")
mobile = "-bios" in args
profile = "mobile" if mobile else "desktop"
work = Path(os.environ["CLIVM_RUN"])
net = option("-netdev").replace("user,", "user,restrict=on,").replace("-:7734", "-:7733")
port = re.search(r"hostfwd=tcp:127\.0\.0\.1:(\d+)-:7733", net)[1]
(work / (profile+".port")).write_text(port)
args[args.index("-netdev")+1] = net
if mobile:
    bundle = Path(os.environ["CLIVM_UNIXNU_TEMPLATE_DIR"])
    drive = next(a for a in args if a.startswith("if=none,id=data,format=qcow2,"))
    args = ["-M", option("-M"), "-cpu", "host", "-accel", "hvf",
            "-smp", option("-smp"), "-m", option("-m"), "-display", "none",
            "-qmp", option("-qmp"), "-kernel", option("-bios"), "-initrd", str(bundle/"boot.img"),
            "-append", (bundle/"systemos.img").read_text().strip(),
            "-drive", drive, "-device", "virtio-blk-pci,drive=data",
            "-device", "virtio-gpu-pci", "-netdev", net, "-device", "virtio-net-pci,id=nic0,netdev=net0"]
args[args.index("virtio-gpu-pci")] += ",xres=432,yres=864" if mobile else ",xres=1024,yres=640"
args.extend(["-monitor","none","-serial","file:"+str(work/(profile+".serial")),"-device","virtio-rng-pci"])
real = os.environ["CLIVM_REAL_QEMU"]
os.execv(real,[real,*args])
PY
chmod 700 "$work/bin/qemu-system-aarch64"

# Scope the daemon's Android transport to this one disposable AVD. Android
# 15 may reject the adapter's implicit MAIN intent even after APK installation.
# Supply the exported component for that exact launch only.
if [[ $skip == 0 && -f $CLIVM_VERIFY_APK ]] && command -v emulator >/dev/null; then
    export CLIVM_REAL_ADB
    CLIVM_REAL_ADB=$(command -v adb)
    cat >"$work/bin/adb" <<'ADB'
#!/usr/bin/env bash
set -euo pipefail
[[ ${1:-} == -s && ${2:-} == emulator-5554 ]] || exit 2
shift 2
case "$*" in
    "shell am start -W -a android.intent.action.MAIN -c android.intent.category.LAUNCHER -p com.clivm.verifylab")
        set -- "$@" -n com.clivm.verifylab/.MainActivity ;;
    "exec-out run-as com.clivm.verifylab sh -c "*databases/verifylab.db*)
        # exec-out already quotes its arguments. Remove the extra shell
        # quoting around the adapter's read-only SQLite backup command.
        command=$(python3 -c 'import shlex,sys; cmd,=shlex.split(sys.argv[1]); print(cmd)' "$6")
        set -- exec-out run-as com.clivm.verifylab sh -c "$command" ;;
    "shell date +%s")
        # The adapter reads whole seconds. Sample away from the second
        # boundary to avoid rounding plus transport latency exceeding 1 s.
        python3 -c 'import time; time.sleep((.4-time.time())%1)' ;;
esac
exec "$CLIVM_REAL_ADB" -s emulator-5554 "$@"
ADB
    chmod 700 "$work/bin/adb"
fi

python3 - "$work" "$templates" "$out" "$skip" <<'PY'
import contextlib, hashlib, http.client, json, os, shutil, signal, socket
import subprocess, sys, tarfile, tempfile, time, urllib.parse
from pathlib import Path

work, templates, out = map(Path, sys.argv[1:4])
apk = Path(os.environ["CLIVM_VERIFY_APK"]).resolve()
skip_android = sys.argv[4]=="1" or not (apk.is_file() and shutil.which("emulator"))
parent = Path(os.getenv("CLIVM_EPHEMERAL_DIR") or work).resolve()
parent.mkdir(parents=True, exist_ok=True)
desktop = templates/"hvf-guest-arm64"
mobile = templates/"unixnu-mobile-arm64"
client = dict(os.environ, CLIVM_SOCKET=str(work/"control.sock"))
for key in ("CLIVM_HOST","CLIVM_SESSION","CLIVM_ANDROID_AVD","CLIVM_IOS_TEMPLATE_UDID"):
    client.pop(key,None)
steps = ["Launch and inspect", "Increment to 1 and 6", "Add first task", "Submit with Enter",
         "Enable dark theme and sync", "Swipe and select Item #12", "Inspect live state",
         "Dismiss with Back", "Verify persisted tasks, reset and shut down"]
titles = ["Verify Multi-OS Gestures","Test Hardware Enter"]
results = {}
def check(condition, message):
    if not condition:
        raise RuntimeError(message)

def cli(*args):
    p = subprocess.run([work/"bin/clivm","--json",*args],cwd=work,env=client,
                       capture_output=True,text=True,timeout=120)
    if p.returncode:
        print(p.stderr or p.stdout,file=sys.stderr)
        raise RuntimeError("clivm "+args[0]+" failed")
    return json.loads(p.stdout)

def wait(test,seconds=10):
    deadline = time.monotonic()+seconds
    while time.monotonic()<deadline:
        if test():
            return
        time.sleep(.1)
    raise RuntimeError("timed out waiting for "+test.__name__)

def verify(bundle):
    hashes = json.loads((bundle/"manifest.json").read_text())["sha256"]
    files = ("disk.qcow2","vmlinuz-virt","initramfs-clivm.cpio.gz") if bundle==desktop else (
             "edk2-aarch64.fd","boot.img","data-store.img","systemos.img")
    for name in files:
        check(hashlib.sha256((bundle/name).read_bytes()).hexdigest()==hashes[name],"invalid "+name)

def guest(port,path,body=None):
    conn = http.client.HTTPConnection("127.0.0.1",port,timeout=60)
    try:
        conn.request("GET" if body is None else "POST",path,None if body is None else json.dumps(body))
        response = conn.getresponse()
        check(response.status==200, "guest "+path+" failed")
        if path!="/record/tar":
            return json.load(response)
        count = 0
        with tarfile.open(fileobj=response,mode="r|") as archive:
            for entry in archive:
                check(entry.isfile() and entry.name==f"frame_{count:05d}.png" and entry.size<=4<<20
                      and count<900,"invalid recording archive")
                with (work/entry.name).open("wb") as frame:
                    shutil.copyfileobj(archive.extractfile(entry),frame)
                count+=1
        return count
    finally:
        conn.close()

def relay_frame(sid):
    lease = cli("share",sid,"--relay-url","http://"+relay_addr,"--mode","interactive")
    url = urllib.parse.urlsplit(lease["relay_share_url"])
    check(url.netloc==relay_addr,"unexpected relay")
    conn = http.client.HTTPConnection(relay_addr,timeout=10)
    try:
        conn.request("GET",url.path+"/stream?"+url.query)
        res = conn.getresponse()
        check(res.status==200,"relay stream failed")
        for _ in range(60):
            if res.readline().strip()==b"event: frame":
                packet = json.loads(res.readline().split(b": ",1)[1])
                check((packet["width"],packet["height"])==(432,864) and packet["data"],"invalid relay frame")
                return
        raise RuntimeError("missing relay frame")
    finally:
        conn.close()

def emulator(*args):
    return subprocess.check_output(["adb","-s","emulator-5554",*args],timeout=30,text=True).strip()

def android_config(env,run):
    # Fresh AVD, no writes to an existing user's virtual data disk.
    for port in (5554,5555):
        with socket.socket() as sock:
            sock.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
            try:
                sock.bind(("127.0.0.1",port))
            except OSError as exc:
                raise RuntimeError(f"emulator port {port} is busy") from exc
    image = Path(env["ANDROID_SDK_ROOT"])/"system-images/android-35/default/arm64-v8a"
    check((image/"system.img").is_file(),"missing Android 15 ARM64 system image")
    avd = run/"VerifyLab.avd"
    avd.mkdir()
    (run/"VerifyLab.ini").write_text(f"path={avd}\ntarget=android-35\n")
    (avd/"config.ini").write_text(f"""AvdId=VerifyLab
abi.type=arm64-v8a
image.sysdir.1={image}/
tag.id=default
hw.cpu.arch=arm64
hw.cpu.ncore=4
hw.ramSize=2048
hw.lcd.width=720
hw.lcd.height=1440
hw.lcd.density=320
hw.keyboard=yes
hw.gpu.enabled=yes
hw.gpu.mode=swiftshader_indirect
disk.dataPartition.size=2G
showDeviceFrame=no
skin.dynamic=yes
skin.name=720x1440
skin.path=720x1440
""")
    env.update(CLIVM_ANDROID_AVD="VerifyLab",CLIVM_ANDROID_BASE_PORT="5554",ANDROID_AVD_HOME=str(run))

class Capture:
    def __init__(self,android,port):
        self.android,self.port = android,port
        self.remote = "/sdcard/"+work.name+".mp4"

    def start(self):
        if not self.android:
            guest(self.port,"/record/start",{})
            return
        check(emulator("shell","getprop","ro.build.version.sdk")=="35" and
              emulator("shell","getprop","ro.product.cpu.abi")=="arm64-v8a","unexpected AVD")
        self.process = subprocess.Popen(["adb","-s","emulator-5554","shell",
            f"echo $$; exec screenrecord --bit-rate 12000000 --time-limit 175 {self.remote}"],
            stdout=subprocess.PIPE,text=True)
        self.pid = int(self.process.stdout.readline().strip())
        time.sleep(.5)
        check(self.process.poll() is None,"screenrecord exited")

    def stop(self):
        if self.android:
            check(self.process.poll() is None,"screenrecord ended early")
            emulator("shell","kill","-INT",str(self.pid))
            self.process.wait(timeout=20)
            emulator("pull",self.remote,str(work/"screen.mp4"))
            emulator("shell","rm","-f",self.remote)
            return android_source(work/"screen.mp4"),None
        count = guest(self.port,"/record/stop",{})["frames"]
        check(0<count<900 and guest(self.port,"/record/tar")==count,"empty or incomplete recording")
        return ["-framerate","15","-i",work/"frame_%05d.png"],count

def android_source(path):
    # Each UIAutomator dump can take several seconds. Shorten near-static
    # stretches between gestures, keeping at least every tenth sample.
    pacing = ("fps=15,mpdecimate=max=9:hi=16320:lo=384:frac=0.003,"
              "setpts=N/(15*TB),tpad=stop_mode=clone:stop_duration=0.6")
    return ["-i",path,"-vf",pacing]

def encode(name,source,expected,size,report):
    video,strip = out/(name+"-verify.mp4"),out/(name+"-strip.png")
    ff = ["ffmpeg","-nostdin","-v","error","-y"]
    subprocess.run([*ff,*source,"-an","-c:v","libx264","-preset","fast","-crf","15",
                    "-pix_fmt","yuv420p","-movflags","+faststart",video],check=True)
    info = json.loads(subprocess.check_output(["ffprobe","-v","error","-select_streams","v:0",
            "-show_streams","-of","json",video]))["streams"][0]
    frames = int(info["nb_frames"])
    seconds = float(info["duration"])
    check((info["width"],info["height"])==size and info["pix_fmt"]=="yuv420p" and
          info["codec_name"]=="h264" and info["avg_frame_rate"]=="15/1","invalid output format")
    check(frames>=15 and (expected is None or frames==expected),"frame count mismatch")
    width = 400 if size[0]>size[1] else 218
    fractions = (.035,.23,.5,.7,.92) if expected is None else (0,.24,.5,.7,.88)
    marks = [round((frames-1)*f) for f in fractions]
    select = "+".join(f"eq(n\\,{n})" for n in marks)
    subprocess.run([*ff,"-i",video,"-vf",f"select='{select}',scale={width}:-2:flags=lanczos,tile=5x1:padding=6:color=0x152646",
                    "-frames:v","1",strip],check=True)
    report.update(video=video.name,strip=strip.name,frames=frames,duration_s=seconds,
                  resolution="%dx%d"%size,bytes=video.stat().st_size,strip_bytes=strip.stat().st_size)

@contextlib.contextmanager
def service(name,env,*args):
    with (work/(name+".log")).open("wb") as log:
        process = subprocess.Popen([work/"bin"/name,*args],cwd=work,env=env,
                                   stdout=log,stderr=log,start_new_session=True)
        try:
            yield process
        finally:
            if process.poll() is None:
                process.terminate()
                try:
                    process.wait(timeout=15)
                except subprocess.TimeoutExpired:
                    os.killpg(process.pid,signal.SIGKILL)
                    process.wait()

def run_demo(name,provider,target,size,report,run):
    android = target=="android"
    is_mobile = target=="macos"
    profile = "mobile" if is_mobile else "desktop"
    env = dict(client,CLIVM_RUN=str(work),TMPDIR=str(work),PATH=str(work/"bin")+":"+client["PATH"],
        CLIVM_EPHEMERAL_DIR=str(run),CLIVM_QEMU_TEMPLATE_DIR=str(desktop),
        CLIVM_QEMU_KERNEL=str(desktop/"vmlinuz-virt"),CLIVM_QEMU_INITRD=str(desktop/"initramfs-clivm.cpio.gz"),
        CLIVM_QEMU_APPEND="console=ttyAMA0 panic=-1 vt.global_cursor_default=0 clivm.profile=desktop video=1024x640",
        CLIVM_QEMU_MEM_MIB="512",CLIVM_QEMU_CPUS="2",CLIVM_QEMU_DISABLE_TPM="true",
        CLIVM_UNIXNU_TEMPLATE_DIR=str(mobile),CLIVM_UNIXNU_BACKEND="qemu-hvf",
        CLIVM_UNIXNU_OVERLAY_MODE="qcow2",CLIVM_UNIXNU_CPUS="2",CLIVM_UNIXNU_MEMORY_MIB="512")
    args = ["up","--target",target,"--provider",provider,"--app-id","com.clivm.verifylab"]
    if android:
        android_config(env,run)
        args.extend(["--artifact",apk])
    else:
        verify(mobile if is_mobile else desktop)

    def ui():
        nodes = cli("ui",sid,"--budget","0")["nodes"]
        by_id = {}
        for n in nodes:
            key = n.get("test_id","").split(":id/")[-1]
            if is_mobile and n["name"].endswith("]"):
                key = n["name"].rsplit("[",1)[1][:-1]
            if key:
                by_id[key] = n
        return by_id

    def act(kind,control=None,*extra):
        selector = []
        if control:
            if is_mobile:
                selector = ["--name",ui()[control]["name"]]
            else:
                selector = ["--test-id",("com.clivm.verifylab:id/" if android else "")+control]
        status = cli("act",sid,kind,*selector,*extra,"--wait","ack")["execution"]
        check(status["status"]=="applied",f"{kind} {control or ''} returned "+status["status"])
        time.sleep(.7 if kind=="type" else .58)

    def expect(key,label):
        node = ui().get(key,{})
        check(label in node.get("name",""),"expected "+label+" in "+key)

    def passed():
        row = report["steps"][report["completed"]]
        row["status"]="pass"
        report["completed"]+=1
        print(name,report["completed"],row["step"],flush=True)

    with service("clivmd",env,"--work-dir",run) as daemon:
        def ready():
            check(daemon.poll() is None,"daemon exited")
            return Path(client["CLIVM_SOCKET"]).exists()
        wait(ready)
        session = cli(*args)
        sid = session["identity"]["session_id"]
        try:
            check(session["phase"]=="LEASED" and session["provider"]==provider and
                  session["execution"]==("emulator" if android else "native_vm"),"unexpected session")
            port = None
            if not android:
                port = int((work/(profile+".port")).read_text())
                health = guest(port,"/health")
                report["framebuffer"] = "%dx%d"%(health["fb_width"],health["fb_height"])
                check(health["graphics_ok"] and health["boot_id"],"invalid guest health")
                check((health["fb_width"],health["fb_height"])==size,"guest framebuffer unavailable or wrong size")
            if is_mobile:
                relay_frame(sid)
            capture = Capture(android,port)
            capture.start()
            initial = ui()
            check("Counter: 0" in initial["tv_counter"]["name"],"counter did not start at zero")
            check("item_12" not in initial,"Item #12 initially exposed")
            time.sleep(.65)
            passed()
            for key,value in (("btn_inc1",1),("btn_inc5",6)):
                act("tap",key)
                expect("tv_counter","Counter: "+str(value))
            passed()
            for index,title in enumerate(titles):
                act("type","input_task","--text",title)
                if index==0:
                    act("tap","btn_submit")
                else:
                    act("key",None,"KEYCODE_ENTER" if android else "Enter")
                expect("tv_tasks_summary",f"Tasks: {index+1} (Latest: {title})")
                passed()
            for key,label in (("switch_dark","Dark Theme"),("switch_sync","Auto Sync")):
                act("tap",key)
                nodes = ui()
                if android:
                    check(label+" on" in nodes["tv_last_action"]["name"],label+" did not change")
                else:
                    check(nodes[key]["value"]=="ON",label+" did not change")
            passed()
            for _ in range(6):
                if "item_12" in nodes and nodes["item_12"]["bounds"]["h"]>=28:
                    break
                b = nodes["scroll_list"]["bounds"]
                x,y,h = b["x"]+b["w"]//2,b["y"],b["h"]
                act("swipe",None,"--from",f"{x},{y+h*9//10}","--to",f"{x},{y+h//10}")
                nodes = ui()
            check("item_12" in nodes,"Item #12 not revealed")
            act("tap","item_12")
            expect("tv_selected","Selected: Item #12")
            passed()
            act("tap","btn_inspector")
            nodes = ui()
            check("btn_close_inspector" in nodes,"missing inspector")
            if android:
                details = nodes["inspector_details"]["name"]
                for label in ("Counter: 6","Tasks: 2","Theme: Dark","Selected: Item #12"):
                    check(label in details,"inspector missing "+label)
            else:
                for key,value in (("counter","6"),("tasks","2"),("theme","Dark"),("selected","Item #12")):
                    check(nodes["inspector_"+key]["value"]==value,"wrong inspector "+key)
            time.sleep(.75)
            passed()
            act("key",None,"KEYCODE_BACK" if android else "Back")
            nodes = ui()
            check("btn_close_inspector" not in nodes and "Selected: Item #12" in nodes["tv_selected"]["name"],
                  "inspector still visible or selection lost")
            passed()
            query = "SELECT id,title FROM tasks ORDER BY id"
            if target=="linux":
                # The stock WindowsAdapter declares SQLite unsupported.
                rows = guest(port,"/state/sql",{"query":query})
            else:
                rows = cli("state",sid,"sql","--source","sandbox","--root","@sandbox" if android else "@demo",
                           "--db","verifylab.db","--query",query)["rows"]
            check([r["title"] for r in rows]==titles,"persisted tasks differ")
            report["tasks"]=rows
            if android:
                report["pacing"]="Shortened repeated frames during UIAutomator waits"
            source,expected = capture.stop()
            if is_mobile:
                cli("share",sid,"--stop")
            reset = cli("reset",sid,"app-data" if android else "device")
            check(reset["phase"]=="LEASED","reset failed")
            if not android:
                check(guest(port,"/health")["boot_id"]!=health["boot_id"],"reset did not reboot")
                expect("tv_counter","Counter: 6")
            cli("down",sid)
            sid = None
            passed()
            encode(name,source,expected,size,report)
        finally:
            if sid:
                with contextlib.suppress(Exception):
                    cli("down",sid)

def write_report():
    (out/"summary.json").write_text(json.dumps(results,indent=2)+"\n")
    lines = ["# CLIVM Verify Lab",""]
    for name,r in results.items():
        lines.extend(["## "+name+" · "+r["status"],""])
        if "video" in r:
            lines.extend([f'[{r["video"]}]({r["video"]}) · {r["resolution"]} · {r["duration_s"]:.2f} s · '
                          f'{r["frames"]} frames at 15 fps · {r["bytes"]} bytes',"",
                          f'![Keyframes]({r["strip"]})',""])
        if "pacing" in r:
            lines.extend([r["pacing"],""])
        if "reason" in r:
            lines.extend([r["reason"],""])
        for i,step in enumerate(r.get("steps",[]),1):
            lines.append(f'{i}. {step["status"]} — {step["step"]}')
        lines.append("")
    (out/"REPORT.md").write_text("\n".join(lines))

def interrupt(*_):
    raise KeyboardInterrupt
for sig in (signal.SIGTERM,signal.SIGHUP):
    signal.signal(sig,interrupt)
with socket.socket() as sock:
    sock.bind(("127.0.0.1",0))
    relay_addr="127.0.0.1:"+str(sock.getsockname()[1])
with service("clivm-relay",client,"-listen",relay_addr):
    for name,provider,target,size in [
        ("desktop-vm","qemu-hvf-linux","linux",(1024,640)),
        ("mobile-vm","unixnu-virt","macos",(432,864)),
        ("android-emulator","android-avd","android",(720,1440))]:
        if target=="android" and skip_android:
            results[name] = dict(status="skipped",reason="--skip-android" if sys.argv[4]=="1" else "Missing emulator or APK")
            write_report()
            continue
        report = results[name] = dict(status="fail",provider=provider,completed=0,
                                      steps=[dict(step=s,status="not run") for s in steps])
        try:
            with tempfile.TemporaryDirectory(dir=parent,prefix="lab-") as run:
                run_demo(name,provider,target,size,report,Path(run))
            report["status"]="pass"
        except Exception as exc:
            i = report["completed"]
            if i<len(steps):
                report["steps"][i]["status"]="fail"
            report["reason"]=str(exc) if isinstance(exc,RuntimeError) else type(exc).__name__
            print(name,"failed",exc,file=sys.stderr)
            for log in [work/"clivmd.log",*work.glob("*.serial")]:
                if not log.exists() or target=="android" and log.suffix==".serial":
                    continue
                print(log.name,log.read_text(errors="replace")[-1200:],file=sys.stderr)
        finally:
            for frame in work.glob("frame_*.png"):
                frame.unlink()
            write_report()
sys.exit(int(any(r["status"]=="fail" for r in results.values())))
PY
