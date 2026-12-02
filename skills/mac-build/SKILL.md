---
name: mac-build
description: Run Apple-toolchain work (xcodebuild, swift, xcrun, codesign-free macOS builds) on the shared Mac with outboard, from a Linux worktree or from a T3 session on the Mac itself (local mode). Use when a task needs macOS or Xcode and you are on Linux, or when a session on the Mac needs the screen, UI driving or the LAN.
---

# Building on the shared Mac with outboard

`outboard` moves your worktree to the Mac and runs commands there in queued
lanes. It does **not** wrap Apple tools: you call `xcodebuild`, `swift`,
`xcrun` yourself, exactly as on a Mac. Always pass `--json` and branch on
`state` / `error.code`, not on prose.

## Pick a lane

| lane | capacity | use for |
| --- | --- | --- |
| `heavy` | 1 | xcodebuild builds/tests, cargo builds of GPUI apps |
| `light` | 4 | quick commands: `xcrun simctl list`, `swift --version`, file checks |
| `gui` | 1 | anything that needs the screen: Safari, screenshots, launching desktop apps |

## Run and wait

Put `xcslot` in front of Xcode and SwiftPM builds. It keeps warm build slots per
repository, so a worktree's first build is incremental, and it maps output paths
back to your files.

```sh
# sync this worktree and queue a build; returns immediately with a job id
outboard --json run --lane heavy -- xcslot xcodebuild --products-to build/Products -scheme App -destination 'generic/platform=iOS Simulator' build
outboard --json run --lane heavy -- xcslot run -- swift build

# short jobs: wait inline (prints log tail, exits with the job's result)
outboard --json run --lane light --wait 2m -- swift --version

outboard --json wait <job> --timeout 10m   # exit 0 ok, 1 failed, 3 still running -> wait again
outboard logs <job> --tail 200             # or --full
outboard cancel <job>
```

- Builds survive your disconnects and tool timeouts. Don't resubmit a job
  just because your command timed out: `wait` on the id you already have.
- `--sh -- 'cmd1 && cmd2'` runs one bash script (bash 5 on the Mac). `--cwd sub/dir` sets the
  working directory relative to the worktree root.
- Build for one architecture: `-destination 'generic/platform=iOS Simulator'`
  compiles arm64 *and* x86_64; add `ARCHS=arm64` (or target a concrete
  simulator) to roughly halve compile time. Simulator builds need no signing:
  add `CODE_SIGNING_ALLOWED=NO`.
- `--wait` prints only the log tail; use `outboard logs <job> --full` for
  everything (xcslot's `synced N files` line is near the top).
- Don't pass `-derivedDataPath` yourself; xcslot owns DerivedData. Use
  `--products-to build/Products` to keep built apps (with dSYMs) in your copy,
  then `outboard pull build/Products/...` only if Linux needs them.
- xcslot exit codes start at 100. `slots_busy` (110) and `sync_failed` (114) are
  safe to retry. `xcodebuild` failures keep their own code (65).
- Xcode version: set `"xcode": "26.1"` in `.outboard.json` (or pass
  `--xcode 26.1`). outboard sets `DEVELOPER_DIR`; don't call `xcode-select`.
- Secrets: `--secret-env NAME` forwards `$NAME` without persisting it.
  Never put secrets in `--env` or in the command line.
- Host-level commands that don't need your files: `--host`.
- Simulators: lease one through T3's Simlock host (`device_open`), never `simctl boot`. Installing a Mac-built `.app` into it: see `ios-expo`, step 5 (`simctl --set "$OUTBOARD_SIM_SET"`).

## Errors to handle

| `error.code` / exit | meaning | do |
| --- | --- | --- |
| `mac_unreachable` / 69 | Mac offline or asleep | **stop**; tell the human; do not retry |
| `workspace_busy` / 75 | another job of this worktree holds the lock | `outboard wait <details.holder.job_id>`, then retry |
| `xcode_not_installed` | pinned Xcode missing | tell the human (Xcode installs need their Apple ID) |
| `queue_unavailable` | pueued down | tell the human to run `outboard doctor` |
| a GUI job hangs or captures a dialog | a permission or password dialog is on screen | `outboard prompts` names the System Settings switch for the human; never try to click it |

## Getting results back

- Build outputs stay on the Mac. Fetch them only when you really need them:
  `outboard pull path/in/worktree [dest]`, or an absolute path under the Mac home.
- Source files generated on the Mac (xcodegen, pod install, swiftgen) come back as a
  three-way-merged patch: `outboard pull --patch --check` to preview, then
  `outboard pull --patch`. Pass `--from DIR` if the build ran in a slot.
  On `patch_conflict`, nothing was written: resolve on Linux, re-sync, and regenerate.
- Run Swift formatting/linting on Linux, not on the Mac.
