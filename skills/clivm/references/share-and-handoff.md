# Turn a human walkthrough into a regression

1. Confirm sharing is authorized and use a disposable guest with test data.
   Use `clivm share --mode interactive --ttl 15m` for a hands-on walkthrough.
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
