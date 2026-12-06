# Technical Brief: `outboard`

Companion to [outboard-project-brief.md](./outboard-project-brief.md). This document sets the technical direction, component boundaries, invariants, and validation phases for building `outboard`.

**Guiding intent:** Keep the architecture broad and adaptable. The constraints and invariants below are firm; exact file formats, internal package layout, flag names, and integration mechanics should be adjusted based on what you observe on the real Mac.

---

## 1. Architecture & Stack

### Core Shape
- **Single static Go binary** cross-compiled for Linux (`amd64`/`arm64`) and macOS (`arm64`). Keep dependencies minimal and stdlib-heavy so the codebase stays small, boring, and easy to maintain.
- **No custom Mac daemon, no MCP server, no HTTP API server.**
  - Linux agents invoke the `outboard` CLI (with machine-readable `--json` output) guided by `SKILL.md` files.
  - Transport and authentication are plain **SSH** (with connection multiplexing) over the private network—zero custom auth, TLS, or pairing protocols.
  - Job queueing, persistence across disconnects, logs, cancellation, and concurrency lanes are delegated to **`pueue`** running as a user `LaunchAgent` inside the Mac's logged-in Aqua GUI session.

### The Thinness Boundary
`outboard` is a **transport and lifecycle layer**, not a wrapper over Apple or agent tools. Its conceptual command surface is small:

- **Host operations:** `setup`, `doctor`, `prune`, `status`
- **Workspace & execution:** `sync`, `run` (accepting a lane and arbitrary command)
- **Async job control:** `jobs`, `logs`, `wait`, `cancel`
- **Retrieval:** `pull` (explicit artifact fetch or conflict-checked patch)
- *(Optional, decided in Phase 0)* **Port forwarding:** `forward` for long-lived Expo Metro reverse tunnels, if not handled directly via `ssh -R` in the Expo skill.

**Rule:** Never re-expose or mirror upstream tool flags (`xcodebuild`, `xcslot`, `peekaboo`, `simlock`, `playwright`, etc.). Skills teach agents to invoke those tools directly through `outboard run`. When an upstream tool adds a feature, `outboard` should need zero code changes.

---

## 2. Composed Stack & Ownership

Compose dedicated tools behind thin seams so young upstream projects can be swapped or dropped without rewriting `outboard`:

| Responsibility | Composed Tool / Approach | Ownership & Seam |
| --- | --- | --- |
| **Job queue & lanes** | **`pueue`** (`pueued` as a user `LaunchAgent` in the Aqua GUI session) | Owns job persistence, disconnect survival, logs, wait/cancel, and named groups: **`heavy=1`**, **`light=4`**, **`gui=1`** (shared single-owner lane for real Safari *and* Peekaboo/GPUI GUI checks). |
| **Warm build caching** | **`xcslot`** (MIT) for Xcode/Swift; test shared **`CARGO_TARGET_DIR`** per repo for Cargo/GPUI before building any custom slot pool | Keep a thin seam around the slot layer. If shared `CARGO_TARGET_DIR` keeps GPUI/dependency rebuilds fast enough, avoid writing a custom Rust slot manager entirely. |
| **iOS Simulators** | **Single owner** — chosen in Phase 0: either **T3 Code SSH device host** *or* **Simlock pool** | Never run two simulator owners side by side. With T3 SSH host, T3 self-manages its tools and `outboard` installs nothing simulator-related. With Simlock, `outboard` sets up Simlock (`maxRunning: 2`, warm pool off, HTTPS via `tailscale serve`) and leaves simulator lifecycle to Simlock/T3. |
| **macOS GUI checks (GPUI)** | **`Peekaboo`** (or native window capture) in the **`gui`** lane | Invoked directly through `outboard run --lane gui` via skill. |
| **WebKit & Safari** | Linux Playwright WebKit for fast checks; project-pinned macOS Playwright on demand via `outboard run`; host `safaridriver` serialized in the **`gui`** lane | No persistent global Playwright `run-server` (version pinning breaks across repos) and no custom Safari proxy in v1. |
| **Host packages & 24/7 hygiene** | Declarative `Brewfile`, **`xcodes`** (side-by-side Xcode versions selected via `DEVELOPER_DIR`), Homebrew **`rsync`**, **`batt`** (charge limit), system-daemon **`tailscaled`** | Self-managed tools (like T3's device helpers) stay self-managed; everything else—especially TCC-holding binaries like `pueue`—is pinned in one manifest. |
| **macOS VMs (Post-v1)** | **`Lume` + `Cua`** (opt-in, loopback-only) | Deferred from v1. Reserved rule: **a running VM claims the `heavy` lane** so VMs and heavy host builds stay mutually exclusive on 24 GB RAM. |

---

## 3. Non-Negotiable Technical Invariants & Known Traps

Adjust implementation details as needed, but preserve these invariants:

### Workspaces, Sync, Slots & Locks
- **Clear layering between sync and slots:**
  - `outboard` owns a **per-worktree copy** on the Mac, keyed by `(persistent client ID, canonical worktree path)` (never `remote + branch`), holding a **single-writer lock** from sync start until the async job finishes, cancels, or crashes (and cleared on reboot).
  - For Xcode/Swift, **`xcslot`** reads from that per-worktree copy and handles slot allocation, locking, and content-only writes preserving mtimes—meaning the Linux-to-copy `rsync` can stay fast without checksumming the entire repo on every sync.
  - For Cargo/GPUI, validate shared `CARGO_TARGET_DIR` per repo (which Cargo locks itself) against a fixed slot in Phase 0.
- **Version handshake across hosts:** Multiple Linux machines may run different `outboard` versions. Perform a version handshake on connect and ensure a matching Mac-side binary/protocol version is used so mismatched lock or sync logic can never corrupt workspaces.
- **Sync hygiene:**
  - Respect Git ignore rules by default so secrets (`.env`, keys) are never synced unless explicitly opted in.
  - Handle tracked file deletions, submodules, escaping symlinks, and explicit Homebrew `rsync` / remote binary paths (non-interactive SSH uses a minimal `PATH` where `/usr/bin/rsync` is `openrsync`).
  - Consider placing Mac workspaces on a **case-sensitive APFS volume** to eliminate Linux/macOS case-collision bugs (validate Xcode, CocoaPods, and Cargo compatibility in Phase 0).
  - Compute **Expo fingerprints (`@expo/fingerprint`) on Linux** (where the real `.git` lives) and pass the cache key as metadata, removing the main reason to need git metadata on the Mac.

### `pueue` Execution, Secrets, TCC & Patches
- **Never rely on `pueue` env inheritance for PATH or secrets:**
  - `pueue` captures the *caller's* environment (the minimal non-interactive SSH env, not the LaunchAgent's) and **persists it in its on-disk state file**.
  - Therefore, every Mac-side job runs through a small `outboard` exec wrapper that builds a clean, curated environment (`PATH`, `DEVELOPER_DIR`, lane metadata)—GUI access still works because `pueued` itself runs in the Aqua session.
  - Pass per-job secrets via a short-lived **`0600` file** that the exec wrapper reads and unlinks immediately—never through `pueue add` env vars or command-line argv.
