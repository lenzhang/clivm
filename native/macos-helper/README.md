# macOS guest helper

`clivm-macos-helper` runs inside a macOS guest. It serves clivmd over HTTP
on a virtio socket, reads app UI trees with Accessibility, posts input
with CGEvent, installs app builds and reads app state. It never asks for
a permission. The only window it draws is the graphics canary that the
restore barrier asks for. macOS still shows a few things that would wait
for a person: on a first login, and every month after, a confirmation
that the helper may capture the screen; a month after the last one, a
notice under the menu bar that the helper is accessing the screen, which
stays about 20 s; and notification banners such as App Background
Activity. Every session starts with its template's dates, so once a
template is a month old each session raises the notice. The barrier and
`POST /prompts/clear` answer the dialogs and dismiss the notices that name
this helper, and close the banners.

Build it with `swift build -c release`. `clivm template prepare --target
macos` installs it in a template. Do not install it by hand.

| Part | Where prepare installs it |
| --- | --- |
| Helper | `/usr/local/bin/clivm-macos-helper` |
| Agent in the user's session: `serve --vsock-port 7733` | `/Library/LaunchAgents/com.clivm.macos-helper.plist` |
| Root daemon that sets the clock and can renew the guest's DHCP lease for the agent | `/Library/LaunchDaemons/com.clivm.privileged.plist` |

Prepare grants the helper's path Accessibility, PostEvent, ScreenCapture
and file access in the guest's TCC databases while the guest is powered
off. It also turns off sleep, the screen saver, the screen lock, software
updates and Spotlight indexing.

```sh
clivm-macos-helper --version
clivm-macos-helper --check-permissions
clivm-macos-helper --tree --pid "$APP_PID"
clivm-macos-helper serve --vsock-port 7733 [--tcp 7733]
```

`--tcp` also listens on TCP, for guests reached through QEMU port
forwarding, such as UniXNU. It accepts loopback and private IPv4 peers
(including QEMU's 10.0.2.2 gateway) and rejects other addresses.

## Routes

Requests and replies are JSON. An error reply has a non-2xx status and
`{"error": "..."}`. Status 503 means a missing permission, a locked screen
or a session not on the console.

| Route | Contract |
| --- | --- |
| `GET /version` | Version, protocol (4), permissions, console and lock state, backing scale |
| `GET /clock` | `{"unix_ms": N}`. The host reads it three times and keeps the shortest round trip to measure the skew |
| `POST /clock` | `{"offset_ms": N}` shifts the clock by N ms, which the host measured. Protocol 3 |
| `POST /barrier` | `{"host_unix_ms": N, "canary": "guest", "clock": "host"}`. Checks the canary in a capture, clears system prompts, checks that a primary network interface is present and reports `channel_ok`, `network_reset_ok`, `graphics_canary_ok`, `cleared_prompts` and `failure_reason`. It does not renew the DHCP lease. With `"clock": "host"` it leaves the clock to `POST /clock`; without it, it sets the clock from `host_unix_ms`, which counts the request's wait in a busy guest as skew |
| `POST /prompts/clear` | Answers the system dialogs and dismisses the screen capture notices that name this helper, and closes notification banners. Reports what it cleared |
| `POST /canary` | `{"color": "RRGGBB"}` shows a 64 pt square, `{"color": "hide"}` hides it |
| `GET /frame?epoch=N` | The screen as a FramePacket of PNG, in pixels. With `raw=1` the body is the PNG itself, and the epoch, size, scale and capture time are in `X-Clivm-*` headers. Protocol 4 |
| `GET /tree?pid=N` | The app's Accessibility tree, with `focused_window` |
| `GET /frontmost` | The frontmost app's PID, bundle ID and name |
| `POST /input` | `{"action": ActionRequest}` or `{"remote": RemoteInputEvent}`, in points |
| `POST /launch`, `POST /stop` | `{"app_id": ID}`. Launch waits up to 5 s for a regular app's first window |
| `GET /proc?app_id=ID` | The app's process group |
| `POST /deploy` | A tar stream of one `.app`, with `X-Clivm-App-Id` and `X-Clivm-Mode` headers. JSON `{"app_id", "artifact_path", "mode"}` installs a bundle that is already in the guest, or restarts the installed app when the path is empty |
| `POST /reset` | `{"scope": "process"\|"app-data", "app_id": ID}` stops the app and, for app-data, deletes its containers, preferences, caches and saved state. The host starts it again |
| `GET /state/roots?app_id=ID` | Read-only roots: `@sandbox`, `@support`, `@cache`, `@prefs`, `@home` |
| `POST /state/sql` | `{"root", "db", "query"}` runs one read-only query, up to 1,000 rows |
| `GET /events?since=N` | App exits and crash reports since the cursor |

## Frames

The first `GET /frame` starts a ScreenCaptureKit stream of the main display,
which stops after 30 s without requests. The stream delivers a frame only
when the screen changes. While requests keep coming, the helper encodes each
new frame as it arrives, on all cores, so a request finds it ready. A request
within 150 ms of a route that changes the screen (`/input`, `/launch`,
`/stop`, `/deploy`, `/reset`, `/canary`, `/prompts/clear`, `/barrier`) waits up
to 100 ms for a frame the display showed at least 33 ms after the route.
The display can show a frame composed before the input more than a refresh
after it. Pointer input returns once the pointer has moved. `fresh=MS`
instead waits up to MS for a frame shown after the request; recordings send
`fresh=0`. `source=screenshot` takes one screenshot with
`SCScreenshotManager` instead, for comparison.

A 1440x900 frame is about 1.7 MB and takes about 8 ms to encode on four
cores, against 35 ms for ImageIO. The headers `X-Clivm-Wait-Ms`,
`X-Clivm-Encode-Ms` and `X-Clivm-Source` show where a frame's time went.

`clivm-macos-helper privileged --socket PATH --uid UID` is the root
daemon. It takes JSON lines from that user only: `{"op":"clock","offset_ms":N}`
and `{"op":"renew"}`. Nothing calls `renew` automatically today; it runs
`ipconfig set <interface> DHCP`.
