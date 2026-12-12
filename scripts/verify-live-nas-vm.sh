#!/usr/bin/env bash
# Run the stock daemon, CLI and relay against headless Alpine/HVF guests.
set -euo pipefail
usage() { echo "Usage: $0 [--template-dir DIR] [--ephemeral-dir DIR]"; }
templates=${CLIVM_TEMPLATE_DIR:-}
ephemeral=${CLIVM_EPHEMERAL_DIR:-/tmp/clivm-live-verify}
while (($#)); do
    case $1 in
        --template-dir) templates=${2:?missing template directory}; shift 2 ;;
        --ephemeral-dir) ephemeral=${2:?missing ephemeral directory}; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *) usage >&2; exit 2 ;;
    esac
done
[[ -n $templates ]] || { usage >&2; exit 2; }
[[ $(uname -sm) == 'Darwin arm64' ]] || { echo 'FAIL: Apple Silicon HVF required' >&2; exit 1; }
bundle=$(cd "$templates/hvf-guest-arm64" && pwd -P)
mkdir -p -- "$ephemeral"
ephemeral=$(cd "$ephemeral" && pwd -P)
cd "$(dirname "$0")/.."
before=$(df -k /)
echo "$before"
work=$(mktemp -d /tmp/clivm-live.XXXXXXXX)
trap 'rm -rf -- "$work"' EXIT
export TMPDIR=$work GOCACHE=$work/go-cache
go build -trimpath -ldflags='-s -w' -o "$work/" ./cmd/clivmd ./cmd/clivm ./cmd/clivm-relay
rm -r -- "$work/go-cache"
export CLIVM_REAL_QEMU
CLIVM_REAL_QEMU=$(command -v qemu-system-aarch64)

# The stock unixnu-virt provider understands raw Apple boot/data images.
# Only in the daemon's private PATH, translate those four template descriptors
# to Linux direct boot and a qcow2 overlay. Preserve the provider's HVF, CPU,
# QMP, forwarded ports and PID so clivmd still owns the complete VM lifecycle.
cat >"$work/qemu-system-aarch64" <<'PY'
#!/usr/bin/env python3
import json, os, re, subprocess, sys
from pathlib import Path

args = sys.argv[1:]
def option(name):
    return args[args.index(name)+1]

def descriptor(path):
    return Path(path).read_text()

if option("-accel") != "hvf" or option("-cpu") != "host" or option("-display") != "none":
    raise SystemExit("expected a headless HVF invocation")
base = descriptor("data-store.img")
overlay = Path.cwd() / "overlay.qcow2"
subprocess.run(["qemu-img", "create", "-q", "-u", "-f", "qcow2", "-F", "qcow2",
                "-b", base, str(overlay), "64M"], check=True)
block = {"driver":"qcow2", "node-name":"data", "file":{"driver":"file", "filename":str(overlay)},
         "backing":{"driver":"qcow2", "read-only":True,
                    "file":{"driver":"file", "filename":base, "locking":"off", "read-only":True}}}
# Both the Apple device bridge and the App Bridge terminate on the agent.
net = option("-netdev").replace("user,", "user,restrict=on,").replace("-:7734", "-:7733")
port = int(re.search(r"hostfwd=tcp:127\.0\.0\.1:(\d+)-:7733", net)[1])
work = Path(os.environ["CLIVM_RUN"])
serial = work / f"{port}.serial"
qmp = option("-qmp")[len("unix:"):].rsplit(",server=",1)[0].replace(",,",",")
(work / f"{port}.json").write_text(json.dumps({"pid":os.getpid(), "overlay":str(overlay), "qmp":qmp}))
cmd = [os.environ["CLIVM_REAL_QEMU"], "-name", work.name, "-M", "virt,gic-version=3",
       "-accel", "hvf", "-cpu", "host", "-smp", option("-smp"), "-m", option("-m"),
       "-display", "none", "-monitor", "none", "-serial", "file:"+str(serial),
       "-kernel", descriptor(option("-bios")), "-initrd", descriptor("boot.img"),
       "-append", descriptor(Path(os.environ["CLIVM_UNIXNU_TEMPLATE_DIR"]) / "systemos.img"),
       "-blockdev", json.dumps(block), "-device", "virtio-blk-pci,drive=data",
       "-device", "virtio-rng-pci", "-netdev", net, "-device", "virtio-net-pci,id=nic0,netdev=net0",
       "-qmp", option("-qmp")]