- **TCC permissions break silently on upgrade:** macOS credits Screen Recording and Accessibility grants to the launching parent (`pueued`), tied to the exact ad-hoc-signed binary build. Pin `pueue` (and any other TCC-holding binary), warn during explicit upgrades that re-granting may be needed, and have **`doctor` take a real test screenshot and verify it is not blank** (rather than only querying permission status).
- **Disconnect survival & wait states:** SSH disconnects and agent tool timeouts must not kill active builds. `wait` supports bounded polling with distinct machine-readable states (`running`, `queued`, and reserved `queued_behind_vm` for post-v1). Cancel terminates the full process group and releases the workspace lock.
- **Artifact & patch flow:** Keep artifacts on the Mac by default; fetch to Linux only when requested (or required by the chosen simulator owner). Compute patches from the directory where the build actually ran (e.g., the `xcslot` slot) against the synced base snapshot, and apply on Linux with a 3-way conflict check that refuses on conflict.
- **Fail fast offline:** If the Mac is unreachable or asleep, return immediately with a clear error telling agents not to retry.

### Host, Accounts, Network & Pruning
- **Two-account split:**
  - The **dedicated unprivileged agent account IS the auto-login GUI user** (simulators, TCC grants, and Safari automation are per-user and require that session). Both T3 Code and `outboard` connect as this same account.
  - A **separate admin account** holds the Apple ID for Xcode downloads and one-time privileged steps (e.g., `safaridriver --enable`).
- **FileVault decision:** Unattended recovery from a power cut requires **FileVault off** on the agent volume. Document this explicitly as an accepted decision (no personal data or Apple ID on the agent account), mitigated by short-lived Tailscale node keys and strict ACL tags.
- **Honest network boundary:** Tailscale ACLs prevent the Mac from pivoting across the **tailnet**, not across the local LAN (router, NAS, other LAN devices). If LAN isolation is required, place the Mac on an isolated network segment or apply outbound macOS firewall rules.
- **Update policy:** Disable automatic macOS and App Store Xcode updates. Keep `doctor` strictly read-only; run upgrades only via an explicit command followed by a smoke test.
- **Pruning trigger & rules:** Trigger pruning on a free-space floor when jobs are accepted and/or via a periodic `launchd` timer. Because the Mac cannot observe deleted Linux worktrees, evict workspaces by last-used age while **never** deleting locked workspaces/slots or still-referenced Expo dev-client builds. Check real free disk space rather than logical `du` totals.
- **Independent limiters:** `pueue` lanes, `xcslot`'s cap, and the simulator pool enforce limits independently (T3's Device panel bypasses `pueue`). Keep `heavy=1` matched to `xcslot`'s cap, cap simulators at the pool (`maxRunning: 2`, warm pool off if using Simlock), and check live memory pressure in `doctor` as a backstop.

