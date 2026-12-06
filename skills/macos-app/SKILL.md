---
name: macos-app
description: Build, launch, visually check and drive a native macOS app (SwiftUI/AppKit with Xcode or SwiftPM, or GPUI/Rust with Cargo) on the shared Mac, from a Linux worktree or from a T3 session on the Mac itself. Covers builds in the heavy lane, launching the app in the gui lane with Outboard's permissions (no permission dialogs, none lost on rebuild), window screenshots checked for blank captures, UI driving with agent-device (menu bar extras included), permission dialogs (`outboard prompts`) and signing a build for a human (`outboard mac sign`). Use when a task changes a macOS app or needs to see or test it run.
---

# Native macOS apps on the shared Mac

Split of work:
- **Build:** Xcode/SwiftPM through xcslot, or Cargo, in the `heavy` lane. In a T3 session on the Mac itself you may also build directly in your worktree.
- **Run, look, drive: the `gui` lane only.** Launch the app, wait for its window, capture it, drive it with agent-device. Jobs there run as Outboard.app, which holds Screen Recording, Accessibility and Local Network, and the app inherits them.
- **Look at the screenshot** (pull it to Linux, or read it in place on the Mac).

Read `mac-build` first for lanes, `wait` and the exit codes.

## 1. Build (heavy lane)

### Xcode or SwiftPM (SwiftUI, AppKit)

```sh
outboard --json run --lane heavy --wait 30m -- \
  xcslot xcodebuild --products-to build/Products -scheme App -destination 'platform=macOS' build
# the app: build/Products/Debug/App.app in this worktree's copy on the Mac
```

- No Apple ID is signed in on the Mac. If the project asks for a team, build ad-hoc: add `CODE_SIGN_IDENTITY=- CODE_SIGN_STYLE=Manual DEVELOPMENT_TEAM=`. The gui lane doesn't care about the signature (section 2), and section 5 makes a build a human can keep.
- In a T3 session on the Mac, building in your worktree works too (`xcodebuild … -derivedDataPath build`). Then pass the app's absolute path to the gui-lane job with `--host`.

### Cargo (GPUI and other Rust desktop apps)

```sh
outboard --json run --lane heavy --wait 30m --sh -- \
  'CARGO_TARGET_DIR=$OUTBOARD_REPO_CACHE/cargo-target xcslot run -- cargo build'
# the binary: $OUTBOARD_REPO_CACHE/cargo-target/debug/<bin> (on the Mac)
```

Two pieces, both needed for warm builds from a fresh worktree:
- **xcslot holds the sources.** A new Linux worktree gives every file a new mtime. Cargo then recompiles every workspace crate, even if the content is unchanged. xcslot mirrors your copy into a fixed-path slot and only rewrites files whose content changed, so mtimes survive.
- **`$OUTBOARD_REPO_CACHE/cargo-target` holds the build.** It is one directory per repository, shared by all worktrees from all Linux hosts, at a path you know in the next job. Cargo locks it, and the heavy lane runs one build at a time.

