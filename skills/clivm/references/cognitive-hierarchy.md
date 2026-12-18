# Choose the cheapest reliable observation

Start with the native semantic UI tree on all five platforms. Use a guest
screenshot when the result depends on what was drawn or a node is missing.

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

Run `clivm screenshot screen.png` for custom Canvas, WebGL, 2D/3D game or Skia
surfaces with no accessibility nodes. Custom security keyboards and legacy
DirectUI controls may also suppress the tree. Inspect the unmarked image for
clipping, overflow, occlusion, broken images or dark-mode color and contrast
issues even when the tree reports `visible=true`.

If an icon-only button has bounds but lacks `accessibilityLabel`,
`contentDescription` or `testID`, run `clivm screenshot screen.png --som`.
Match a numbered box to the current ref using the command output, for example
`[1] → @e1`. Marks require exposed nodes. Recheck the tree after scrolling or
rotating and never reuse a mark as a persistent selector.

If capture or semantics are unavailable, report exactly which checks remain
unverified. Keep all capture and input inside the guest.
