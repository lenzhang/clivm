# Turn a human walkthrough into a regression

1. Confirm sharing is authorized and use a disposable guest with test data.
   Use `clivm share --mode interactive --ttl 15m` for a hands-on walkthrough.
   The link opens on this computer only. If the viewer uses a phone or another
   computer on the same trusted network, add `--lan`: it works in a running
   session, needs no restart of clivmd, and the port closes with
   `clivm share --stop`. A new `clivm share` replaces the link of the session.
   Use `--relay URL` for viewers on other networks. Ask the user before you open
   a share to a network. The LAN link is plain HTTP.
   Keep the entire link private. Anyone with the interactive link can download
   recorded inputs, including typed text. Avoid passwords and personal data.
2. The viewer chooses **Take Over**. During `HUMAN_CONTROL -> RESYNC_UI`,
   pause all agent writes. On release, timeout or disconnect, wait for
   `AGENT_CONTROL`, check the epoch and refresh `clivm ui --interactive`.
   Resolve any unexpected modal or partial transaction before continuing.
3. While the lease is live, use **Export Repro (clivm do)** in the toolbar to
   download `bug-repro.yaml`. On CLI builds with the export flag, the equivalent
   is `clivm share --export-repro bug-repro.yaml`. Revoke access with
   `clivm share --stop` after export. In-memory steps expire with the share.
4. Review recorded actions and replace sensitive values with test data.
   Replace coordinate taps with stable selectors where possible. Verify
   swipe direction and endpoints against the original screen dimensions.
   Add a business check after the triggering step, for example this item
   inside the existing `steps` list.

   ```yaml
   - expect:
       kind: visible
       expr: Saved
       timeout_ms: 3000
   ```

5. Restore the starting fixture in an isolated session and run
   `clivm do bug-repro.yaml`. Check the failing assertion on the affected
   build and the passing assertion after the fix. Save only the reviewed
   batch and approved evidence. Replaying clicks alone cannot establish a fix.

## When a share feels slow

Insert `/stats` before the `?` of the share link and open it. Times are P50 and
P95 in milliseconds.

- `source` is `live` when the guest pushes its screen. `polling` means one
  capture command per picture: iOS and macOS guests, or a live channel that
  failed. The clivmd log gives the reason for a failure.
- `queue` and `inject` are the input side, `capture` and `encode` the picture
  side, `round_trip` the network and the browser. `visible` is the time from a
  press to the first picture drawn after it.
- `hardware_pictures` stays 0 when clivmd compresses on the CPU. On a Mac run
  `clivm setup` from a checkout to build the encoder. `clivm doctor` shows
  `share encoding hardware` when it is found.
- `video_pictures` stays 0 in a browser without WebCodecs. Browsers allow it
  only on HTTPS and `localhost` pages, so a plain `http://` LAN link gets JPEG,
  which needs several times the bandwidth. Use an HTTPS relay on slow links.
- A guest that draws well gives close to 60 pictures per second while something
  moves. If Windows or OpenHarmony stays below 40, or takes minutes to start,
  run `clivm doctor` in the terminal that started clivmd. `priority low` means that macOS limits that
  terminal and everything started from it. Ask the user before you run
  `clivm setup --interactive-daemon`, which has launchd start clivmd instead:
  macOS may ask again for access to external disks and the local network.
- Windows needs a template from the current `clivm template prepare` for 60
  pictures per second. Older ones reach 20 to 45.
- A still screen and a page in the background send nothing but heartbeats, so a
  low picture count there is normal.
