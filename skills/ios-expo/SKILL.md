---
name: ios-expo
description: Develop an Expo / React Native app from Linux against an iOS simulator on the shared Mac with outboard. Covers native dev-client builds through xcslot, caching them by native fingerprint, running Metro on Linux through an SSH reverse tunnel, and launching the app. Use for Expo apps with a dev client (CNG, `expo prebuild`).
---

# Expo on the shared Mac

Split of work:
- **Linux:** your worktree, `pnpm install`, Metro (`expo start`), and the native fingerprint.
- **Mac, via outboard:** native dev-client builds (heavy lane, through xcslot) and the simulator.

Rebuild natively only when the native fingerprint changes; JS changes go through Metro and live reload.

Read `mac-build` first for lanes, `wait`, and the exit codes.

## 1. Cache key (on Linux)

```sh
FP=$(pnpm --filter <mobile-pkg> exec fingerprint fingerprint:generate --platform ios | jq -r .hash)
KEY="$FP-xcode27.2-Debug-arm64-sim"   # fingerprint + Xcode version + configuration + simulator arch
```

Use the repository's own `@expo/fingerprint`, so the hash matches what the build saw. Bump the Xcode part when the pinned Xcode changes.

## 2. Look in the cache before building

```sh
CACHE=$(outboard --json sync | jq -r .repo_cache)    # per-repository dir on the Mac, shared by all worktrees
outboard run --wait 2m -- test -d "$CACHE/expo-dev-client/$KEY"   # exit 0 = hit, skip the build
```

## 3. Build the dev client (only on a cache miss)

xcslot mirrors only tracked, unignored files into its slot, so `node_modules` and `ios/` are produced *in the slot* by prepare steps. Put an `.xcslot.json` at the repo root, for example:

```json
{
  "prepare": [
    { "name": "install", "run": ["pnpm", "install", "--frozen-lockfile"],
      "inputs": ["package.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", "patches/**", "apps/*/package.json", "packages/*/package.json"],
      "outputs": [] },
    { "name": "prebuild", "run": ["pnpm", "--filter", "<mobile-pkg>", "exec", "expo", "prebuild", "--platform", "ios"],
      "inputs": ["pnpm-lock.yaml", "patches/**", "apps/mobile/package.json", "apps/mobile/app.config.ts", "apps/mobile/plugins/**", "apps/mobile/modules/**", "apps/mobile/targets/**"],
      "outputs": ["ios"] }
  ]
}
```

**`outputs` gotcha (xcslot 0.1.8):** outputs are matched against directory *base names*, found by walking down from the repo root. The walk skips dot-folders and `node_modules`.
- Write `"ios"`, never `"apps/mobile/ios"`, and never list `"node_modules"`. Use `[]`, and the step then skips whenever its inputs are unchanged.
- A wrong output makes every build re-run the steps and recompile everything: about 2 min instead of about 15 s.
- Steps run from the repo root, and once one step runs, every later step runs too.

```sh
outboard run --lane heavy --wait 45m -- xcslot xcodebuild --products-to build/dev-client \
  -workspace apps/mobile/ios/<Name>.xcworkspace -scheme <Name> -configuration Debug \
  -destination 'generic/platform=iOS Simulator' ARCHS=arm64 CODE_SIGNING_ALLOWED=NO build
outboard run --wait 5m --sh -- 'mkdir -p "$OUTBOARD_REPO_CACHE/expo-dev-client/'"$KEY"'" && cp -c -R build/dev-client/Debug-iphonesimulator/*.app "$OUTBOARD_REPO_CACHE/expo-dev-client/'"$KEY"'/"'
```

Measured on a real app (Dring):

| Build | Time |
| --- | --- |
| Cold | about 3 min |
| Warm rebuild | 14 s |
| Fresh worktree, warm | 11 s |
| After a prebuild input changed | about 2.5 min |

Unsigned builds miss their entitlements, so keychain and app-group features log errors at runtime.

## 4. Metro on Linux, reachable from the Mac

Each worktree gets its own port (8081, 8082, …):

```sh
PORT=8081
pnpm --filter <mobile-pkg> exec expo start --dev-client --port $PORT &        # without CI=1
outboard --json forward $PORT > /tmp/forward-$PORT.jsonl &                      # Mac localhost:$PORT -> this Metro
outboard run --host --wait 1m -- curl -s http://localhost:$PORT/status          # packager-status:running
```

`outboard forward` reconnects by itself and writes one JSON event per line (`up`, `down`, `retry`). It exits with `mac_unreachable` (69) if the Mac is offline at start, and with a clear error if another worktree already holds the port.

After a `down` → `up`, relaunch the app (step 5): the dev client does **not** reconnect to Metro on its own.

## 5. Install and launch in a simulator

Simulators belong to **Simlock**, reached through T3's device tools. Never boot one yourself with `simctl boot` or Simulator.app: Simlock caps the Mac at 2 simulators for memory.

1. `device_open` on the `codebox-macbook` Simlock host gives you a lease. It takes about 75 s and reuses nothing: each lease is a fresh clone, and it is **deleted** when you `device_close`.
2. Get the real UDID; the open result only gives a lease id. Run `<agent-device wrapper from the open result> devices --json` and take the device claimed by your session.
3. Install the `.app` straight from its Mac path. `agent-device install` refuses Mac paths (it wants an upload from Linux), so go through outboard. Leased simulators live in Simlock's own device set, so `--set` is required; without it you get `Invalid device`:

```sh
APP="$CACHE/expo-dev-client/$KEY/<Name>.app"
outboard run --host --lane gui --wait 5m --sh -- "xcrun simctl --set \"\$OUTBOARD_SIM_SET\" install $UDID '$APP'"
outboard run --host --lane gui --wait 2m --sh -- "xcrun simctl --set \"\$OUTBOARD_SIM_SET\" launch --terminate-running-process $UDID <bundle-id> --initialUrl http://localhost:$PORT"
```

4. Look and interact with `device_screenshot` and agent-device (`snapshot -i`, `press x y`). `snapshot -i` can miss controls in debug builds; tap by coordinates from a screenshot then.

Only ever address **your** UDID. All agents share one Unix user and one Simlock token, so nothing technically stops you from touching another agent's simulator.

Use `launch … --initialUrl`, not `simctl openurl <scheme>://expo-development-client/?url=…`. The URL route stops on an iOS "Open in …?" prompt that simctl cannot answer.

## Pitfalls

- `git worktree add` does not copy ignored files (`.env`, `.xcconfig`). Copy what the build needs, and list it under `include` in `.outboard.json` so outboard syncs it.
- `expo start` may rewrite a tracked `expo-env.d.ts`. That is harmless, but it leaves your worktree dirty.
- One job per worktree at a time. `outboard run --wait …` queues behind the holder; without `--wait` you get `workspace_busy` (exit 75).
