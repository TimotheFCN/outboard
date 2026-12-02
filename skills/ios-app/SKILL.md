---
name: ios-app
description: Build a native iOS app (SwiftUI/UIKit, Xcode or SwiftPM) for the simulator on the shared Mac and run, look at and drive it in a Simlock simulator, from a Linux worktree or from a T3 session on the Mac itself. Covers simulator builds through xcslot, leasing a simulator with T3's device tools, installing and launching with simctl, pre-granting iOS permissions so no alert blocks the app, and screenshots and taps. Use when a task changes an iOS app or needs to see or test it run. Expo / React Native apps: ios-expo.
---

# Native iOS apps on the shared Mac

Split of work:
- **Build:** xcodebuild through xcslot in the `heavy` lane, for the simulator, unsigned. In a T3 session on the Mac itself you may also build directly in your worktree.
- **Run:** in a simulator leased from **Simlock** through T3's device tools. Never boot one yourself (`simctl boot`, Simulator.app): Simlock caps the Mac at 2 simulators for memory.
- **Look and drive:** `device_screenshot` and the agent-device CLI that `device_open` returns.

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

## 2. Lease a simulator

1. `device_list`, then `device_open` on the `codebox-macbook` Simlock host. It takes about 75 s; each lease is a fresh clone, **deleted** on `device_close`. Keep one lease for the whole task.
2. Get the real UDID (the open result gives a lease id): run `<agent-device wrapper from the open result> devices --json` and take the device claimed by your session.

Only ever address **your** UDID. All agents share one Unix user and one Simlock token, so nothing stops you from touching another agent's simulator.

If the device tools answer "Agent device access is turned off", say so to the user: it is a T3 setting (Settings → Integrations → Devices: Device hub and Agent device access), effective from the next session.

## 3. Install, grant, launch

Leased simulators live in Simlock's own device set, so every `simctl` call needs `--set "$OUTBOARD_SIM_SET"` (set in outboard jobs); without it you get `Invalid device`. `agent-device install` refuses Mac paths, so install through outboard:

```sh
APP=build/Products/Debug-iphonesimulator/App.app   # in a local session: an absolute path
sim() { outboard run --host --lane gui --wait 2m --sh -- "xcrun simctl --set \"\$OUTBOARD_SIM_SET\" $*"; }
sim install $UDID "'$APP'"
sim privacy $UDID grant location com.example.app     # before launch, one per service the app uses
sim launch --terminate-running-process $UDID com.example.app
```

- **Permission alerts:** grant what the app asks for before it asks (`simctl privacy`: calendar, contacts, location, location-always, photos, photos-add, media-library, microphone, motion, reminders, siri, or `all`). They live inside the simulator, not on the Mac's screen. Camera, notifications and tracking aren't covered: tap their alert with agent-device, or test with the app's own flow. To test the onboarding itself, `privacy … reset all` first.
- These alerts are not macOS dialogs: `outboard prompts` won't list them, and taps on them work.
- Launch arguments and env: `launch … <bundle-id> -flag value`; `--env SIMCTL_CHILD_NAME=value` on the job becomes `NAME` in the app.
- The app's output: `launch --terminate-running-process --stdout=$PWD/shots/app.log --stderr=$PWD/shots/app.log …` (absolute paths), then read the file. Don't use `--console`: it blocks the gui lane until the app exits.

## 4. Look and drive

- `device_screenshot` returns the screen as a PNG.
- agent-device (the wrapper `device_open` returned): `snapshot -i` lists controls with refs, `press <ref>` or `press x y` taps, `fill <ref> text` types. `snapshot -i` can miss controls in debug builds; tap by coordinates from a screenshot then.
- After a rebuild: install again (step 3) and relaunch. The lease, its grants and the app's data survive; `simctl uninstall` first for a clean install.
- Done: `device_close` (deletes the clone).

## Pitfalls

- `git worktree add` doesn't copy ignored files (`.xcconfig`, secrets). Copy what the build needs, and list it under `include` in `.outboard.json` so outboard syncs it.
- One job per worktree at a time: `--wait` queues behind the holder; without it you get `workspace_busy` (exit 75).
- Don't pass `-derivedDataPath` to xcslot builds: xcslot owns DerivedData.
