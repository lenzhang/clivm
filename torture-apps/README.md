# CLIVM TortureApp

Run `go run ./torture-apps` from the repository root on macOS. The command prints
a JSON action result and exits after destroying the instance. It requires
`/usr/bin/sqlite3`. No emulator, desktop session, daemon or third-party package
is needed. Run `go test -race ./...` for the complete suite.

The smoke test checks for a changing countdown and a stable Submit revision
within 300 ms. A WebSocket ping/pong runs over an in-memory duplex connection.
Background sync and foreground responses are synthetic observations. The order
transaction, WAL, online backup, PNG encoding and frame decoding are real.

## Integration

Use `torture.NewProvider()`, then `Create`, `Start`, and `Instance(id)`. The
instance satisfies both adapter interfaces. Use `BindSession` for frame routing
and `Epoch()` for requests. Always call `Destroy` to reap SQLite and remove the
private directory. Each instance starts at epoch 1. Process reset preserves
orders. App data, device and scenario resets clear them. Scenario reset also
clears injected faults. Every reset invalidates old requests and events.

| Operation | Expected observation |
| --- | --- |
| Tap `@e_submit` | One new row in `@sandbox/app.db`, direct POST /orders 201 and unrelated GET /sync 500 |
| Repeat the same action ID at the adapter | Another row. Deduplication belongs in the engine. |
| Scroll then tap old `@e_del_1` | Stale ref. A fresh fingerprint or selector scoped to `order-1002` can delete the new item. |
| Tap `@e_camera` | App taps blocked until `@sys_allow` |
| Apply `crash_renderer` | Child exit in the process group and OS events, main still running |
| Freeze, apply `subscribed_active`, advance 30 s | `VerifyFixture("subscribed_expired")` succeeds |
| Set `Faults.ClockSkew` or `Faults.BrokenGraphics` | Barrier reports skew or fails the dynamic frame check |
| Apply `delayed_failure` | Optimistic success, then direct 503 and no new row |
| Apply `disconnect_after_submit` | Unknown outcome after commit. Resume to read the count without retrying. |
| Apply `offline`, `online`, `hang`, or `out_of_order` | Network transition, stalled UI, or logs with reversed timestamps and increasing sequence numbers |

Use the same starting cursor for both event drains. The instance retains a
bounded event history. `CaptureFrame` emits PNG on demand and `CaptureSVG`
provides an inspectable vector view.
