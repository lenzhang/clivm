# macOS guest helper

Build with `swift build`. Run the executable from the logged-in guest session.
It never requests a permission prompt or creates a window.

```sh
.build/debug/clivm-macos-helper --version
.build/debug/clivm-macos-helper --check-permissions
.build/debug/clivm-macos-helper --tree --pid "$APP_PID"
```

The permission check emits a JSON boolean named `trusted`. Tree inspection
requires Accessibility trust and a running application that exposes AX
attributes. Missing attributes are null. The tree is capped at 4,096 nodes
and depth 48. Permission denial exits with status 77.

## Host integration

The Go provider accepts an entitled headless `VZRunner`. It clones a powered-off
bundle including auxiliary storage, reserves one of two worker slots, and
passes the bundle to the runner. The runner supplies a fresh machine identity
and a `GuestBridge.Dial` function bound to that guest's virtio socket.
The Swift executable is the CLI component. A guest HTTP service is required
to expose it over that transport.

| Guest HTTP route | Contract |
| --- | --- |
| GET /tree?pid=N | Helper tree JSON |
| GET /frame?epoch=N | JSON FramePacket for that epoch |
| POST /input | RemoteInputEvent to guest input |
| POST /reset | ResetRequest |
| POST /barrier | JSON with channel_ok, clock_skew_ms, network_reset_ok, graphics_canary_ok, failure_reason |

Guest IO never falls back to host input or screen capture.
