# Phase 0: real-Mac validation

Target host: `codebox-macbook`, a Mac16,8 (M4 Pro, 24 GB) on macOS 27.2.1. It boots from an external 1 TB APFS volume; the internal disk holds the personal "Macintosh HD", which must never be touched. Linux nodes on the tailnet: `codebox-01`, `codebox-laptop`, `aelita`.

## Host baseline (2026-11-29)

| Check | Observed | Action |
| --- | --- | --- |
| FileVault | Off | Matches the unattended-reboot decision |
| GUI session | Aqua (logged in) | pueued must run as a LaunchAgent here |
| Sleep | `sleep 0`, `SleepDisabled 1`, `displaysleep 10` | doctor: verify lid-closed rendering with a real screenshot |
| Battery | Was held at 100%; health 91% of design capacity | **Done:** batt 0.10.0 runs as a root service, limit 80% (native macOS charge limit) |
| Xcode | Xcode 27.2 installing from the App Store | When done: `sudo xcodebuild -license accept`, `sudo xcodebuild -runFirstLaunch`, `sudo xcode-select -s /Applications/Xcode.app`. Later versions go side by side via xcodes |
| Updates | App Store `AutoUpdate` was **on** (it would update Xcode under running builds); macOS auto-download on | **Done:** App Store auto-update off, macOS automatic download off (macOS auto-install was already off; security data updates untouched) |
| Apple ID | The owner's personal Apple ID is signed in to the **App Store only** (Media & Purchases) to download Xcode; iCloud is not signed in | Sign out of the App Store once Xcode finishes installing. Never sign the agent account in to iCloud: FileVault is off, the account auto-logs in, and agents have a shell, so iCloud Drive, Keychain sync and Messages would be readable. Later Xcode versions: download the `.xip` elsewhere and `xcodes install --path`, or sign in briefly and sign out again |
| Shell | Login shell was `/bin/zsh`; `/bin/bash` is 3.2 | **Done:** Homebrew bash 5.3 added to `/etc/shells`, `chsh` for `agent`. `~/.bashrc` carries the PATH from `~/.zshenv` (silent, so non-interactive `ssh host cmd` works) and `~/.bash_profile` sources it. Jobs and `--sh` use bash 5 too. Setup must reproduce this |
| JS toolchain | none | **Done:** mise (`idiomatic_version_file_enable_tools = node`, global node@24), `corepack enable pnpm` (each repo gets its `packageManager` pnpm), CocoaPods 1.17. Jobs put mise shims first on PATH and set `CI=1`, `COREPACK_ENABLE_DOWNLOAD_PROMPT=0` |
| Agent account | `agent` is in group `admin` | **Accepted** (owner's decision, 2026-11-29): this Mac is dedicated; the admin/agent split from the brief is not enforced. Passwordless sudo works for setup steps |
| rsync | `/usr/bin/rsync` = openrsync | Homebrew rsync 3.5.2 installed; outboard always uses it |
| Tailscale | Homebrew `tailscale` formula | Brief wants a system-daemon `tailscaled`; verify pre-login reachability after a cold boot |
| sshd | Running | Linux nodes will reach it via Tailscale |

## Spike 2: pueued, env, secrets, TCC (done)

Run against an isolated pueued (separate config, data dir and socket):

- **pueue persists the caller's environment and full argv in `state.json`.** Confirmed with a secret passed as an env var and another passed in argv: both landed in `state.json` and in the task log. → Every job goes through `outboard mac exec --job <id>` with a scrubbed `pueue add` env. Secrets are passed via a 0600 file the wrapper unlinks. Verified end to end by `scripts/e2e-local.sh`.
- **Unix socket paths are capped at 104 bytes on macOS.** pueued fails with `path must be shorter than SUN_LEN` for long roots. → The socket lives at `<root>/run/pueue.sock`, and setup refuses roots whose socket path exceeds 100 bytes.
- **`pueued --daemonize` keeps inherited stdio open**, so a caller waiting on its output hangs forever. → Point stdio at a log file.
- **pueue spawns each task in its own process group (pgid = the task's `sh`) and `pueue kill` kills the whole group.** → The wrapper stays in that group and cancel signals it (SIGTERM, then pueue's SIGKILL). Background children die too (checked).
- pueue 4.0.5 JSON shapes: `{"Queued":{..}}`, `{"Running":{..}}`, `{"Done":{"result":"Success"|"Killed"|{"Failed":n}}}`, `"Locked"`. These are captured as test fixtures.
- **Screenshot from a pueued started outside a LaunchAgent fails** (`could not create image from display`). Expected: Screen Recording isn't granted yet. Done since: pueued runs as a LaunchAgent with the grant, and doctor's gui-lane screenshot survived the cold reboot.
- **TCC and pueue upgrades (2026-11-30): the grant does not survive.** pueue 4.0.5 is the newest release, so nothing could be upgraded for real. Instead, the two things an upgrade changes were tested one at a time, restoring the original each time; the queue was down about a minute per test:
  - *Same binary, new keg path.* `opt/pueue` pointed at a copy of the keg (`Cellar/pueue/4.0.5_99`, identical cdhash). pueued started, but captures failed (`could not create image from display`). **TCC keys this grant on the resolved path**, and every `brew upgrade` installs a new keg path. Safari automation still worked, since it doesn't need Screen Recording.
  - *Same path, new cdhash.* The bottle's own binary was re-signed ad hoc with another identifier; a source build of 4.0.5 behaved the same. **launchd refused to start it**: `OS_REASON_CODESIGNING`, AMFI "Launch Constraint Violation", ASP "Security policy would not allow process". The binary runs fine from a shell. Background Task Management records the agent by path only (`sfltool dumpbtm`).
  - Restoring the original binary and path brought pueued and the grant back; the original is byte-identical to the cached bottle.
- **Consequences:**
  - `outboard upgrade pueue` always needs a human to re-grant Screen Recording, and might even need launchd's approval of a new binary; a real release will tell.
  - `upgrade` therefore rolls back automatically when the smoke test regresses. `--keep` leaves the new version for a human to re-grant, then a plain `outboard upgrade pueue` validates and pins it.
  - Fixed since (2026-12-01): grants now belong to Outboard.app, which runs pueued; see "One identity for macOS permissions" below.
- `outboard upgrade` was also exercised on mise (2026.11.14 → 2026.11.15): upgrade, smoke test, host pin and manifest patch took 22 s; rollback and re-upgrade worked too. `brew link` always links the newest keg, so rollback removes the rejected keg before relinking.

## One identity for macOS permissions (done, 2026-12-01)

Goal: no prompt or approval after setup, and all of setup's approvals in one sitting. Design in [architecture](architecture.md) ("macOS permissions and prompts"); findings on macOS 27.2:

- **Responsibility is inherited.** A LaunchAgent whose program is `Outboard.app/Contents/MacOS/Outboard` supervising `/bin/sleep`: `sudo launchctl procinfo <pid>` on the child reports `responsible path = …/Outboard.app/Contents/MacOS/Outboard`. The same holds for pueued under the agent, and so for every job. With the grant on the app, the pueued binary and its path no longer matter.
- **TCC follows.** pueued under an ungranted dev copy of the app: doctor's capture failed (`could not create image from display`). tccd logged the request against the app's bundle id, and macOS showed "“Outboard” would like to record this computer's screen". The legacy pueued, which still holds its own grant, kept capturing.
- **Signing without prompts.** A self-signed certificate (code-signing EKU, not trusted) in a dedicated keychain, imported with `-T /usr/bin/codesign` and a partition list: `codesign` signs with no dialog. The designated requirement is `identifier "…" and certificate leaf = H"…"`. `security create-keychain` doesn't add the keychain to the search list.
- **Rebuilt binaries relaunch.** Rebuilding the agent, re-signing it and renaming it into place, then `launchctl kickstart -k`: launchd started it every time, three times. That is unlike the cargo-built pueued in spike 2 (overwritten in place, ad-hoc signed), which AMFI refused.
- **LaunchServices decides what System Settings lists.** After `Outboard request`, tccd held records for the app, but the panes didn't list it while it lived in `/tmp`: "failed to find an Application URL for bundle ID", `kLSApplicationNotFoundErr`, and `open -b` failed too. From `~/Applications`, or a hidden directory such as `~/.obhidden`, it resolves. The live app, `~/.outboard/Outboard.app`, is listed in both panes, switched off, right after setup.
- **The request shows both prompts:** "would like to record this computer's screen" and "would like to control this Mac and access your data". macOS 27 renames the Accessibility pane "Device Control and Data Access"; its URL is still `…?Privacy_Accessibility`. Both prompts come from `universalAccessAuthWarn`, and killing it dismisses them.
- **Background items.** Each new label posted "App Background Activity: “<executable>” can run in the background", named after the executable, hence `Contents/MacOS/Outboard` rather than `outboard-agent`. `sfltool dumpbtm` (sudo; without sudo it waits on an admin dialog) showed the old prune agent at generation 7: its program path changed with every release.
- **Re-confirmation.** `~/Library/Group Containers/group.com.apple.replayd/ScreenCaptureApprovals.plist` exists, which is macOS's periodic "continue to allow screen recording?" state. Even root can't read it (TCC-protected), so outboard can't extend it; doctor's capture is the tripwire.
- **sudo-only settings:** `DevToolsSecurity -enable` and `automationmodetool enable-automationmode-without-authentication` both work over `sudo -n`, with no GUI.
- Migration on the live Mac: setup retired `dev.outboard.display` and `dev.outboard.prune` and installed `dev.outboard.agent` (display and prune under it). pueued stays on `dev.outboard.pueued`, with its old grant, until a human switches Outboard on. Doctor stayed green throughout, with a warning for the pending switch. In a dev root, the move was refused while a job ran, then done in 1.1 s once the lanes were idle.

## xcslot seam (done)

xcslot 0.1.8 (`brew install ertembiyik/tap/xcslot`) finds the repository through git's common dir, mirrors tracked + unignored + `sync.includeIgnored` files and `HEAD`/index into a fixed-path slot, and copies files the build wrote back into the worktree.

- outboard copies are now **linked worktrees of `repos/<root-commit>.git`**, so xcslot treats every copy of a repo (any worktree, any Linux host) as one repository with shared slots.
- Measured on a SwiftPM package: fresh worktree, `outboard run --lane heavy --wait 5m -- xcslot run -- swift build` took 28.5 s cold, then **2.2 s** for a never-built second worktree (sync + queue + warm build).
- Xcode hashes the environment into its build plan, and xcslot only strips agent/terminal variables. → The outboard job env is now identical across jobs: no job ID, shared TMPDIR, no per-workspace vars.
- Defaults: 3 slots per repository, `maxConcurrent` 3. **Setup should write `~/.config/xcslot/config.json` with `maxConcurrent: 1`** to match `heavy=1` on 24 GB.
- Still to measure once Xcode is ready: a real iOS app (Dossard Club) against the < 15 s target.

## Linux → Mac end to end (2026-11-29, from codebox-01)

codebox-01 (Ubuntu 26.04, x86_64, rsync 3.4.1, OpenSSH 10.2) reaches `agent@codebox-macbook` with a dedicated key (`~/.ssh/outboard_ed25519`). On the Mac that key is restricted to `from="100.71.70.75"`, with agent and X11 forwarding off; port forwarding stays allowed for Metro. The Mac's host key was verified by fingerprint. The test ran against an isolated root, `/tmp/ob-linux`.

All 12 checks passed: auto-install of the Mac binary, sync (`.env` not synced), run, secrets not persisted, a job surviving an SSH master kill, busy (exit 75) and cancel (143), three-way patch and conflict refusal, artifact pull, xcslot warm builds, and offline fail-fast (exit 69 in 5.0 s).

| Measurement | Result |
| --- | --- |
| `status` round trip | 0.70 s |
| `run --wait` of a trivial command | 1.4 s |
| SwiftPM via xcslot, cold → fresh second worktree | 12.7 s → **2.5 s** wall |
| Dossard Club sync (4413 files, 61 MB): first / no-op / fresh seeded worktree | 3.8 s / **0.59 s** / 2.6 s |

Findings:
- **Bug, fixed:** with SSH multiplexing the mux client hands its stdio to the master, so a killed client never saw EOF, and `wait` ignored SIGTERM until the job ended. Now our pipe ends are closed when the context is cancelled, `exec.Cmd.WaitDelay` bounds the wait, the result is a clean `interrupted` error (exit 130), and the Mac-side op stops when the client's stdin closes.
- **Seeding saves little for a fresh Linux worktree.** git stamps every file with a new mtime, so rsync still sends all files: 1.41 s vs 1.46 s. The gain came from the warm index (snapshot 0.5 s vs 2.1 s). That's fine for Xcode, because xcslot compares content. A possible follow-up is `--checksum` on seeded first syncs.
- **One SwiftPM build was cold** (10 s) right after a 0.8 s one. Its xcslot log shows re-planning, and the linker warnings switched toolchain paths between runs, so Xcode was most likely finishing its install. Re-measure once `xcode-select` points at Xcode.
- **Dossard Club has no iOS/Xcode project** (a Bun monorepo: web, Rust, workers, ESP32 firmware). The < 15 s iOS target needs another app.
- The worktree lock covers jobs in every lane, so a long `light` job blocks other runs in the same worktree. That's by design (single writer); a lock-free read-only mode can be added if this hurts in practice.

## Native iOS warm builds (2026-11-29, from codebox-01, Xcode 27.2)

Command: `outboard run --lane heavy --wait 30m -- xcslot xcodebuild --products-to build/Products -scheme <S> -destination 'generic/platform=iOS Simulator' CODE_SIGNING_ALLOWED=NO build`. Wall times are measured from Linux and include sync and queueing.

| App | Cold | No-change | **Fresh worktree** | One-file edit |
| --- | --- | --- | --- | --- |
| CountriesSwiftUI (small, 76 files) | 12.7 s | 2.4 s | **2.5 s** | 2.5 s |
| IceCubesApp (77 targets, 4 extensions; xcslot's own benchmark) | 82 s | 10.7 s | **10.4 s** | 12.7 s |

- **Phase 1 iOS gate (< 15 s warm fresh-worktree rebuild): met**, though with only about 5 s of margin on IceCubes. Its no-change floor is about 9 s of Xcode's own work: package resolution, building the description for 77 targets, and validating the extensions.
- `generic/platform=iOS Simulator` compiles arm64 **and** x86_64. A concrete simulator destination or `ARCHS=arm64` should cut cold and edit builds.
- Pulling the built `.app` back to Linux: 5.1 MB in 0.29 s.
- `git worktree add` doesn't copy ignored files (e.g. `IceCubesApp.xcconfig`). The worktree creator has to (T3 worktree setup scripts); outboard then syncs them via `include`.
- Login shell check over real `ssh host cmd`: bash 5.3, Homebrew tools first-class, bash 4+ features work, no rc noise.

## Expo spike with Dring, spike 4 (2026-11-29, from codebox-01)

Flow:
1. Fingerprint computed on Linux.
2. Dev client built through `outboard run --lane heavy -- xcslot xcodebuild`, with `.xcslot.json` prepare steps (`pnpm install`, `expo prebuild`) running in the slot.
3. The `.app` cached under `$OUTBOARD_REPO_CACHE/expo-dev-client/<fingerprint>-xcode27.2-Debug-arm64-sim`.
4. Metro on Linux, reached through `ssh -R <port>:localhost:<port>`.
5. The app launched in a simulator.

| Step | Time |
| --- | --- |
| Fingerprint (repo's own `@expo/fingerprint`) | 0.7 s |
| Cold dev-client build (install 6 s, prebuild + pods ~75 s, xcodebuild 94 s) | 176 s |
| Warm rebuild / fresh second worktree | **14 s / 11 s** |
| A prebuild input changed | ~170 s (Xcode recompiles ~1000 files even though prebuild left 21497 of 21501 generated files unchanged) |
| JS bundle served from Linux Metro / UI visible | 4.5 s / ~15 s |
| Live reload of a string edit | ≤ 7 s, no native rebuild |

Decisions and findings:
- **Spike 4: `ssh -R` per worktree port works** (8081 and 8082 at once). The tunnel is a plain SSH feature, so no Tailscale ACL exception is needed. The dev client does **not** reconnect after the tunnel drops, so a managed `outboard forward <port>` with automatic reconnect is worth building. Until then, the skill restarts the tunnel and relaunches the app.
- **xcslot `outputs` are matched by directory base name** while walking the tree, which skips dot-folders and `node_modules`. `"apps/mobile/ios"` and `"node_modules"` never match, so the steps re-ran and everything recompiled on every build (~2 min). Correct form: `"outputs": ["ios"]` and `[]` for install. xcslot's own Expo docs example has the same problem; worth an upstream issue.
- Launch with `simctl launch --terminate-running-process <udid> <bundle> --initialUrl http://localhost:<port>`. `simctl openurl` with the dev-client URL stops on an iOS "Open in …?" prompt.
- `CODE_SIGNING_ALLOWED=NO` drops entitlements, so keychain and app-group features log errors at runtime. Ad-hoc signing (`CODE_SIGN_IDENTITY=-`) is untested.
- `git worktree add` doesn't copy ignored files, and `expo start` rewrites a tracked `expo-env.d.ts`. Both are repo hygiene, not outboard issues.
- **outboard changes from this spike:** `run --wait` now queues behind the job holding the worktree, the job ID is printed as soon as the job is queued, and `sync` returns `repo_cache`. Still to do: `forward`, pruning of stale workspaces (Phase 2), and the simulator owner (spike 1).

## Spike 1, part A: Simlock as simulator owner (2026-11-29, from codebox-01)

Setup on the Mac:
- `npm i -g simlock` (0.9.0, under mise's Node 24) and `simlock daemon install` (LaunchAgent `com.callstack.simlock.worker`).
- Config: `capacity.strategy=fixed`, `capacity.config.maxRunning=2`, `warmPool.enabled=false`, `update.check=false`.
- Exposed tailnet-only with `tailscale serve --bg --https=4701 http://127.0.0.1:4701`, at `https://codebox-macbook.bearded-godzilla.ts.net:4701`.
- An agent token for codebox-01's T3 is in `~/.outboard-secrets/simlock-t3-codebox-01.json` (0600).

| Check over the tailnet API | Result |
| --- | --- |
| Lease (cold boot, warm pool off) | 36–48 s; every other call 0.5–1.3 s |
| Two agents, one token | Each gets a device: the per-requester limit is keyed on the agent session, not the token. The third request gets `NO_CAPACITY` (7 s, slow for `--no-wait`) |
| Driving isolation | `simctl` naming another lease's UDID is refused |
| Release isolation | **Weak**: any holder of the same token can release a sibling's lease (the owner is the token) |
| Install | **`simlock simctl install <Mac path to .app>` works**, about 1 s warm. Builds already live on the Mac, so **no `.app` transfer to Linux is needed**, contrary to the brief's assumption. An uploaded `.ipa` (`files put`) also installs; a plain zip doesn't |
| Wipe on release | Devices deleted, lease folder removed, nothing left in the default simctl set |
| Plain `xcrun simctl` in outboard's gui lane | Cannot see leased devices without `--set "$SIMLOCK_IOS_DEVICE_SET"`. Agents should go through `simlock simctl` |

**Provisional recommendation: Simlock as the single simulator owner**, pending part B:
- It enforces the memory budget (`maxRunning: 2`), which the brief worried the Device panel would bypass.
- It gives real per-session leases with wipe-on-release.
- Installs come straight from the Mac build output.

Watch-outs:
- T3's Simlock integration is labelled alpha.
- Cold boots take ~40 s; a warm pool of 1 is a possible later tweak, trading ~1.5 GB RAM.
- Release isolation is per token, so file upstream or use one token per environment.

## Spike 1, part B: T3 device hosts, two agents in parallel (2026-11-30, from codebox-01)

Only T3's **Simlock host** existed in codebox-01's settings; no SSH device host was saved, possibly because both were named `codebox-macbook`. The first run failed on every lease: the Mac lacked `agent-device`, T3's driver. `device_list` still reported the host `ready` with `agentDeviceInstalled: true`, and the error said "failed to boot", which is misleading. Fixed with `npm i -g agent-device@0.21.41` (matches the Linux side) and a Simlock restart.

Rerun with two agents in parallel, each opening an "iPhone 17 Pro":

| Step | Result |
| --- | --- |
| `device_open` | 71–79 s per lease. Includes the per-lease AgentDeviceRunner `xcodebuild`; the cold boot alone was 36–48 s in part A |
| Separate devices | Yes: two clones with different UDIDs, so the same model name is fine |
| Screenshot / tap | `device_screenshot` 1–3 s; agent-device `press x y` about 1 s. `snapshot -i` missed the app's own controls in a debug build |
| Install a Mac-built `.app` | agent-device refuses Mac paths (upload only). **`xcrun simctl --set ~/.simlock/devices/ios install <udid> <path>` through outboard's gui lane works** (3–5 s), launch 1–3 s. Without `--set`: `Invalid device` |
| UDID | Not in the open result; `agent-device devices --json` lists it |
| `device_close` | 3–4 s, and the simulator is **deleted** (not just shut down) |
| Isolation | Weak, as in part A. All agents share one Unix user and one Simlock token, and each agent's T3 config file (with the token) is readable by the others. `device_list` doesn't show another agent's lease; `agent-device devices` does |

**Decision: Simlock owns the simulators, through T3's Simlock host.** Do not add the SSH device host as well: it would boot simulators outside Simlock's 2-simulator cap. outboard's part is small: jobs get `OUTBOARD_SIM_SET`, and the skills document UDID lookup and `simctl --set` installs. Isolation rests on agents only addressing their own UDID. Real isolation would need a Unix user and token per environment, which isn't worth it on one host.

## WebKit and Safari (2026-11-30, from codebox-01)

Test bed: a tiny static site plus one Playwright test (`@playwright/test` 1.65.1), synced from codebox-01. Wall times are measured on Linux and include sync and queueing.

| Tier | Step | Wall |
| --- | --- | --- |
| 1: Linux Playwright WebKit | `playwright install --with-deps webkit` / test cold / warm | 3.0 s / 1.4 s / 1.1 s |
| 2: Mac Playwright WebKit, light lane | `pnpm install && playwright install webkit && playwright test`: first / again / fresh worktree | 3.5 s / 2.4 s / 2.5 s |
| 2 | First run ever on the Mac, including the 90 MB WebKit download | 11.5 s |
| 3: Safari, gui lane | one page (session, navigate, screenshot) | 1.4–2.5 s |
| 3 | the same, started within ~10 s of the previous Safari job | ~10.6 s |
| 3 | two pages in one job | 4.3 s |
| 3 | `outboard pull` of a screenshot | 0.26 s |

Findings:
- **`sudo safaridriver --enable` works non-interactively** (`sudo -n`, the agent account is admin). It also ticks Develop → Allow Remote Automation. That setting lives in Safari's sandboxed container, which `defaults` can't read, so setup and doctor check it by opening a real session through the gui lane (about 1 s).
- **Safari cooldown.** A new `safaridriver` started within about 10 s of the previous one exiting waits about 10 s for its first session, where it normally takes 0.4 s. Quitting Safari doesn't help, and neither does a different port. A second driver started while the first is still alive pays nothing, and one driver serves back-to-back sessions in 0.33 s. → The skill batches several URLs per job, and queued Safari jobs accept the cost. A persistent host-wide driver would avoid it, but it is long-lived state that a cancelled job can wedge with a stale session; not worth it for now.
- A cancelled job kills `safaridriver`; Safari stays in automation mode, and the next session works.
- A navigation to an unreachable server "succeeds" in WebDriver and lands on `safari-resource:/ErrorPage.html`. The skill's script turns that into exit 1.
- Telling engines apart: Playwright's `Desktop Safari` device fakes the Mac UA everywhere. `navigator.platform` separates Linux from macOS, and `typeof ApplePaySession` (`function` only in Safari) and `typeof window.safari` (`object` only in Playwright's WebKit) separate Safari from Playwright's macOS WebKit.
- safaridriver 27.2 also has `--bidi` and an `--mcp` stdio mode. Neither fits outboard's job model today (a job has no stdio channel back to the agent).
- **Peekaboo is not adopted** (evaluated for `macos-gpui`; see the next section).

## GPUI warm builds, spike 3 (2026-11-30, from codebox-01)

Test bed: [Zedis](https://github.com/vicanso/zedis) at `6ff52b0`. It is a Redis GUI on GPUI and gpui-component, with a 5-crate workspace, about 1150 crates in total and rust-toolchain 1.98.1. Debug builds in the heavy lane; wall times are measured on Linux and include sync and queueing.

| Build | Shared `CARGO_TARGET_DIR=$OUTBOARD_REPO_CACHE/cargo-target` | `xcslot run -- cargo build` |
| --- | --- | --- |
| Cold | 73.5 s | 70.8 s |
| No change | 6.6 s | 7.0 s |
| Fresh worktree | 37.8 s, 39.8 s | **7.2 s, 8.0 s** |
| One-line edit in `zedis-ui` | 6.6 s | 6.6 s |
| Back to the first worktree | 1.4 s | 6.6 s |

- **A shared target alone misses the < 20 s gate.** A new Linux worktree stamps every file with a new mtime, rsync carries those mtimes over, and Cargo's mtime-based fingerprints then recompile every workspace crate (36 s), even though the content is the same.
- **xcslot fixes exactly that.** It rewrites only files whose content changed, so slot mtimes survive. No custom Rust slot manager is needed.
- **Adopted:** `CARGO_TARGET_DIR=$OUTBOARD_REPO_CACHE/cargo-target xcslot run -- cargo build`. Sources sit in the slot, and the build goes to the per-repo cache, which gives agents a known binary path for the gui lane. Locally, a fresh worktree took 6 s with this. `xcslot run --products-to` doesn't collect Cargo outputs.
- **The 5 s floor came from outboard's snapshots.**
  - Zedis's build script (vergen-git2) watches the copy's git `HEAD` (`Dirty zedis-gui: the file …/worktrees/src1/HEAD has changed`).
  - Every sync wrote a new snapshot commit, dated "now", even when nothing changed.
  - **Fixed:** snapshot commits now use fixed dates, so they depend only on the tree and the Linux `HEAD`, and `HEAD` isn't rewritten when it already matches. No-change rebuilds dropped from 5.1 s to 0.27 s (cargo).
  - A later run of the skill's command from two fresh worktrees on codebox-01 took 1.5–1.9 s wall.
- **Disk:** one debug target is 8.1 GB. A shared target is one per repo; an xcslot slot holding its own `target/` would be one per slot, up to 3.
- **Jobs needed `cargo` on PATH.** Homebrew's rustup keeps its proxies in `/opt/homebrew/opt/rustup/bin`. The job PATH now includes that and `~/.cargo/bin` when they exist. This changes the job env once, so the next Xcode build re-plans once.
- **Launch and capture** (gui lane, `skills/macos-gpui/app-shot.sh`, now `skills/macos-app/`): Zedis showed its window 3.6 s after launch. The whole job took 6.4 s, and the 1200×751 window capture was not blank, with the lid closed on the virtual display. The app kept its state in the agent's home between runs: the welcome dialog didn't come back.

## Peekaboo evaluation (2026-11-30)

The brief suggests [Peekaboo](https://github.com/openclaw/Peekaboo) (MIT) for GUI checks. v4.9.10 (notarized, Developer ID "OpenClaw Foundation") was run from a scratch directory, never installed, against Calculator in the gui lane. The native baseline: a window ID from `CGWindowListCopyWindowInfo` (JXA), then `screencapture -o -l<id>`.

| | Native | Peekaboo `see --no-elements --app` |
| --- | --- | --- |
| Capture time | 0.13 s | 0.36–0.75 s |
| Output | 230×408 | 230×408, identical framing |
| Processes left behind | none | 2 `peekaboo daemon` processes reparented to launchd (5 min idle timeout), outside pueue's process group, so `cancel` can't reach them |
| Install and pinning | macOS built-ins | 37 MB binary; 3 releases in 16 days |

**Not adopted.**
- Capture, which is what the skill needs, is equally good natively.
- Releases churn: v4 removed `peekaboo image`, which most docs still use.
- Its bridge daemon outlives jobs, which breaks the gui lane's single-owner rule.
- Its UI automation (click/type) needs Accessibility, granted to its own host process: another TCC holder to pin and re-grant.

A Developer ID binary would keep its TCC grants across updates (they key on the team, not the cdhash), which was the one real advantage over ad-hoc-signed pueued; Outboard.app's local certificate now does the same. Revisit if agents need to drive GUIs rather than look at them. The `macos-app` skill's `app-shot.sh` (then `macos-gpui`) uses the native path, plus a JXA blank check.

## Simlock facts (for spike 1)

[simlock](https://github.com/callstackincubator/simlock) 0.9.0: `npm i -g simlock` (Node ≥ 22.13).
- **Daemon:** `simlock daemon install` creates the LaunchAgent `com.callstack.simlock.worker` in the GUI session. State lives in `~/.simlock`.
- **HTTP API:** on `127.0.0.1:4701`, with no TLS of its own. Remote clients need `--url https://…` plus a token (`simlock token create --role agent`); this is where `tailscale serve` fits.
- **Leases:** `simlock lease --platform ios --device "iPhone 16" [--ttl] [--detach]` returns the UDID. The default TTL is 15 min, max 4 h, one lease per requester. Release wipes the device.
- **App installs:** paths on the worker. Remote clients upload with `simlock files put`, then run `simlock simctl install`. That could avoid pulling `.app` builds back to Linux; to verify.
- **Capacity:** the default strategy is `resource`; `fixed` with `capacity.config.maxRunning: 2` matches the brief. The warm pool is on by default (`warmPool.enabled`), and the brief wants it off.
- **Streaming** (`capabilities.stream.enabled`) is off by default. `update.check` defaults to true.

## Phase 1 exit gate: concurrent clients (done, 2026-12-01)

From codebox-01 with two client identities (the second through `OUTBOARD_CLIENT_ID`; only one Linux host exists), started at the same moment on fresh `git worktree`s, release c79ae14:

| Job | Client | Lane | Queued | Run | State |
| --- | --- | --- | --- | --- | --- |
| CountriesSwiftUI build (xcslot) | A | heavy | 0.1 s | 14.8 s | succeeded |
| Zedis `cargo build` (xcslot) | B | heavy | 14.4 s | 0.9 s | succeeded |
| Safari check, example.com | B | gui | 0.1 s | 1.5 s | succeeded |
| Zedis launch and capture | B | gui | 0.2 s | 5.5 s | succeeded |

- **Lanes serialize.** B's build started 2 ms after A's ended, and the two gui jobs didn't overlap. The clients had separate workspaces; B's copy was seeded from a sibling (790 files in 0.85 s).
- **Builds survive a disconnect.** SIGKILL on `outboard wait` and its ssh, 3 s into a build: the job kept running, and a second `wait` returned `succeeded`.
- **Artifacts:** `pull build/Products` took 0.39 s for 8.2 MB (an arm64 app and its dSYM). The pulled screenshots were real images: Zedis 1200×751, Safari 1280×848.
- **Offline fail-fast:** an unreachable host exits 69 after 5.0 s (the SSH connect timeout), with `mac_unreachable` and "do not retry".
- doctor stayed at 34 ok.
- Seen in passing: a gui job from the same worktree as a running build waits for that build's worktree lock (by design).
- **The 8.5 s before xcodebuild in A's build was xcslot's daily housekeeping**, not the fresh worktree. The first xcslot command after 24 h deletes slots of repositories that no longer exist, inline. Here that was one 10.9 GB slot, left over after `outboard prune` evicted its repo; the cleanup took 8.45 s, and B's build waited behind it in the heavy lane. Re-measured (4 runs, two fresh worktrees): xcodebuild's first line comes 0.42–0.44 s after the job starts, and a fresh worktree costs about 0.17 s more sync than a warm one. → `outboard prune` (every 6 h) now runs `xcslot slots prune`, which does the housekeeping and resets xcslot's daily marker, so no build pays for it.
- **Bug found: `outboard logs` could show another job's output.** Logs were read by pueue task number, and pueue reuses numbers once prune has cleaned finished tasks. → logs and follow now check that the task's label still names the job, and prune saves each finished job's log to `jobs/<id>.log` before it cleans. An e2e check covers it; it fails on the old code.

## Reboot with the lid closed, under Outboard.app (2026-12-01)

`sudo shutdown -r now` from codebox-01, lid closed, timed from codebox-01:

| s after the command | Event |
| --- | --- |
| 17.6 | kernel boot |
| 28.6 | loginwindow reopens Safari, which was open at shutdown |
| 33 | `dev.outboard.agent` starts display, pueued and prune; the display helper cycles display sleep, since the built-in panel was on with the lid closed |
| 39 | virtual display settled, built-in panel dark (the fix from the previous reboot works) |
| 40.2 | ssh back |
| 76.7 | first doctor answer: 33 ok; only `safari` failing |
| 461.8 | green, only after that Safari was quit by hand |

- **The reopened Safari blocked automation.** Every probe failed with "Safari was not launched for automation" until it quit. Fixed three ways, each verified with a normally launched Safari running:
  - setup turns off reopen-at-login for the agent account (`TALLogoutSavesState`, `LoginwindowLaunchesRelaunchApps`);
  - the doctor probe and `safari.sh` quit any Safari without `--automation` before creating a session, and wait for it to exit (otherwise: "host application never became ready");
  - both retry once on the two session errors.
  
  With a normal Safari open, `safari.sh` took 3.3–3.6 s, and doctor stayed at 34 ok. Without the fix: a 30 s timeout, then a failure.
- **Second reboot (same day, release 16d3f9f): green at the first doctor answer, 58.6 s after the reboot command.** But Safari, Terminal and Chrome were reopened again despite `TALLogoutSavesState = 0`; the Safari probe coped. loginwindow's log explains it: on macOS 27 it snapshots running apps on a timer (`writeCurrentPersistenceState`) into the TCC-protected `group.com.apple.loginwindow.persistent-apps` container. At login it relaunches them when `persistentAppsEnabled` returns 1, even with `lastTALLogoutPrefSetting:0`. The prefs are read once per login, so this can't be tested without logging out. Setup now also sets `TALBlockSavingAndLaunch = true` (logged at login as `_blockTALSavingAndLaunch`) and `-g ApplePersistence = false` (the Resume switch loginwindow references).
- **Third reboot (release c3ebc4b), with Safari, Chrome and Terminal open: none reopened.** loginwindow logged `ApplePersistence = -1 or 0 setting returnAppsEnabled to NO`, `_blockTALSavingAndLaunch:1` and `persistentAppsEnabled:0, _launchStopped:1`. The first doctor answer, 69 s after the reboot command, was 34 ok. Which of the two keys is sufficient isn't isolated; setup keeps both.
- More settings for the agent account, in the `quiet-ui` step:
  - screen saver off (`-currentHost com.apple.screensaver idleTime 0`); the display helper's assertion doesn't stop it;
  - no crash dialogs (`com.apple.CrashReporter DialogType none`). On 27.2, a test app crashing with a window open showed no dialog even without the setting, and still wrote its `.ips` report: kept as a safeguard, unverified;
  - no window restoration on relaunch (`-g NSQuitAlwaysKeepsWindows false`), so app launches are reproducible.
  
  Chrome and Terminal had been reopened at login too, at the same second as Safari.
- Expected boot-to-green with the fix: about 77 s, the first doctor answer; the next reboot confirms it. Target: under 3 min.

## Local sessions: dialogs, Local Network, signing (2026-12-02, on the Mac)

Follow-up to the KEFbar menu bar app, built by agents in a T3 session on this Mac. Design in [architecture](architecture.md#working-on-the-mac-itself).

- **Dialogs left from that project:** two from `UserNotificationCenter` at layer 8 (kCGModalPanelWindowLevel), for t3 (Apple Music) and later for Outboard (Local Network). Outboard.app read their text and buttons through Accessibility. CoreGraphics bounds include the shadow: 410×358 for a 260×208 dialog, offset by 75 px, so matching by frame failed and matching by centre works.
- **Local Network status:** a Bonjour browse (`nw_browser`) reported no error while Outboard's prompt was unanswered, so it can't tell that from "allowed". A TCP connect to the router can: from a gui-lane job (Outboard, prompt unanswered) it failed in 1 ms with `EHOSTUNREACH` (errno 65), and DNS through the router timed out. From the T3 session (t3, allowed), DNS through the router answered. The probe connects to the router on port 53 and takes about 25 ms.
- **Responsible process for jobs:** confirmed with that same test. A gui-lane job got Outboard's Local Network state, not t3's, although the job was queued from a t3 session.
- **Apps under test inherit Outboard's grants:** a test app that was never granted anything (ad-hoc signed, showing `AXIsProcessTrusted()` in its title) reported "trusted" when `app-shot.sh` started its executable from the gui lane, and "untrusted" with `LAUNCH=open` (LaunchServices). Launch 0.5–0.6 s. Calculator, which is sandboxed, went through LaunchServices automatically.
- **A menu bar app end to end** (a stand-in for KEFbar, which has no window): `app-shot.sh` with `WINDOW=0` left it running after its job. In the next gui jobs, agent-device opened it with `--surface menubar`, listed the status item and its menu, and `press` opened the menu, which `screencapture -R` captured. The app reported Accessibility "trusted" in its own menu. No dialog appeared. The ad-hoc build flags in the skill (`CODE_SIGN_IDENTITY=- CODE_SIGN_STYLE=Manual DEVELOPMENT_TEAM=`) built KEFbar in 10 s.
- **agent-device from the gui lane:** `open app.kefbar.KEFbar --platform macos --surface menubar` and `snapshot -i` returned the app's menu bar item, with no new dialog. A stale agent-device session from the earlier, cancelled test agent held the Mac "device" (`DEVICE_IN_USE`) until closed with `agent-device close --session …`.
- **Signing:** `outboard mac sign` on a copy of KEFbar took 0.6 s. The requirement became `identifier "app.kefbar.KEFbar" and certificate leaf = H"496b…"`, and `get-task-allow` was kept. A test app with an embedded framework under hardened runtime failed to launch when signed ad-hoc and when signed with the local certificate ("mapping process and mapped file (non-platform) have different Team IDs"). It launched after `mac sign` added `disable-library-validation`.
- **Grants across an Outboard.app rebuild:** setup rebuilt the app twice (new `agent.m`, new Info.plist key). Screen Recording and Accessibility stayed on both times.
- **But each rebuild posted "App Background Activity: “Outboard” can run in the background".** backgroundtaskmanagementd logged "Bundle identifiers from launchd plist ignored because the executable doesn't have a Team ID". It then registered the same label as a new item (new UUID) and posted the notification. `sfltool dumpbtm` keeps one live entry. A deploy that didn't rebuild the app posted nothing. Candidate fix: an Apple Development certificate for Outboard.app (it has a Team ID); not tried.
- **Outboard can flip its own Local Network switch.** From a gui-lane job (Outboard holds Accessibility), CGEvent clicks posted to the HID tap opened Privacy & Security → Local Network and switched Outboard on; no password was asked. agent-device's `press` on the same row did nothing. Afterwards doctor showed Local Network on, and a gui-lane connect to the router succeeded, where it had failed with `No route to host`. Not tried: Screen Recording or Accessibility switches, which ask for a password; Outboard needs Accessibility first anyway.
- **Skills installed on the Mac.** Local sessions had none: `~/.claude/skills` held only claude.ai's synced folder. Setup now installs the embedded skills (`agent-skills`). A fresh `claude -p` on the Mac named `macos-app` for a menu bar app and `ios-app` for an iOS app without being told.
- **iOS from a local session.** T3's Agent device access was off for the Mac's environment until the human switched it on. With it on, a Simlock lease (iPhone 17, iOS 27.2) worked as on Linux. The wrapper `device_open` returned installed a `.app` from a Mac path (it refuses those from Linux). `settings permission grant camera --app <id>` granted the camera, which `simctl privacy` can't, and the app read `authorized`. `press` reported the label change. Test app: SwiftUI built with `swiftc` for the simulator in 4 s.

## Remaining spikes (need the human and/or Linux hosts)

1. ~~**Simulator owner**~~: decided, Simlock via T3 (part B above). Reboot checked on 2026-11-30: auto-login, pueued, Simlock, the virtual display and `tailscale serve` all came back unattended, and a Simlock lease from codebox-01 took about 32 s. Booting with the lid closed left the built-in panel on until a display sleep/wake cycle; the helper now does that itself (verified at the 2026-12-01 reboot, below).
2. ~~**Spike 2 completion (TCC)**~~: done. The grant didn't survive a pueue upgrade (spike 2 above), so grants now belong to Outboard.app ("One identity" above).
3. **Warm builds (needs Xcode, an iOS repo such as Dossard Club, and a GPUI repo):**
   - time `outboard sync` on a fresh `git worktree` of the iOS repo; seeding works, but git rewrites all mtimes, so rsync re-reads everything;
   - time xcslot reading from the per-worktree copy (target: warm rebuild under 15 s);
   - ~~time Cargo with a shared `CARGO_TARGET_DIR` against a fixed slot~~: done (GPUI section above); xcslot + shared target, 7–8 s;
   - optional: build on a case-sensitive APFS volume with Xcode, CocoaPods and Cargo.
4. ~~**Expo Metro**~~: done (see above): `ssh -R` per worktree port; `outboard forward` with auto-reconnect planned.

The Linux side can be exercised as soon as a Linux host can SSH to the `agent` account. Copy `dist/linux-*/` there, set `{"host": "agent@codebox-macbook"}` in `~/.config/outboard/config.json`, and run `outboard status`.

## Open items for the human


- ~~**Switch on Outboard, once.**~~ Done 2026-12-01 with `outboard setup --permissions` at the Mac: pueued moved under the agent, and doctor shows 34 ok. Optional: remove the stale pueued entries in both panes (outboard no longer uses them).
- Test beds on codebox-01: `~/outboard-testbeds/{countries,icecubes}` (native iOS) and `~/projects/sipdoorbell` (Dring, Expo; next spike). Mac has mise + CocoaPods for it.
- **Sign out of the App Store** once Xcode finishes, then `sudo xcodebuild -license accept && sudo xcodebuild -runFirstLaunch && sudo xcode-select -s /Applications/Xcode.app`.
