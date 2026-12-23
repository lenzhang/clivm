# Deliver with video proof

Record only the requested guest and use synthetic data. Check the installed
command set and `clivm capabilities` before relying on recording, network
controls or L1 probes.

## Make one edge case repeatable

1. Select a known fixture and verify the starting state. Note the build,
   epoch and initial event cursor. Check `clivm state roots` for a supported
   database before using read-only SQL.
2. If the debug build supports zero-code L1 injection, confirm the app bridge
   reports coverage for the client under test. Otherwise use a test build
   with the bridge enabled or report the probe gap.
3. Where available, choose `clivm net mock` for a fixed error response,
   `clivm net throttle` for slow links, or `clivm net replay` for a sanitized
   sequence. Check command help for route scope and cleanup. Verify a rule
   match and isolate one variable per run. Avoid live transactions.
4. For example, simulate a failed save, verify the error appears, then check
   the row count against the baseline. An unchanged count alone cannot
   distinguish a failed request from a button that never fired.

## Capture a short proof

On builds with recording support, bracket the smallest reproducible flow.

```sh
clivm record start
clivm do bug-repro.yaml
clivm record stop out.mp4 --strip out-strip.png
clivm state sql --db main 'SELECT count(*) FROM items'
```

Adapt the database and query to the app. Preserve the batch exit status and
stop the recording even on failure. Remove temporary rules, restore the
fixture as appropriate and verify normal network behavior.

For a demo video, record at a higher rate, for example
`clivm record start --fps 30`. With FFmpeg the recording streams into the
encoder while it runs, so its length is not limited. A slow capture repeats
the previous frame rather than shortening the video. QEMU guests such as
Windows are recorded from the virtual display, which includes the pointer
and the UAC secure desktop. macOS guests are recorded from a screen stream
in the guest, with the pointer, at up to 60 fps. Without FFmpeg only the
contact strip is written.

`clivm reset`, `clivm down` and the end of a session's time end a running
recording and save it in `~/.clivm/recordings`. The output of `reset` and
`down` names the file (`saved_recording`), and so does the error that commands
for an ended session get. Nothing deletes these files.

Check the video and strip for sensitive data before sharing. Report the
failed step, expected and observed state, SQL consistency and relevant event
cursor. If recording is unavailable, supply the batch results and available
evidence with the video gap clearly marked.
