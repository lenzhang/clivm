# Contributing to CLIVM

## 1. Architecture and core contracts

Read [the architecture specification](docs/ARCHITECTURE_V0_2.md) before changing core interfaces or adding a provider or adapter.

- `internal/protocol/` defines session identity, capabilities, actions and events.
- `internal/storage/` manages disk clones and overlays.
- `internal/providers/` owns the lifecycle of each emulator or VM.
- `internal/adapters/` implements device input, frame capture and app inspection.
- `internal/bootstrap/` handles host diagnostics, setup and saved configuration.

## 2. Development and verification

Use a separate Git worktree and branch for each parallel task. Agree on non-overlapping file ownership before starting. Keep each commit focused on one change and add tests for new behavior.

Run both checks on the integrated changes before merging to `main`.

```sh
go vet ./...
go test -race -count=1 ./...
```

## 3. Host safety

- Run automated tests headlessly. Never open visible windows or browsers. Capture only guest framebuffers and send input only to virtual devices.
- Scope every ADB command to a validated `emulator-<port>` serial and every HDC command to a validated loopback target `127.0.0.1:<port>`. Reject missing or invalid targets before invoking either tool. Never use unscoped ADB or fastboot commands, or interact with physical USB devices.
- Keep base images read-only. Use copy-on-write storage (APFS clonefile, reflinks or qcow2 overlays) and remove temporary session files after every run, including failed tests.
