# Architecture & decisions

This complements the [project brief](../outboard-project-brief.md) and [technical brief](../outboard-technical-brief.md). It records how the invariants in those briefs are implemented, and why.

## Shape

```
Linux (any host, any worktree)                     Mac (agent account, Aqua session)
───────────────────────────────                    ─────────────────────────────────────────────
outboard <cmd> --json                              ~/.outboard/bin/<version>/outboard mac <op>
  ├─ git ls-files → file list  ──── ssh (mux) ───►   ├─ lock workspace, apply deletions
  ├─ rsync --files-from        ──── ssh (mux) ───►   ├─ src/ (per-worktree copy)
  │                                                  ├─ snapshot base tree (snap.git)
  │                                                  └─ pueue add -g <lane> 'outboard mac exec --job J'
  └─ wait/logs/cancel/pull     ──── ssh (mux) ───►        Outboard.app agent ─► pueued ─► exec wrapper ─► your command
```

One static Go binary plays both roles. Nothing on the Mac listens on a port: every Mac-side action is a short-lived `outboard mac <op>` process started over SSH, which reads one JSON request on stdin and writes JSON lines on stdout. Arguments never travel in argv, so nothing needs shell quoting and nothing shows up in `ps`.

## Versioning: two numbers

- **Release version.** The client always runs `~/.outboard/bin/<its own version>/outboard` on the Mac. If that binary is missing, the client uploads it (release archives ship `outboard-darwin-arm64` next to the Linux binary). Two Linux hosts on different releases therefore each talk to a Mac binary that speaks exactly their protocol. The hello line re-checks this.
- **Layout version** (`state/layout`). All installed versions share workspaces, locks and job records. A Mac binary refuses to touch state whose layout number differs from its own. Bump `proto.LayoutVersion` whenever the meaning of anything under the root changes (it is 2 since copies became linked worktrees).

## Workspaces

- Key = `sha256(client_id ‖ canonical worktree path)[:16]`, stored under `ws/<client_id>/<key>/`. The client ID is a persistent random ID per Linux machine (`~/.config/outboard/client-id`), not its hostname. Branch names never enter the key.
- **What syncs.** The client lists files with git: tracked files, plus untracked files that aren't ignored, recursing into checked-out submodules. On top of that come explicit `include` opt-ins from `.outboard.json`, minus its `exclude` list. Only regular files and symlinks that stay inside the worktree are kept. Escaping symlinks are skipped and reported. `.env` and other ignored files never sync unless opted in.
- **Transfer** is `rsync --files-from --from0 --times` using the Mac's Homebrew rsync (an explicit `--rsync-path`, because `/usr/bin/rsync` is openrsync). Mtimes are preserved, so rsync's quick check stays cheap without checksumming the repo.
- **Deletions** are computed by the Mac from the previous manifest, not from rsync `--delete`. Renamed or deleted tracked files disappear from the copy, while build outputs a job created inside the copy are left alone.
- **Case collisions** (paths that differ only by case) are refused when the Mac volume is case-insensitive. The hello line reports the volume's case sensitivity.
- **Each copy is a linked git worktree** of a per-repository bare repo, `repos/<root commit>.git`. The snapshot taken after each sync becomes the copy's `HEAD` and index. This matters for [xcslot](https://github.com/ertembiyik/xcslot), which finds the repository through git's common dir and mirrors `HEAD` and the index into its slot. As a result, every copy of a repository, from any worktree on any Linux host, shares the same warm slots. Measured: a fresh worktree of a SwiftPM package went from a 28.5 s cold build to 2.2 s end to end (sync + queue + warm build).
- **Seeding.** A fresh copy is cloned from the most recently used idle copy of the same repo, using APFS `clonefile` (`cp -c -p`) plus that copy's index, so git's stat cache stays warm. After seeding, the rsync only moves the delta. A new Linux git worktree rewrites every mtime, so rsync re-reads files. Xcode doesn't care, because xcslot only rewrites slot files whose content differs.

## Single-writer lock

`ws/<client>/<key>/lock.json`, mutated only under an flock on `.mutex`. Liveness is never inferred from timestamps:

| Phase | Holder | Considered alive while |
| --- | --- | --- |
| sync | the `outboard mac sync` process | it holds `session.flock` (the kernel releases this if the process or its SSH connection dies) |
| queued/running | the job | pueue reports its task (matched by id **and** label `ob:<job>`) queued or running |
| any | — | the boot session (`kern.bootsessionuuid`) matches, so a reboot voids every lock |

