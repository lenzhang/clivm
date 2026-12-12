# Headless macOS runner

Build on Apple Silicon with macOS 14 or later. Sign the executable with the
virtualization entitlement before running it.

```sh
swift build
runner="$(swift build --show-bin-path)/clivm-vz-runner"
codesign --force --sign - --entitlements clivm-vz.entitlements "$runner"
"$runner" inspect-host
```

Inspection requests restore catalog metadata only. Use the hardware model
associated with the installed guest. The base64 form is accepted by init-aux.
Store its decoded bytes in HardwareModel.bin for run. Each fresh instance
needs a private disk, a new auxiliary image and a new machine ID. Keep all
three together when resuming a saved instance.

```sh
"$runner" init-aux --hw-model "$MODEL_BASE64" --aux Aux.img --machine-id MachineID.bin
"$runner" run --disk Disk.img --aux Aux.img --hw-model HardwareModel.bin \
    --machine-id MachineID.bin --cpus 4 --memory-mib 8192 --control-sock control.sock
```

Use a private directory and a short, unused socket path. Each UTF-8 JSON line
receives one reply containing ok, state and an optional error. The commands
below can share one connection.

```json
{"command":"status"}
{"command":"pause"}
{"command":"save-state","path":"local.vzvmsave"}
{"command":"resume"}
{"command":"stop"}
```

Saving pauses a running VM and leaves it paused. Preserve the corresponding
disk and auxiliary state before resuming. Stop forcibly stops the VM. Pass
`--restore-state local.vzvmsave` to run with the original configuration and
matching storage on the same host. The runner resumes after a successful
restore. No host display view is created.
