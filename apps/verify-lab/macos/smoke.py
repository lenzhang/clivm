"""Exercise the AppKit bridge in an isolated data directory, without Launch Services."""
import base64
import http.client
import json
import os
import socket
import struct
import subprocess
import sys
import tempfile
import time


def call(route, body=None, status=200):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
    try:
        conn.request("GET" if body is None else "POST", route,
                     None if body is None else json.dumps(body),
                     {"Content-Type": "application/json"})
        response = conn.getresponse()
        data = json.load(response)
        assert response.status == status, (route, data)
        return data
    finally:
        conn.close()


def flatten(node):
    yield node
    for child in node["children"]:
        yield from flatten(child)


def check(pid):
    tree = f"/tree?pid={pid}"
    nodes = list(flatten(call(tree)))
    names = [node["title"] for node in nodes]
    assert "item_12" not in names and "item_01" in names
    handle = "@e" + str(names.index("btn_inc5") + 1)
    report = call("/act?epoch=7", {"kind": "tap", "target": {"ref": handle}})
    assert report == {"status": "applied", "input_method": "accessibility"}
    values = {node["title"]: node["value"] for node in flatten(call(tree))}
    assert values["tv_counter"] == "Counter: 5", values
    frame = call("/frame?epoch=7")
    png = base64.b64decode(frame["data"], validate=True)
    assert frame["epoch"] == 7 and frame["format"] == "png"
    assert png.startswith(b"\x89PNG\r\n\x1a\n") and struct.unpack(">II", png[16:24]) == (960, 620)
    assert len(png) > 10000, "empty AppKit rendering"

    def act(kind, **params):
        report = call("/act?epoch=7", dict(kind=kind, epoch=7, **params))
        assert report["status"] == "applied", report

    call("/record/start", {})
    act("type", target={"name": "input_task"}, text="Review 'notes'")
    act("key", key="Enter")
    act("tap", target={"name": "switch_dark"})
    act("scroll", target={"name": "scroll_list"}, to={"x": 690, "y": 0})
    act("tap", target={"name": "item_12"})
    act("tap", target={"name": "btn_inspector"})
    modal = {node["title"]: node["value"] for node in flatten(call(tree))}
    assert "Item #12" in modal["tv_inspector_details"] and "btn_inc1" not in modal
    call("/input", {"kind": "key", "key": "Back"})
    assert "inspector_modal" not in [node["title"] for node in flatten(call(tree))]
    assert call("/record/stop", {})["frames"] >= 2
    assert call("/state/sql", {"query": "SELECT title FROM tasks"}) == [{"title": "Review 'notes'"}]
    assert call("/state/sql", {"query": "SELECT dark, selected FROM state"}) == [{"dark": 1, "selected": 12}]
    call("/state/sql", {"query": "SELECT 1; DELETE FROM tasks"}, status=400)
    call("/stop", {})
    assert not call("/proc")["members"][0]["running"]
    print(f"AppKit self-test passed ({len(nodes)} nodes, 960x620, {len(png)} PNG bytes)")


with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]

with tempfile.TemporaryDirectory(prefix="clivm-verify-mac-", dir="/tmp") as directory:
    env = dict(os.environ, CLIVM_MACOS_BRIDGE_PORT=str(port))
    proc = subprocess.Popen([sys.argv[1], "--data-dir", directory], env=env)
    try:
        deadline = time.monotonic() + 2
        while True:
            try:
                assert call("/proc")["members"][0]["pid"] == proc.pid
                break
            except ConnectionRefusedError:
                if proc.poll() is not None or time.monotonic() >= deadline:
                    raise
                time.sleep(0.03)
        check(proc.pid)
    finally:
        proc.terminate()
        proc.wait(timeout=2)