The lock names the job *before* `pueue add`; the session flock covers that gap. The wrapper releases the lock on exit and cancel releases it explicitly. If the wrapper is SIGKILLed, the lock goes stale on its own once pueue reports the task as done. A second writer gets `workspace_busy` (exit 75) along with the holder's job ID.

## Jobs

- `pueue add` is called with a **scrubbed environment**, and its command is only `'<bin>' mac exec --job <id>`. Spike 2 confirmed that pueue persists the caller's env and argv in `state.json`. The real argv, env and metadata live in `jobs/<id>.json` (mode 0600).
- **Secrets** reach the Mac on the SSH session's stdin. They are written to `secrets/<id>` (0600, `O_EXCL`), which the wrapper reads and unlinks before starting the command. They never appear in argv, pueue state or job records. The e2e test checks this.
- **Exec wrapper**: builds the env from scratch: a curated `PATH`, `HOME`/`USER`, a shared `TMPDIR`, `DEVELOPER_DIR` from the pinned Xcode, `OUTBOARD_ROOT`, `OUTBOARD_LANE`, `OUTBOARD_SIM_SET` (Simlock's device set, for `simctl --set`), and `OUTBOARD_REPO_CACHE`. That last one is a per-repo directory shared across worktrees, e.g. for `CARGO_TARGET_DIR`. **The env is deliberately identical from one job to the next.** Xcode hashes the whole environment into its build plan, so a job ID or per-job temp dir in the env would cost a re-plan of several seconds on every warm build. Per-job facts live in `jobs/<id>.json`. The wrapper stays in pueue's per-task process group; spike 2 showed pueue kills whole groups. It records the pgid only when that group belongs to the task, never pueued's own.
- **Cancel**: queued jobs are removed. Running jobs get SIGTERM to the group, and after a 10 s grace period `pueue kill` (SIGKILL to the group). The lock is then released.
- **States**: `queued`, `running`, `succeeded`, `failed`, `cancelled`, `lost`, plus the reserved `queued_behind_vm`. `wait` is bounded (default 10 min, max 30 min) and exits 3 while the job is still active.

## Retrieval

- **Artifacts** stay on the Mac. `outboard pull PATH [DEST]` fetches a path relative to the worktree's copy, or an absolute path under the agent's home (e.g. an xcslot slot or DerivedData).
- **Patches**: at sync time the Mac records a base snapshot as the copy's `HEAD` commit, with the Linux `HEAD` noted in its message. The worktree index acts as a stat cache, so this stays incremental. xcslot copies files a build wrote (snapshots, `Package.resolved`, generated sources) back into the copy, which is exactly what `pull --patch` diffs. Opt-in secrets are never snapshotted. `outboard pull --patch [--from DIR]` diffs the directory where the build ran against that base, ignoring untracked build outputs. It ships the full base and new content of each changed file, and the client runs `git merge-file` per file against its current tree. If any file conflicts, nothing is written.

## Exit codes

`0` ok · `1` failed (or the job failed) · `2` usage · `3` still running after `wait` · `69` Mac unreachable (do not retry) · `75` worktree busy.

## Dev vs prod on the live Mac

Everything is rooted at `OUTBOARD_HOME` (default `~/.outboard`). The root has its own pueue config, data, socket and workspaces. `outboard mac init-dev` starts a throwaway pueued for such a root, and `scripts/e2e-local.sh` uses a fresh `/tmp/ob-e2e.*` root each time. Keep the root path short: macOS caps unix socket paths at 104 bytes.

## Host lifecycle (Phase 2)

- **`setup`** runs the idempotent steps below, using the Brewfile and pinned versions embedded in the binary (`manifests/`). Each step checks first and changes only what differs. Steps only a human can do are reported as `YOU` with exact instructions, never faked: auto-login, the FileVault decision, switching on Outboard's two permissions (below), turning off the screen lock (it needs the account password), and installing Xcode with an Apple ID.
  - Install packages with `brew bundle --no-upgrade`; nothing already installed is upgraded.
  - Make Homebrew bash 5 the login shell, with managed `~/.bashrc` and `~/.bash_profile`.
  - Configure mise and corepack.
  - Set xcslot's `maxConcurrent` to 1, matching the heavy lane.
  - Apply the 24/7 pmset profile; laptops have no `autorestart`.
  - Turn off unattended App Store and macOS updates.
  - Set the batt charge limit.
  - Select Xcode, accept its license and run first launch.
  - Turn on developer mode and password-free Automation Mode (sudo), so debuggers, test hosts and UI tests never wait on a password dialog.
  - Keep the gui lane's screen clear, for the agent account (`defaults`, no sudo): no reopening of apps at login (a reopened Safari refuses automation), no screen saver, no "quit unexpectedly" dialogs, and no window restoration when an app relaunches.
  - Build and sign `Outboard.app`, ask macOS for its permissions, and install its agent, `dev.outboard.agent` (below). The agent runs pueued (with the lanes), the virtual display and a prune loop (every 6 h).
  - Enable Safari automation (`sudo safaridriver --enable`), checked with a real session.
  - For agents working on the Mac itself: the agent skills (embedded in the binary, installed to `~/.outboard/skills` and linked into `~/.claude/skills` and `~/.codex/skills`), a local signing identity for apps built here, t3's Full Disk Access (a human step), and Screen Sharing (a human step). See [Working on the Mac itself](#working-on-the-mac-itself).
- **Virtual display.** A lid-closed or monitor-less Mac renders nothing, so GUI jobs (Safari, desktop apps) and screenshots come back black. Rather than require a dummy HDMI plug, setup compiles a small helper (`internal/host/assets/vdisplay.m`, about 100 lines) with the Xcode toolchain and the agent runs it. It creates a 1920×1080 display through the private `CGVirtualDisplay` API, the one DeskPad and BetterDisplay use.
  - With the lid closed, macOS treats the virtual display as external (clamshell mode). The built-in panel stays dark and the virtual display renders.
  - While the lid is closed, the helper holds a display-sleep assertion and wakes the display if something slept it. The idle screen lock (which starts after display sleep) therefore never triggers. With the lid open it holds nothing.
  - macOS only enters clamshell mode on a lid or display sleep/wake event. After a boot with the lid already closed, the built-in panel stays online and can stay lit behind the lid. When the helper sees that, it runs `pmset displaysleepnow` (at most once a minute), and its next tick wakes the virtual display. Observed after the 2026-11-30 reboot test; the manual sleep/wake cycle fixed it.
  - WindowServer keeps a removed virtual display around for a while, and a new one with the same identity fails until then. The helper removes its display cleanly on SIGTERM and falls back to a few spare serial numbers.
  - Two related requirements: a lid script that runs `pmset displaysleepnow` must skip while `outboard-display` runs, and the session must be unlocked. A locked session only shows GUI jobs the lock screen, and nothing unlocks it remotely, so setup asks for `sysadminctl -screenLock off` (a human step, since it needs the password). With auto-login on, the lock adds no protection anyway.
  - Doctor checks that the display is online and that the session is unlocked. A capture of the lock screen is reported as a warning, never as OK.
  - It is a private API, so a macOS update may break it. Doctor's real screenshot through the gui lane is what catches that. The fallback is a dummy plug.
- **Safari automation.** Setup runs `sudo safaridriver --enable`, which also ticks Develop → Allow Remote Automation. Safari keeps that setting in its sandboxed container, out of reach of `defaults`, so setup and doctor check it with a real WebDriver session opened from the gui lane. The gui lane (capacity 1) is what serializes Safari: it allows one automation session per user. outboard ships no Safari wrapper; the `webkit-safari` skill carries a curl + jq script that agents pass with `run --sh`.
- **`doctor`** is strictly read-only. Its side effects are two throwaway probes *through the gui lane*: a screenshot, which is tested for blankness, and a Safari session that is opened and closed. The screenshot is the only honest check of the Screen Recording grant and of display rendering when the lid is closed. Doctor also asks Outboard.app for its grants, through LaunchServices so that macOS checks the app's rather than the caller's.
- **`upgrade TOOL`** is the only way a pinned tool changes (`setup` never upgrades, `doctor` never changes anything). In order:
  1. Refuse unless every lane is idle and doctor (with its gui-lane probes) is green, so the smoke test can attribute what breaks.
  2. `brew upgrade` the one formula (cleanup stays off, so the old keg remains), or `npm i -g tool@latest`.
  3. Restart what runs it: pueued (the agent restarts it at once), the Simlock worker, or batt.
  4. Smoke test: run one job per lane, then doctor again. Any check whose status got worse is a regression.
  5. Only on success, pin. The binary embeds `manifests/versions.json`, so the host records the new pin in `state/pins.json`, an overlay that applies only while the embedded pin is still the version it replaced. `--manifest manifests/versions.json` patches the repo file in place, and once a release embeds the new pin the overlay entry goes inert.
  
  `--rollback` relinks the kept keg (or reinstalls the previous npm version) and drops the overlay entry. Xcode is out of scope: new versions go side by side via xcodes.
- **`prune`** first evicts idle copies past a maximum age (14 days by default), then evicts least recently used copies until a free-space floor is met (50 GB by default). Free space comes from `statfs`, not `du`. A locked copy is never touched; the lock is re-taken before deleting. Linux clients name the copies whose worktree they deleted, since the Mac can't see that. Prune also removes:
  - worktree records in the per-repo common repos, followed by `git gc`;
  - repos with no copies left, unless their cache (Expo dev clients) was used recently;
  - old job records and finished pueue tasks;
  - Mac binaries not installed recently.
- **`forward`** runs a dedicated, non-multiplexed `ssh -N -R` per set of ports, with `ExitOnForwardFailure`, keepalives, reconnect with backoff, and one JSON event per line. Fail-fast still applies at start: an offline Mac exits 69, and a port another worktree already holds is reported as such.

## macOS permissions and prompts

Rule: **one identity, one background item, ask once.** Everything a human must approve is asked for during setup, in one sitting, and nothing outboard does later makes macOS ask again: not upgrades, not releases, not rebuilds. Measured in [phase0](phase0.md) ("One identity for macOS permissions").

- **One identity.** macOS attributes privacy permissions (Screen Recording, Accessibility, Local Network, Automation) to the *responsible* process: the one launchd started, which every child inherits. So the only LaunchAgent is `~/.outboard/Outboard.app/Contents/MacOS/Outboard`, a small supervisor (`internal/host/assets/agent.m`, about 290 lines) that runs pueued, the virtual display and the prune loop from `~/.outboard/agent/services.json`. Every job is attributed to Outboard, whatever binary it runs and whatever its path.
  - Before this, the grant sat on pueued's keg path, and every `brew upgrade pueue` lost it (phase0, spike 2).
  - The supervisor restarts a service that exits, with backoff. On SIGHUP it restarts only the services whose entry changed, so a release restarts prune and leaves pueued and its jobs alone. `agent/<name>.pid` records each pid; `upgrade` restarts pueued by signalling it.
- **A stable signature.** Setup signs the app with a self-signed certificate kept in its own keychain, `~/.outboard-secrets/signing.keychain-db`, whose password sits next to it (0600). The keychain isn't in the search list. Setup creates both on first use, silently: the certificate needs no trust settings, and the key's partition list lets codesign use it without a keychain prompt. The grant's code requirement is then `identifier "dev.outboard.agent" and certificate leaf = H"…"`, which a rebuild keeps; an ad-hoc signature would pin the cdhash. Losing the keychain costs one re-grant.
- **One background item.** "Background Items Added" appears whenever launchd first sees a label. Outboard installs one label, with a plist whose content never changes: its program is the app's fixed path, plist keys are written in sorted order, and per-release paths live in `services.json`. Previously, three labels, and the prune agent's per-release binary path re-registered it on every release.
- **Ask once, with the switches ready.** `Outboard request` calls `CGRequestScreenCaptureAccess` and `AXIsProcessTrustedWithOptions(prompt)`, and `Outboard request-net` starts a Bonjour browse. That shows macOS's three prompts once, and lists Outboard (switched off) under Screen & System Audio Recording, Accessibility (macOS 27 calls it "Device Control and Data Access") and Local Network. The human only flips three switches; nothing to find with "+". `outboard setup --permissions` repeats the requests, opens each pane in turn, waits up to 10 minutes, and the same run moves pueued under the agent.
  - Accessibility drives UIs (agent-device, CGEvents); Local Network lets apps under test reach devices on the LAN (a speaker, a printer, a dev server on another machine).
  - macOS has no API to read the Local Network state (TN3179). `Outboard netstatus` opens a TCP connection to the LAN's router: without access it fails at once with `EHOSTUNREACH`, while the prompt is unanswered too. The Bonjour browse can't tell "allowed" from "not answered yet" (measured in [phase0](phase0.md)). The first probe ever would show the prompt, so doctor probes only after setup has asked.
  - Setup moves a legacy `dev.outboard.pueued` under the agent only once Outboard holds Screen Recording and the lanes are idle, so captures never stop working during the switch.
- **sudo instead of dialogs.** Safari automation (`safaridriver --enable`), developer mode (`DevToolsSecurity -enable`) and password-free Automation Mode (`automationmodetool`) would otherwise each be a password dialog mid-job.

| Prompt or notification | When it appears | How outboard handles it |
| --- | --- | --- |
| Screen Recording | first capture by an app without the grant | asked at setup for Outboard; kept across upgrades and rebuilds |
| Accessibility | first UI control | asked at setup, together with Screen Recording |
| Background Items Added | a new LaunchAgent label | one label, installed once, plist never rewritten |
| "App Background Activity: Outboard can run in the background" | each rebuild of Outboard.app (only when `agent.m` or its Info.plist change) | **open.** backgroundtaskmanagementd ignores `AssociatedBundleIdentifiers` for an executable without a Team ID, so a new binary is a new item and one notification. A banner, not a dialog, and nothing waits on it. Signing Outboard.app with an Apple Development certificate (which has a Team ID) should end it; not tried. |
| Developer Tools Access (password) | debugger or test host attaches | `DevToolsSecurity -enable` at setup |
| Automation Mode (password) | macOS UI tests start | `automationmodetool enable-automationmode-without-authentication` at setup |
| Safari "Allow Remote Automation" | first WebDriver session | `safaridriver --enable` at setup |
| Safari reopened at login (not a prompt, but it refuses automation) | every reboot with Safari open | reopen-at-login off (setup); the probe and `safari.sh` quit a Safari without `--automation` first |
| Keychain "codesign wants to use key" | signing with a keychain key | key partition list set when the key is created |
| Screen Recording "continue to allow?" | periodic re-confirmation (macOS 15+) | **open.** Only MDM can turn it off; its state file is unreadable even to root. Doctor's real capture would catch a capture it blocks. |
| Local Network | first connection to a LAN address | asked at setup for Outboard, with the other two; jobs and the apps they start inherit it |
| A permission prompt for "t3" | an agent session on the Mac itself touches a protected resource | Full Disk Access for t3 at setup (a human step) stops the file prompts; screen, UI and LAN work goes through the gui lane, which runs as Outboard |
| A prompt for an app under test | the app is opened like a user would (LaunchServices), so it is its own identity | the gui lane starts apps by their executable, so they inherit Outboard's grants; for a human's own tries, `outboard mac sign` keeps the app's grants across rebuilds |
| Any dialog left on screen | something asked while nobody watched | `outboard prompts` (and doctor) lists each with its System Settings switch; `--dismiss` closes them |
| Automation ("control System Events") | first Apple Event to an app | **open.** Per target app, so it can't be asked in advance; use Accessibility (CGEvent) instead of System Events. |
| Background Items Added for Simlock | `simlock daemon install`, and node upgrades | **open**, reported upstream ([simlock#2008](https://github.com/callstackincubator/simlock/issues/2008)). Simlock's plist points at a versioned node path under mise, so each node upgrade is a new item. |

Unattended, a missing grant shows its prompt on the Mac's screen, where nobody sees it. macOS draws them from `UserNotificationCenter` (most privacy prompts, Local Network included) and `universalAccessAuthWarn` (Accessibility), and quitting that process dismisses them. `outboard prompts` does exactly that with `--dismiss`; see below. Dev roots under `/tmp` get their own bundle id (`dev.outboard.agent.<hash>`), never touch the live grants, and use none: LaunchServices won't resolve an app in `/tmp`, so System Settings can't list it.

## Working on the Mac itself

T3 Code also runs on the Mac, and agents there build and test native macOS apps directly, without a Linux client. The first such project (a menu bar app, December 2026) built fine, but testing it was painful: permission dialogs piled up on screen, and neither the agents nor the human over Screen Sharing could click them. The rules below come from that.

- **Permission dialogs can't be clicked remotely, by design.** macOS ignores synthetic input on its consent dialogs: automation (CGEvents, XCUITest reports the button as not hittable) and remote control alike. That includes Apple's Screen Sharing and third-party tools (RustDesk, TeamViewer, AnyDesk), which all inject input the same way; TeamViewer documents it. Only a person at the Mac, or a hardware KVM over IP (a real USB keyboard and mouse to macOS), can click them. MDM could pre-approve some services, but not Screen Recording or Local Network. So outboard avoids the dialogs, and when one appears anyway, it points at the System Settings switch, which does accept remote clicks.
- **The identity problem.** T3 Code runs as a LaunchAgent (`com.t3tools.t3code.service`), so macOS attributes every agent session on this Mac, and every tool it starts, to "t3". In the first project that meant dialogs for t3 about Downloads, Apple Music, Device Control and Full Disk Access. Its binary is Developer ID signed (identifier `t3`), so grants to t3 survive T3 updates.
  - **Files:** setup asks the human to give t3 Full Disk Access once (`t3-access`, checked only from a T3 session, since only then is t3 the process macOS asks about). That ends the Files & Folders dialogs. It is a broad grant, acceptable on this dedicated agent account with the personal disk never mounted.
  - **Screen, UI and LAN:** these stay with Outboard. Local sessions use the gui lane like Linux clients (local mode: `outboard run --lane gui --host -- …`, about 1 s per job), so that work runs as Outboard, already granted, and one GUI job runs at a time.
- **Apps under test inherit Outboard's grants.** A process started by its executable has its parent's responsible process; a bundle opened through LaunchServices is its own. `app-shot.sh` (macos-app skill) therefore starts a bundle's executable directly. The app gets Screen Recording, Accessibility (event taps included) and Local Network without a prompt and without a re-grant after each rebuild. Sandboxed apps refuse that and go through LaunchServices; so does `LAUNCH=open`, for testing the app's own permission onboarding. What depends on the app's own identity (its permission onboarding, `SMAppService` login items, notifications) still needs a real launch, which is a human's final check.
- **UI driving.** agent-device run from the gui lane drives macOS apps, menu bar extras included, as Outboard (measured below). Run from a T3 session directly, it triggered a Device Control dialog for t3.
- **`outboard prompts`.** Outboard.app lists the windows of the processes that draw these dialogs (`UserNotificationCenter`, `universalAccessAuthWarn`, `SecurityAgent`, `CoreServicesUIAgent`, …, plus any system process's window at the modal panel level). It reads their text through Accessibility, and with `--shots` it captures each one. outboard classifies the text (Local Network, Files & Folders, Media & Apple Music, …) and names the switch under Privacy & Security that settles it. `--open` opens that pane on the Mac, and `--dismiss` quits the drawing process, which closes the dialog unanswered. Doctor warns while any is on screen. Bounds from CoreGraphics include the dialog's shadow, so AX windows are matched by their centre.
- **Stable signatures for apps built here: `outboard mac sign APP`.** Xcode without an Apple ID signs ad-hoc, and an ad-hoc designated requirement pins the build's cdhash, so every rebuild loses the app's grants. `mac sign` re-signs the bundle with "outboard dev signing", a second self-signed identity in its own keychain (`~/.outboard-secrets/dev-signing.keychain-db`), separate from Outboard's so nothing an agent signs can pass for Outboard. Nested code is signed inside-out, keeping identifiers, entitlements and the hardened-runtime flag. The requirement becomes `identifier "<bundle id>" and certificate leaf = H"…"`, which rebuilds keep. A local certificate has no Team ID, so under hardened runtime, library validation would reject every embedded framework (ad-hoc too). When there is nested code, `mac sign` adds `com.apple.security.cs.disable-library-validation` to the app: acceptable for a dev build, never for a release. Apps signed with an Apple Development certificate don't need any of this.
- **Screen Sharing for the human** is a setup step (`screen-sharing`): switched on in System Settings, because enabling it from the command line gave no usable access on macOS 27. Connect in Standard mode. High Performance mode adds a display and rescales the screen, which moved every target an agent was clicking during the first project (likely cause, not isolated).

## Desktop apps and Cargo

- **Cargo builds** go through xcslot too (`CARGO_TARGET_DIR=$OUTBOARD_REPO_CACHE/cargo-target xcslot run -- cargo build`). A new Linux worktree gives every file a new mtime, which rsync carries over, and Cargo's mtime fingerprints then recompile every workspace crate. xcslot's slot only rewrites files whose content changed. The target directory lives in the per-repo cache, so the gui lane knows where the binary is. Measured in [phase0](phase0.md): 38 s vs 7 s for a fresh worktree of a GPUI app. Job PATH includes rustup's proxies, so `rust-toolchain.toml` is honoured.
- **Launching and capturing** a desktop app happens in one gui-lane job: launch, wait for a window owned by the PID, `screencapture -l <window>`, check for blankness, quit. The script ships with the `macos-app` skill and uses only macOS built-ins. Peekaboo was evaluated and not adopted (phase0).

## Simulators

Simlock owns every simulator (decided in [phase0](phase0.md), spike 1). It enforces the memory budget (`maxRunning: 2`), and agents reach it through T3's Simlock device host. outboard neither boots nor leases simulators. Its only part is to install and launch Mac-built apps into a leased simulator, via `simctl --set "$OUTBOARD_SIM_SET"` in the gui lane, so no `.app` ever travels to Linux.