os.execv(cmd[0], cmd)
PY
chmod 0700 "$work/qemu-system-aarch64"

python3 - "$work" "$bundle" "$ephemeral" <<'PY'
import base64, concurrent.futures, hashlib, http.client, json, os, secrets, shutil
import signal, socket, struct, subprocess, sys, tempfile, time, urllib.parse
from pathlib import Path

work, bundle, parent = map(Path, sys.argv[1:])
base = bundle / "disk.qcow2"
rows = []
children = []
phase = "template"
def require(condition, reason):
    if not condition:
        raise RuntimeError(reason)

def passed(label, detail):
    rows.append(("PASS", label, detail))

def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()

def wait_for(predicate, reason, seconds=10):
    end = time.monotonic()+seconds
    while time.monotonic()<end:
        if predicate():
            return
        time.sleep(.05)
    raise RuntimeError(reason)

def launch(args, env):
    with (work / (args[0]+".log")).open("wb") as log:
        p = subprocess.Popen([str(work / args[0]), *args[1:]], cwd=work, env=env,
                             stdout=log, stderr=log, start_new_session=True)
    children.append(p)
    return p

def cli(*args):
    proc = subprocess.run([work / "clivm", "--json", *args], cwd=work, env=client,
                          capture_output=True, text=True, timeout=110)
    if proc.returncode:
        raise RuntimeError(f"clivm {args[0]} failed: {proc.stderr or proc.stdout}")
    return json.loads(proc.stdout)

def up(_):
    session = cli("up", "--provider", "unixnu-virt", "--target", "macos", "--app-id", "clivm.demo")
    require(session["execution"]=="native_vm" and session["phase"]=="LEASED", "VM not leased")
    return session["identity"]["session_id"]

def get(port, path):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=6)
    try:
        conn.request("GET", "/"+path)
        res = conn.getresponse()
        require(res.status==200, f"GET {path} returned {res.status}")
        return json.load(res)
    finally:
        conn.close()

def rpc(port, method, params=None):
    req = {"jsonrpc":"2.0","method":method,"id":1,"params":params}
    with socket.create_connection(("127.0.0.1",port),timeout=5) as conn:
        conn.sendall(json.dumps(req).encode()+b"\n")
        with conn.makefile("rb") as stream:
            reply = json.loads(stream.readline(2<<20))
    require(reply["id"]==1 and reply["jsonrpc"]=="2.0" and "result" in reply, "invalid JSON-RPC reply")
    return reply["result"]

def frame(packet):
    png = base64.b64decode(packet["data"], validate=True)
    require(png[:8]==b"\x89PNG\r\n\x1a\n" and png[12:16]==b"IHDR" and
            struct.unpack(">II", png[16:24])==(800,480) and png[-8:-4]==b"IEND",
            "invalid 800x480 PNG")
    return png

def check_disks(port):
    # The NAS may ignore chmod. Verify both backing nodes in the live graph.
    meta = json.loads((work/f"{port}.json").read_text())
    require(meta["pid"] in processes(), "QEMU PID missing")
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(5)
        sock.connect(meta["qmp"])
        with sock.makefile("rb") as stream:
            require("QMP" in json.loads(stream.readline()), "missing QMP greeting")
            for command in ("qmp_capabilities","query-named-block-nodes"):
                sock.sendall(json.dumps({"execute":command}).encode()+b"\n")
                reply = json.loads(stream.readline())
                while "event" in reply:
                    reply = json.loads(stream.readline())
                require("return" in reply, f"QMP rejected {command}")
    nodes = reply["return"]
    backing = {n["drv"] for n in nodes if n["file"]==str(base) and n["ro"]}
    require(backing=={"file","qcow2"}, "NAS backing nodes are not read-only")
    require(any(n["node-name"]=="data" and n["drv"]=="qcow2" and not n["ro"] and
                n["file"]==meta["overlay"] and n.get("backing_file")==str(base) for n in nodes),
            "unexpected writable overlay or backing chain")
    return Path(meta["overlay"])

