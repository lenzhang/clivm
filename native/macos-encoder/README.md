# Share encoder

`clivm-macos-encoder` compresses shared guest screens with VideoToolbox, on
the media engine of the Mac. clivmd starts one process for each viewer of a
shared session and stops it when the viewer leaves. It reads RGBA pictures
from stdin and writes H.264 or JPEG to stdout. The comment at the top of
`main.swift` describes the messages.

clivmd looks for it next to itself, in `~/.clivm/bin` and in `PATH`. Without
it, and on Linux and Windows hosts, clivmd compresses pictures as JPEG on the
CPU. `clivm setup` builds and installs it from a checkout. Releases for Apple
silicon contain it. `clivm doctor` shows `share encoding hardware` when it is
found.

```sh
swift build -c release
```

It refuses to fall back to the software encoders of VideoToolbox, which are no
faster than the one in clivmd.
