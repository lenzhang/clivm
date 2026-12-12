# Android FastUI

Build with a JDK supporting Java 11, Android SDK Platform 35, and build-tools
35.0.0 or `d8` on PATH. Set `ANDROID_SDK_ROOT` for a nondefault SDK location.

```sh
./native/android-fastui/build.sh
export CLIVM_ANDROID_FASTUI_JAR=/tmp/clivm-android-fastui/clivm-fastui.jar
```

Set the variable before starting the daemon. The first inspection attaches to
an existing server or pushes the jar and starts it. Standalone Go callers can
use `Adapter.EnableFastUI(ctx, jarPath)` and `Adapter.DisableFastUI(ctx)`.
The provider removes its forward during teardown.

The server listens on guest loopback port 17733. Use only in isolated test
AVDs. Guest processes that can reach loopback can read the XML hierarchy
through `GET /dump`. The adapter uses a shell-only per-process key for tap
injection and for releasing UiAutomation before a fallback dump. Other
gestures, key events and text input use the emulator-scoped shell transport.
A failed tap is never automatically repeated.

To use a warm boot, save a named snapshot with
`Provider.SaveWarmSnapshot(ctx, id, name)` before signing in or opening
external connections. Set `CLIVM_ANDROID_SNAPSHOT` before provider creation
or assign `Provider.Snapshot` before startup. The provider disables automatic
snapshot saving on exit. An empty name selects cold boot.
