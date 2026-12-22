# clivm-touch

An extension for HarmonyOS's `uitest` with which a share viewer's finger stays
down while it moves. `touch.c` describes how it is started and its protocol.
clivmd carries the compiled library, `internal/adapters/harmony/clivm-touch.so`,
copies it to the emulator when a share starts and removes it again.

After a change, compile it with the native SDK of DevEco Studio and commit the
result:

```sh
native/harmony-touch/build.sh
```
