<img src="assets/icon.svg" width="64" height="64" alt="">

# Outboard

Turn one spare Mac into a shared build and test host for AI coding agents that live on Linux.

`outboard` is a thin layer. It handles the transport, a per-worktree copy on the Mac, work lanes, the job lifecycle, and fetching results back. Queueing is delegated to [pueue](https://github.com/Nukesor/pueue), auth to plain SSH, and the real work to the Apple tools themselves, which agents call directly. When an upstream tool gains a feature, outboard needs no change.

Background: [project brief](outboard-project-brief.md) · [technical brief](outboard-technical-brief.md) · [architecture & decisions](docs/architecture.md) · [Phase 0 log](docs/phase0.md)

## Status

Phases 0–2 are done, and the four skills are written and dogfooded from a Linux host (Phase 3). Results, measured from codebox-01:

| Workflow | Warm rebuild from a fresh worktree |
| --- | --- |
| IceCubesApp (iOS) | 10.4 s |
| CountriesSwiftUI (iOS) | 2.5 s |
| Expo dev client (Dring) | 11 s |
| Zedis (GPUI, Rust) | 1.9 s |

| Check | Time |
| --- | --- |
| Real Safari in the gui lane: one page + screenshot | 1.4–2.5 s |
| Playwright WebKit on the Mac | 2.4–3.5 s |
| Launch and capture a GPUI app | 6.4 s |
| Cold reboot, lid closed, to a green `doctor` | 59–69 s |

Simulators belong to Simlock, reached through T3's Simlock device host. Everything runs under one signed agent app, `Outboard.app`, which holds macOS's permissions: Screen Recording, Accessibility and Local Network. A human switches them on once, at setup (`outboard setup --permissions`), and upgrades and releases keep them ([macOS permissions](docs/architecture.md#macos-permissions-and-prompts)). Apps launched in the gui lane inherit them, which is also how agents in a T3 session on the Mac itself test native apps without permission dialogs ([working on the Mac itself](docs/architecture.md#working-on-the-mac-itself)). See [docs/phase0.md](docs/phase0.md).

## Usage (from a Linux worktree)

```sh
outboard --json run --lane heavy -- xcodebuild -scheme App build   # sync + queue, returns a job
outboard --json wait j2611291732598a49a4 --timeout 10m            # 0 ok · 1 failed · 3 still running
outboard logs j2611291732598a49a4 --tail 200
outboard pull build/App.app ./out                                 # artifacts only on request
outboard pull --patch                                             # 3-way merge Mac-generated sources
outboard status
outboard forward 8081                                             # Mac localhost:8081 -> Metro here, auto-reconnect
outboard doctor                                                   # read-only health check
outboard prompts [--dismiss]                                      # dialogs on the Mac's screen, and the switch that settles each
outboard mac sign build/Release/App.app                           # on the Mac: stable signature, so an app's permissions survive rebuilds
outboard setup                                                    # idempotent host setup (on a new Mac)
outboard prune --dry-run                                          # what would be evicted
outboard upgrade mise --manifest manifests/versions.json          # one pinned tool: upgrade, smoke-test, pin (or roll back)
```

Lanes: `heavy` (1), `light` (4), `gui` (1). Exit codes: `69` means the Mac is unreachable (don't retry) and `75` means the worktree is busy. Agent-facing guides: [mac-build](skills/mac-build/SKILL.md), [ios-expo](skills/ios-expo/SKILL.md), [ios-app](skills/ios-app/SKILL.md), [macos-app](skills/macos-app/SKILL.md), [webkit-safari](skills/webkit-safari/SKILL.md).

Configuration: `~/.config/outboard/config.json` → `{"host": "codebox-macbook"}` (first-time setup of a Linux T3 Code environment: [docs/t3-code.md](docs/t3-code.md)). Per repo, `.outboard.json` → `{"xcode": "26.1", "include": [".env.ios"], "exclude": ["big-assets/"], "lane": "heavy"}`.

## Development

```sh
make test     # unit tests (run anywhere)
make e2e      # real Mac side on this Mac, isolated OUTBOARD_HOME + its own pueued
make dist     # linux-amd64, linux-arm64 (+ bundled outboard-darwin-arm64), darwin-arm64
```
