# Choose the cheapest reliable observation

Use the 95% semantic / 5% visual split as a planning heuristic. Choose the
observation that can actually distinguish success from failure.

## Semantic checks

1. Run `clivm ui --interactive`. Read any blocking modal before the app tree.
   Use `clivm ui --find Save` to narrow a large tree. Drop `--interactive`
   when checking static text such as an error message.
2. In a WebView or Flutter screen, look for exposed DOM or semantics nodes
   alongside native controls. If a label repeats, narrow to its parent with
   `--within` and prefer a stable test ID. Check the reported capability and
   scope before deciding a missing node means a missing control.
3. Use the current epoch and ref for one action. For a known flow use
   `clivm do` with role, name or test_id and an explicit final expectation.
   Reacquire refs after navigation. Use `clivm act back` to leave a detail
   screen when that matches the intended interaction, then verify the list.
4. For persistence, check the saved value through a supported state probe.
   An enabled Save button alone proves nothing about the write.

## Visual checks

Use vision for Canvas or WebGL surfaces with no useful nodes, or to judge
clipping, alignment, color and overlap. On builds offering `clivm screenshot --som`,
use its Set-of-Marks overlay to associate a visible control with a current
node. Recheck the tree after scrolling or rotating. Never reuse a mark as a
persistent selector. For appearance checks, inspect the unmarked guest image
as well because labels can cover the defect.

If capture or semantics are unavailable, report exactly which checks remain
unverified. Keep all capture and input inside the guest.