Measured on [Zedis](https://github.com/vicanso/zedis) (GPUI + gpui-component, about 1150 crates), debug build, wall times from codebox-01 including sync and queueing:

| Build | Shared target only | Through xcslot |
| --- | --- | --- |
| Cold | 73.5 s | 70.8 s |
| No change | 6.6 s | 7.0 s |
| **Fresh worktree** | **37.8–39.8 s** (all workspace crates recompile) | **7.2–8.0 s** |
| One-line edit in a UI crate | 6.6 s | 6.6 s |

The phase 1 target is a warm fresh-worktree rebuild under 20 s: met only through xcslot. In that benchmark every build also recompiled the app crate (5 s), because Zedis's build script embeds git info and re-runs when the copy's git `HEAD` changes. Back then every sync wrote a new snapshot commit. Snapshots are now deterministic, so a sync that changes nothing leaves `HEAD` alone. A later run of the command above from two fresh worktrees took **1.5–1.9 s** wall (cargo 0.27 s).

- `rust-toolchain.toml` is honoured. Jobs get rustup's `cargo`, which installs a pinned toolchain on first use (about 20 s).
- `xcslot run --products-to` doesn't collect Cargo outputs. Use the target directory above.
- A debug target for an app this size is about 8 GB. Build release only when you measure performance: it is a separate, cold build of everything.

## 2. Launch and capture (gui lane)

`app-shot.sh`, next to this file, launches the app, waits for its first window, captures that window with `screencapture -l`, and checks the capture isn't blank. It retries for up to 5 s, then quits the app. It uses only macOS built-ins, and outboard doesn't ship it; you pass it as a script:

```sh
# Xcode build from section 1 (a path in your copy)
outboard --json run --lane gui --wait 3m --env APP=build/Products/Debug/App.app --env OUT=shots/app.png --sh -- \
  "$(cat <this skill>/app-shot.sh)" | jq -r .log_tail | grep '^{"pid"'
# Cargo build
outboard --json run --lane gui --wait 3m --env OUT=shots/app.png --sh -- \
  "APP=\$OUTBOARD_REPO_CACHE/cargo-target/debug/<bin>; $(cat <this skill>/app-shot.sh)" | jq -r .log_tail | grep '^{"pid"'
# T3 session on the Mac, app built in your worktree: absolute paths, --host
outboard --json run --lane gui --host --wait 3m --env APP=$PWD/build/Build/Products/Debug/App.app --env OUT=$PWD/shots/app.png --sh -- "$(cat <this skill>/app-shot.sh)"

outboard pull shots/app.png ./shots/   # from Linux
```

It prints `{pid, window, title, bounds, screenshot, launch_s}`.
- `APP` is an executable or a `.app` bundle. Both are started by their executable, so the app runs with **Outboard's permissions**: Screen Recording, Accessibility (event taps, CGEvents) and Local Network (devices on the LAN). That means no permission dialog and no re-grant after a rebuild. Sandboxed bundles can't run that way and go through LaunchServices (`open -n`), as does `LAUNCH=open`. The app then has its own identity and its own permissions, which is how to test its permission onboarding (a human answers those dialogs).
- Env: `ARGS` (word-split), `OUT` (default `shots/app.png`, relative to your copy), `TIMEOUT` (window wait, default 30 s), `SETTLE` (default 1 s after the window appears), `KEEP=1` (leave the app running).
- **Menu bar apps and agents** (`LSUIElement`, no window at launch): `WINDOW=0`. The script waits `SETTLE`, checks the app is still running, prints `{pid, launch_s, running}`, and leaves it running for section 3. Quit it when done (`pkill -f <App>.app/Contents/MacOS/<App>`, in a gui job).
- The app's stdout and stderr land in `shots/app.log`: pull it when the window doesn't show.
- It exits 1 if the app exits early, shows no window before `TIMEOUT`, or every capture is blank.

Measured with Zedis from codebox-01: window after 3.7 s (debug build), 6.6 s for the whole job, 1200×751 capture at 1×.

**Look at the screenshot.** A non-blank capture proves the app rendered, not that it rendered the right thing. Read the PNG and compare it with what the change should show.

To drive the UI (open a view, load fixtures), prefer the app's own flags or env (`ARGS=`, `--env`) over synthetic clicks. Clicks and keystrokes need Accessibility, which setup asks for on behalf of Outboard.app; `outboard doctor` shows whether it is on. Post CGEvents rather than scripting System Events: Apple Events to an app need their own approval, which can't be given in advance.

## 3. Drive the UI (gui lane, agent-device)

agent-device drives macOS apps, menu bar extras included. Run each call as a gui-lane job, so it acts as Outboard (already allowed) and never as your own session.

A long click-and-look loop is cheaper in a fresh subagent: each step re-reads your whole context, screenshots included. Past about 100k tokens, brief one with the steps and what passes, and ask for a verdict and 2 or 3 screenshot paths back.

```sh
gui() { outboard run --lane gui --host --wait 2m -- "$@"; }
gui agent-device open <bundle id> --platform macos --surface menubar   # or --surface app
gui agent-device snapshot -i                                            # @refs
gui agent-device press @e3 --settle
gui agent-device close
```

The session persists between jobs. Use the bundle id: the display name may not resolve. A menu bar extra: `open <bundle id> --surface menubar`, then `snapshot -i` lists its status item (`[menubaritem]`), and `press` on it opens its menu or panel, which the next snapshot shows. Capture it with `screencapture -x -R x,y,w,h <png>` in the same gui job. `DEVICE_IN_USE` naming another workspace's session is a leftover; close it only if that agent is gone. Leave the app running (`KEEP=1` with `app-shot.sh`) when you drive it after the capture.

## 4. Permission and password dialogs

A dialog on screen ("“X” would like to access…", a password, "downloaded from the Internet") can't be clicked by you, by agent-device, or by a human over Screen Sharing: macOS ignores synthetic input there. Don't try. Instead:

```sh
outboard prompts            # each dialog: its text, and the System Settings switch that settles it
outboard prompts --dismiss  # close them, unanswered
```

Tell the human which switch to flip. They can do it remotely: System Settings accepts remote clicks. A dialog naming "t3" means a T3 session on the Mac touched something directly; move that work into the gui lane. A dialog naming your app means it was opened through LaunchServices (or is sandboxed) and asked for its own permission.

## 5. A build for a human to try (on the Mac)

Xcode without an Apple ID signs ad-hoc, and macOS then forgets the app's permissions at every rebuild. Before handing a build over:

```sh
outboard mac sign build/Release/App.app      # in a T3 session on the Mac
"$HOME/.local/bin/outboard" mac sign build/Products/Release/App.app   # inside a job
```

It re-signs with a stable local identity and keeps entitlements and hardened runtime. With embedded frameworks under hardened runtime it adds `disable-library-validation`: dev builds only. Builds signed with a real Apple Development certificate don't need it.

## Pitfalls

- **Black or blank captures.** The usual causes:
  - capturing before the first frame: `app-shot.sh` waits and retries;
  - Outboard.app's Screen Recording switched off (doctor's `permissions` check);
  - no rendering display: the lid is closed without the virtual display.
  
  `outboard doctor` checks both host causes with a real capture; tell the human what it reports.
- **A dialog over your capture:** `outboard prompts`.
- **One GUI job at a time.** Only the `gui` lane may show windows; it is shared with Safari checks and simulator installs. Don't launch apps from `heavy` or `light`, and quit what you launch (`app-shot.sh` does unless `KEEP=1`).
- Apps keep state in the agent account's home (`~/Library/Application Support/<app>`), shared by every agent and every run. Reset it explicitly if your check needs a first-run state.
- The window may come up inactive (greyed traffic lights): apps launched from a background job aren't brought to the front. `screencapture -l` captures it anyway.
- A debug GPUI binary is large. Linker warnings such as `__eh_frame section too large` are harmless.
- A build script that watches git (vergen, `rerun-if-changed=.git/HEAD`) recompiles its crate whenever the synced content changes: outboard records each distinct sync as a commit in the copy.
- Peekaboo isn't installed: it was evaluated and not adopted (docs/phase0.md).
