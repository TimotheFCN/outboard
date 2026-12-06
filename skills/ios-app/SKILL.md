---
name: ios-app
description: Build a native iOS app (SwiftUI/UIKit, Xcode or SwiftPM) for the simulator on the shared Mac and run, look at and drive it in a Simlock simulator, from a Linux worktree or from a T3 session on the Mac itself. Covers simulator builds through xcslot, leasing a simulator with T3's device tools, installing and launching with simctl, pre-granting iOS permissions (camera and notifications included) so no alert blocks the app, and screenshots and taps. Use when a task changes an iOS app or needs to see or test it run. Expo / React Native apps: ios-expo.
---

# Native iOS apps on the shared Mac

Split of work:
- **Build:** xcodebuild through xcslot in the `heavy` lane, for the simulator, unsigned. In a T3 session on the Mac itself you may also build directly in your worktree.
- **Run:** in a simulator leased from **Simlock** through T3's device tools. Never boot one yourself (`simctl boot`, Simulator.app): Simlock caps the Mac at 2 simulators for memory.
- **Install, grant, look and drive:** the agent-device wrapper that `device_open` returns, and `device_screenshot`.

Read `mac-build` first for lanes, `wait` and the exit codes. No Apple ID is signed in on the Mac: real devices, TestFlight and signed builds are out of scope.

## 1. Build for the simulator

```sh
outboard --json run --lane heavy --wait 30m -- \
  xcslot xcodebuild --products-to build/Products -scheme App \
  -destination 'generic/platform=iOS Simulator' ARCHS=arm64 CODE_SIGNING_ALLOWED=NO build
# the app: build/Products/Debug-iphonesimulator/App.app in this worktree's copy on the Mac
```

- `ARCHS=arm64` halves compile time (the generic destination builds x86_64 too). `CODE_SIGNING_ALLOWED=NO`: the simulator needs no signature. Unsigned builds miss their entitlements, so keychain-sharing and app-group features log errors at runtime.
- In a T3 session on the Mac, building in your worktree works too: the same flags plus `-derivedDataPath build`, and the app is at `$PWD/build/Build/Products/Debug-iphonesimulator/App.app`.
- From Linux, the app stays on the Mac: install it from its Mac path (step 3), don't pull it.
- A test app needn't be an Xcode project: `xcrun -sdk iphonesimulator swiftc -parse-as-library -target arm64-apple-ios17.0-simulator main.swift -o App.app/App`, plus an Info.plist and `codesign -s - App.app`, builds a SwiftUI app in 4 s.

## 2. Lease a simulator

`device_list`, then `device_open` on the `codebox-macbook` Simlock host (kind `simlock`). It takes about 75 s; each lease is a fresh clone with no apps, **deleted** on `device_close`. Keep one lease for the whole task. In a session on the Mac, `device_list` also shows a "This machine" host: don't use it, its simulators bypass Simlock's cap.

`device_open` returns an agent-device wrapper bound to your lease (`AD` below): it needs no `--udid` or `--session`, and the user watches the device in T3's Device panel. Use it for every install, permission, launch, tap and screenshot.

If the device tools answer "Agent device access is turned off", tell the user: it is a T3 setting (Settings → Integrations → Devices), effective from the next session.

## 3. Install, grant, launch

**In a T3 session on the Mac** (run from your project folder; tested 2026-12-02):

```sh
$AD install com.example.app "$PWD/build/Build/Products/Debug-iphonesimulator/App.app"
$AD settings permission grant camera --app com.example.app   # before launch, one per permission
$AD open com.example.app                                     # --relaunch after a reinstall
```

**From Linux**, the app is on the Mac and the wrapper refuses Mac paths. Install through outboard; leased simulators live in Simlock's own device set, so `simctl` needs `--set "$OUTBOARD_SIM_SET"` (set in outboard jobs), or it fails with `Invalid device`. Get the UDID with `$AD devices --json` (the device `claimedBy` your session) and only ever address that one:

```sh
outboard run --host --lane gui --wait 2m --sh -- "xcrun simctl --set \"\$OUTBOARD_SIM_SET\" install $UDID '<path on the Mac>/App.app'"
$AD settings permission grant camera --app com.example.app
$AD open com.example.app
```

- **Permission alerts:** grant what the app asks for before it asks: `settings permission grant <camera|microphone|photos|contacts|contacts-limited|notifications|calendar|location|location-always|media-library|motion|reminders|siri|all> --app <bundle id>`. To test the onboarding itself, `settings permission reset all` first, then `$AD alert accept` or tap the alert. These alerts live inside the simulator, not on the Mac's screen: `outboard prompts` won't list them, and taps on them work.
- Other state: `settings location set <lat> <lon>`, `settings appearance dark`, `settings clear-app-state`, `settings reset-keychain clear`.
- The app's output: `simctl launch --terminate-running-process --stdout=<abs path> --stderr=<abs path> <udid> <bundle id>` in an outboard job, then read the file. Don't use `--console`: it blocks until the app exits.

## 4. Look and drive

- `device_screenshot` returns the screen as a PNG.
- `$AD snapshot -i` lists controls with refs; `press <ref> --settle` taps and reports what changed; `fill <ref> "text"` types. `snapshot -i` can miss controls in debug builds; tap by coordinates from a screenshot then.
- After a rebuild: install again and `open --relaunch`. The lease, its grants and the app's data survive.
- Done: `device_close` with `shutdown: true` (returns the clone to the pool, wiped).
- **A long session drives the device through a subagent.** Every step re-reads your whole context, and the screenshots stay in it: from a 250k-token session, 19 steps read 4.6M cached tokens. Past about 100k tokens, give a fresh subagent a complete brief (the steps, what passes, the `hostId` and device `id` of your lease for its own `device_open`) and ask for a verdict and 2 or 3 screenshot paths back.

## Pitfalls

- `git worktree add` doesn't copy ignored files (`.xcconfig`, secrets). Copy what the build needs, and list it under `include` in `.outboard.json` so outboard syncs it.
- One job per worktree at a time: `--wait` queues behind the holder; without it you get `workspace_busy` (exit 75).
- Don't pass `-derivedDataPath` to xcslot builds: xcslot owns DerivedData.