def probe(port):
    info = get(port,"health")
    require(info["graphics_ok"] and info["uptime_ms"]>0 and info["boot_id"] and
            info["uname"].endswith(" arm64") and info["kernel"].endswith("-virt") and
            info["state_path"]=="/mnt/data/state.json" and info["state_mount"]=="/dev/vda vfat",
            "invalid guest probe or unmounted state volume")
    other = rpc(port,"probe")
    require(other["boot_id"]==info["boot_id"] and other["frame_id"]>info["frame_id"],
            "HTTP and JSON-RPC probes disagree")
    require(abs(time.time()*1000-info["unix_ms"])<2000, "guest clock out of sync")
    serial = (work / f"{port}.serial").read_text(errors="replace")
    marker = "CLIVM_GUEST_READY"
    require(marker in serial and info["hostname"] in serial, "missing serial marker")
    info["ready"] = serial.rsplit(marker,1)[1].split("uptime ")[1].split()[0]
    return info

def ui(sid):
    return cli("ui",sid)["nodes"]

def submit(sid,name):
    for args in (("type","--name","Name","--text",name),("tap","--name","Submit")):
        result = cli("act",sid,*args)
        require(result["execution"]["status"]=="applied", "action not applied")
    wait_for(lambda:any(n.get("name")=="Submitted: "+name for n in ui(sid)), "submit did not settle")

def check_state(port,name):
    data = get(port,"state")
    require(data=={"name":name,"submitted":name,"submit_count":1}, f"unexpected disk state {data}")

def relay_test(sid,port):
    lease = cli("share",sid,"--mode","interactive","--relay-url",relay_url)
    url = urllib.parse.urlsplit(lease["relay_share_url"])
    require(url.netloc==relay_addr, "wrong relay")
    def connect(action, body=None):
        conn = http.client.HTTPConnection("127.0.0.1",relay_port,timeout=8)
        path = url.path+"/"+action+"?"+url.query
        if body is None:
            conn.request("GET",path)
        else:
            conn.request("POST",path,json.dumps(body),{"X-Clivm-Viewer":viewer,"Content-Type":"application/json"})
        response = conn.getresponse()
        require(response.status in (200,204),f"relay {action} HTTP {response.status}")
        return response
    viewer = None
    images = []
    with connect("stream") as stream:
        end = time.monotonic()+12
        while len(images)<2 and time.monotonic()<end:
            line = stream.readline()
            require(line,"relay closed stream")
            if line.startswith(b"event: "):
                msg = json.loads(stream.readline().split(b": ",1)[1])
                if line.strip()==b"event: hello":
                    viewer = msg["viewer"]
                if line.strip()==b"event: frame":
                    images.append(frame(msg))
        require(viewer and len(images)==2 and images[0]!=images[1],"static relay frames")
        connect("control",{"target_owner":"HUMAN_CONTROL"}).close()
        connect("input",{"kind":"text","text":"!"}).close()
        connect("control",{"target_owner":"AGENT_CONTROL"}).close()
    cli("share",sid,"--stop")
    require(get(port,"ui_tree")["nodes"][1]["value"]==single+"!", "relay input not delivered")

def processes():
    listing = subprocess.check_output(["ps","-axww","-o","pid=,command="],text=True)
    return [int(line.split()[0]) for line in listing.splitlines()
            if "qemu-system-aarch64" in line and "-name "+work.name+" " in line]

