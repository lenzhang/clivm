# macOS guest helper

`clivm-macos-helper` runs inside a macOS guest. It serves clivmd over HTTP
on a virtio socket, reads app UI trees with Accessibility, posts input
with CGEvent, installs app builds and reads app state. It never shows a
permission prompt. The only window it draws is the graphics canary that
the restore barrier asks for.

Build it with `swift build -c release`. `clivm template prepare --target
macos` installs it in a template. Do not install it by hand.

| Part | Where prepare installs it |
| --- | --- |
| Helper | `/usr/local/bin/clivm-macos-helper` |
| Agent in the user's session: `serve --vsock-port 7733` | `/Library/LaunchAgents/com.clivm.macos-helper.plist` |
| Root daemon that sets the clock and renews DHCP leases for the agent | `/Library/LaunchDaemons/com.clivm.privileged.plist` |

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
forwarding, such as UniXNU.

## Routes

Requests and replies are JSON. An error reply has a non-2xx status and
`{"error": "..."}`. Status 503 means a missing permission, a locked screen
or a session not on the console.

| Route | Contract |
| --- | --- |
| `GET /version` | Version, protocol (2), permissions, console and lock state, backing scale |
| `GET /clock` | `{"unix_ms": N}`. The host reads it three times to measure the skew |
| `POST /barrier` | `{"host_unix_ms": N, "canary": "host"\|"guest"}`. Sets the clock if it is more than 100 ms off, renews the DHCP lease and reports `channel_ok`, `clock_skew_ms`, `network_reset_ok`, `graphics_canary_ok` and `failure_reason` |
| `POST /canary` | `{"color": "RRGGBB"}` shows a 64 pt square, `{"color": "hide"}` hides it |
| `GET /frame?epoch=N` | The screen with ScreenCaptureKit, as a FramePacket. The host's own capture is preferred |
| `GET /tree?pid=N` | The app's Accessibility tree, with `focused_window` |
| `GET /frontmost` | The frontmost app's PID, bundle ID and name |
| `POST /input` | `{"action": ActionRequest}` or `{"remote": RemoteInputEvent}`, in points |
| `POST /launch`, `POST /stop` | `{"app_id": ID}` |
| `GET /proc?app_id=ID` | The app's process group |
| `POST /deploy` | A tar stream of one `.app`, with `X-Clivm-App-Id` and `X-Clivm-Mode` headers. JSON `{"app_id", "artifact_path", "mode"}` installs a bundle that is already in the guest, or restarts the installed app when the path is empty |
| `POST /reset` | `{"scope": "process"\|"app-data", "app_id": ID}` stops the app and, for app-data, deletes its containers, preferences, caches and saved state. The host starts it again |
| `GET /state/roots?app_id=ID` | Read-only roots: `@sandbox`, `@support`, `@cache`, `@prefs`, `@home` |
| `POST /state/sql` | `{"root", "db", "query"}` runs one read-only query, up to 1,000 rows |
| `GET /events?since=N` | App exits and crash reports since the cursor |

`clivm-macos-helper privileged --socket PATH --uid UID` is the root
daemon. It takes JSON lines from that user only: `{"op":"clock","offset_ms":N}`
and `{"op":"renew"}`.
