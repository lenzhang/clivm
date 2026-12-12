"""Run with python3 smoke.py /path/to/libCLIVMAppBridgeInject.dylib on Apple Silicon."""
import http.client
import http.server
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time


class TestServer(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"ok")

    def log_message(self, *args):
        pass


def rpc(port, method, params):
    client = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
    try:
        request = dict(jsonrpc="2.0", id=1, method=method, params=params)
        client.request("POST", "/__clivm/rpc", json.dumps(request),
                       {"Content-Type": "application/json"})
        return json.load(client.getresponse())["result"]
    finally:
        client.close()


with tempfile.TemporaryDirectory() as work, http.server.HTTPServer(("127.0.0.1", 0), TestServer) as server:
    source = Path(work, "main.swift")
    binary = Path(work, "Client")
    source.write_text("""
import Foundation
let endpoint = URL(string: CommandLine.arguments[1])!
URLSession.shared.dataTask(with: endpoint) { data, _, error in
    guard error == nil && data == Data("ok".utf8) else { exit(1) }
    print("response received")
}.resume()
dispatchMain()
""")
    subprocess.run(["xcrun", "swiftc", "-g", str(source), "-o", str(binary)], check=True)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        port = probe.getsockname()[1]
    env = dict(os.environ, DYLD_INSERT_LIBRARIES=str(Path(sys.argv[1]).resolve()),
               CLIVM_APP_BRIDGE_PORT=str(port), CLIVM_APP_BRIDGE_EPOCH="3")
    endpoint = f"http://127.0.0.1:{server.server_port}/example?omit-me"
    proc = subprocess.Popen([str(binary), endpoint], env=env)
    try:
        for attempt in range(100):
            if proc.poll() is not None:
                raise RuntimeError(f"client exited with status {proc.returncode}")
            try:
                if rpc(port, "ping", {}) == {"ok": True}:
                    print("bridge ping OK")
                    break
            except OSError:
                pass
            time.sleep(0.05)
        else:
            raise RuntimeError("bridge did not start")
        for attempt in range(100):
            page = rpc(port, "events.drain", {"epoch": 3, "since": 0})
            if page["events"]:
                break
            time.sleep(0.05)
        print(page)
        assert [e["summary"] for e in page["events"]] == ["GET 200"]
        assert "omit-me" not in json.dumps(page)
        assert rpc(port, "events.drain", {"epoch": 3, "since": page["cursor"]})["events"] == []
        assert rpc(port, "events.drain", {"epoch": 2, "since": 0})["events"] == []
    finally:
        proc.kill()
        proc.wait()
        server.shutdown()