def shutdown():
    for p in reversed(children):
        if p.poll() is None:
            p.terminate()
            try:
                p.wait(timeout=15)
            except subprocess.TimeoutExpired:
                os.killpg(p.pid,signal.SIGKILL)
                p.wait()
    # Only target QEMU processes with this run's unique name.
    for pid in processes():
        try:
            os.kill(pid,signal.SIGKILL)
        except ProcessLookupError:
            pass
    wait_for(lambda:not processes(), "QEMU process survived teardown")
    shutil.rmtree(run)
    require(not run.exists(), "ephemeral directory survived teardown")

def interrupt(*_):
    raise KeyboardInterrupt

for sig in (signal.SIGTERM,signal.SIGHUP):
    signal.signal(sig,interrupt)
run = Path(tempfile.mkdtemp(prefix="live-",dir=parent))
failed = False
try:
    for location in (base,run):
        subprocess.run(["df","-k",location],check=True)
    require(subprocess.check_output(["df","-P",run],text=True).splitlines()[-1].startswith("/dev/"),
            "ephemeral directory must be on local storage")
    hashes = json.loads((bundle/"manifest.json").read_text())["sha256"]
    for name in ("vmlinuz-virt","initramfs-clivm.cpio.gz","disk.qcow2"):
        require(digest(bundle/name)==hashes[name], f"manifest mismatch for {name}")
    original = digest(base)
    storage = subprocess.check_output(["df","-P",base],text=True).splitlines()[-1].split()[0]
    passed(phase,("local base" if storage.startswith("/dev/") else "network base")+" SHA-256 "+original)
    phase = "daemon + relay"
    profile = work / "profile"
    profile.mkdir()
    for name,value in {"edk2.fd":bundle/"vmlinuz-virt","boot.img":bundle/"initramfs-clivm.cpio.gz",
                       "systemos.img":"console=ttyAMA0 panic=-1","data-store.img":base}.items():
        (profile/name).write_text(str(value))
    client = dict(os.environ, CLIVM_SOCKET=str(work/"daemon.sock"))
    client.pop("CLIVM_HOST",None)
    client.pop("CLIVM_SESSION",None)
    daemon = dict(client, TMPDIR=str(run), CLIVM_RUN=str(work), PATH=str(work)+":"+os.environ["PATH"],
                  CLIVM_UNIXNU_TEMPLATE_DIR=str(profile), CLIVM_UNIXNU_BACKEND="qemu-hvf",
                  CLIVM_UNIXNU_CPUS="2", CLIVM_UNIXNU_MEMORY_MIB="256", CLIVM_UNIXNU_KSM="0")
    with socket.socket() as sock:
        sock.bind(("127.0.0.1",0))
        relay_port=sock.getsockname()[1]
    relay_addr=f"127.0.0.1:{relay_port}"
    relay_url="http://"+relay_addr
    relay=launch(["clivm-relay","-listen",relay_addr],client)
    server=launch(["clivmd"],daemon)
    def ready():
        require(server.poll() is None and relay.poll() is None,"daemon or relay exited")
        with socket.socket() as s:
            return Path(client["CLIVM_SOCKET"]).exists() and s.connect_ex(("127.0.0.1",relay_port))==0
    wait_for(ready,"daemon or relay unavailable")
    passed(phase,"private control socket and loopback relay")
    phase = "HVF boot"
    start=time.monotonic()
    sid=up(0)
    port=int(next(work.glob("*.serial")).stem)
    info=probe(port)
    require(check_disks(port) in run.rglob("*.qcow2"), "overlay outside ephemeral directory")
    require(len(processes())==1 and info["hostname"] in ui(sid)[1]["name"], "wrong HVF guest")
    passed(phase,f'{info["uname"]}, guest ready at {info["ready"]}s, CLI up in {time.monotonic()-start:.2f}s')
    phase = "Windows JSON-RPC"
    nodes = rpc(port,"uia",{"app_id":"clivm.demo"})["nodes"]
    require({n["test_id"] for n in nodes}=={"title","name_input","submit_btn","reset_btn","status_label","clock_label"},
            "incomplete UI tree")
    frame({"data":rpc(port,"dxgi")})
    passed(phase,"probe, UIA and DXGI over guest port 7733")
    phase = "clock + framebuffer"
    cli("clock",sid,"freeze","2026-01-01T00:00:00Z")
    cli("clock",sid,"advance","3s")
    require(ui(sid)[-1]["value"]=="2026-01-01T00:00:03Z","app clock failed")
    first, second=get(port,"frame?epoch=1"),get(port,"frame?epoch=1")
    require(second["frame_id"]>first["frame_id"] and frame(first)!=frame(second),"static frames")
    passed(phase,"800x480 PNG changes with frozen clock")
    phase = "CLI type + tap"
    single="single-"+secrets.token_hex(4)
    submit(sid,single)
    check_state(port,single)
    passed(phase,"settled UI and guest file agree")
    phase = "relay stream + input"
    relay_test(sid,port)
    passed(phase,"two distinct PNGs and interactive return path")
    phase = "CoW persistence"
    cli("reset",sid,"device")
    reboot=probe(port)
    require(reboot["boot_id"]!=info["boot_id"],"device did not reboot")
    check_state(port,single)
    require(ui(sid)[2]["value"]==single,"reloaded input differs from disk")
    cli("down",sid)
    require(not processes() and not list(run.rglob("*.qcow2")), "single VM leaked")
    passed(phase,"new boot ID, same submitted value")
    (work/f"{port}.serial").unlink()
    phase = "3 concurrent HVF guests"
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
        ids=list(pool.map(up,range(3)))
        ports=[int(f.stem) for f in work.glob("*.serial")]
        require(len(ports)==len(processes())==3,"expected three running QEMU instances")
        overlays={check_disks(p) for p in ports}
        require(len(overlays)==3 and overlays==set(run.rglob("*.qcow2")), "overlays not independent")
        passed("QMP backing chains","one read-only base, three local writable qcow2 overlays")
        hosts={probe(p)["hostname"]:p for p in ports}
        require(len(hosts)==3,"guest identity collision")
        bound=[hosts[ui(s)[1]["name"].split()[0]] for s in ids]
        require(set(bound)==set(ports),"duplicate VM endpoint")
        for p in bound:
            require(get(p,"state")["submit_count"]==0,"new VM inherited state")
        names=[f"vm{i}-"+secrets.token_hex(4) for i in range(1,4)]
        list(pool.map(submit,ids,names))
        for p,name in zip(bound,names):
            check_state(p,name)
        require(len(processes())==3 and digest(base)==original,"guest exited or backing disk changed")
        list(pool.map(lambda s:cli("down",s),ids))
    passed(phase,"isolated records "+", ".join(names))
    phase = "teardown"
    require(not processes() and not list(run.rglob("*.qcow2")),"daemon leaked VMs or overlays")
    require(digest(base)==original,"base image changed after teardown")
    passed(phase,"0 run-owned QEMU processes, 0 overlays, unchanged base SHA-256")
except (Exception,KeyboardInterrupt) as exc:
    failed=True
    rows.append(("FAIL",phase,str(exc) or "interrupted"))
    for log in [*work.glob("*.serial"),*work.glob("*.log"),*run.rglob("runtime.log")]:
        print(log.name,log.read_text(errors="replace")[-1000:],file=sys.stderr)
finally:
    shutdown()
    print("\nRESULT  CHECK                      DETAIL")
    for status,label,detail in rows:
        print(f"{status:<8}{label:<27}{detail}")
sys.exit(int(failed))
PY
rm -rf -- "$work"
trap - EXIT
after=$(df -k /)
echo "$after"
delta=$(( $(awk 'END {print $4}' <<<"$before") - $(awk 'END {print $4}' <<<"$after") ))
if ((delta >= 50*1024)); then
    echo "FAIL    SSD usage delta            $delta KiB (limit 50 MiB)" >&2
    exit 1
fi
echo "PASS    SSD usage delta            $delta KiB (< 50 MiB)"