---

## 4. Suggested Repository Shape

Keep the layout flat and easy to navigate:
- `cmd/outboard/` — CLI entrypoint (Linux client + Mac-side exec/lock/setup helpers)
- `internal/` — small focused packages (`sync`, `locks`, `jobs`/pueue client, `pull`, `setup`, `doctor`, `prune`)
- `manifests/` — pinned `Brewfile` and non-self-managed tool versions
- `skills/` — concise Agent Skills (`SKILL.md` folders):
  - `ios-expo` (native builds, simulator handoff, Linux-computed Expo cache key `fingerprint + Xcode + config + arch`, per-worktree Metro ports)
  - `mac-build` (offloading Xcode/Swift/macOS tasks, `DEVELOPER_DIR`, patches)
  - `macos-gpui` (building, launching, and visually verifying GPUI apps via Peekaboo in the `gui` lane)
  - `webkit-safari` (Linux WebKit → macOS WebKit → `gui`-lane real Safari → iOS Safari in a Simlock simulator)
- `docs/t3-code.md` — concise T3 Code onboarding and device-host setup

---

## 5. Phased Plan (Validate Real Seams First)

### Phase 0: Real-Mac Validation Spikes (Before Writing Core Code)
De-risk the unknowns directly on the target Mac before writing glue code:
1. **Simulator owner test (1 day, 2 parallel Linux T3 environments):** Compare **T3 SSH device host** vs. **Simlock pool** (behind `tailscale serve` HTTPS) for streaming, input, `.app` installation, parallel contention, and cold-reboot recovery. Lock the single simulator owner here.
2. **Aqua `pueued`, env, secrets & TCC test:** Verify (a) the Mac-side exec wrapper supplies a curated `PATH`/`DEVELOPER_DIR`, (b) a secret passed by `0600` file is absent from `pueue`'s persisted state, (c) whether TCC grants survive a `pueue` upgrade (or confirm re-grant requirement), and (d) a test screenshot via `pueued` is non-blank after a cold reboot.
3. **Warm builds & filesystem test:** Benchmark `xcslot` reading from a per-worktree copy on a real iOS project; benchmark shared `CARGO_TARGET_DIR` vs. fixed slot on a GPUI Rust repo (record timings); optionally test a case-sensitive APFS volume with Xcode, CocoaPods, and Cargo.
4. **Expo Metro & ACL check:** Compare reverse SSH tunnel (`-R`) against a Tailscale ACL exception for two parallel worktree Metro ports, and decide whether a long-running `outboard forward` command or `ssh -R` in the Expo skill keeps the tunnel alive.

### Phase 1: Core Transport & Execution
Build `sync`, `run`, `jobs`, `logs`, `wait`, `cancel`, `pull`, `status` (and `forward` if chosen in Spike 4) with version handshake, per-worktree locking, curated Mac-side exec wrapper, `0600` secret file passing, and offline fail-fast.
- **Exit gate:** Two Linux T3 environments concurrently run iOS and GPUI builds without collisions; warm fresh-worktree incremental rebuild completes in **< 15 s** (iOS) / **< 20 s** (GPUI); builds survive SSH disconnect; artifacts fetch cleanly and patches refuse on conflict; offline Mac fails fast.

### Phase 2: `setup`, `doctor`, and `prune`
Implement declarative setup for the unprivileged auto-login GUI account, pinned tool manifest, read-only `doctor` (including real non-blank screenshot verification, memory pressure, disk floor, and tool/version checks), explicit smoke-tested upgrades, and free-space-triggered / scheduled pruning.
- **Exit gate:** Clean Mac reaches working state with minimal manual steps, recovers from a cold reboot to a green `doctor` in **< 3 min**, and prunes old unlocked workspaces without touching locked slots or active Expo dev clients.

### Phase 3: Skills & T3 Onboarding
Author and dogfood the four `SKILL.md` skills and `docs/t3-code.md` against real Dossard Club (native iOS), Expo, GPUI, and Safari/WebKit workflows.

### Phase 4 (Post-v1): Real macOS VMs
Add optional `Lume`/`Cua` setup, `doctor` checks, and a computer-use skill, enforcing that a running VM occupies the `heavy` lane (and surfaces `queued_behind_vm` in `wait`).

---

## 6. Developing Safely on the Target Mac

- **Isolate dev from prod:** Use separate state directories, `pueue` profiles/sockets, and workspace roots when developing `outboard` on the live Mac so tests never disrupt active T3 or agent sessions.
- **Fake by default:** Unit tests run against fake SSH/`pueue`/filesystem boundaries by default; real-Mac integration tests are opt-in and clean up after themselves.
- **Protect personal storage:** Never touch or mount the Mac's internal personal drive if operating from a separate boot volume.
