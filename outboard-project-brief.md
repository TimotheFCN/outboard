# Project Brief: `outboard`

**An opinionated, open-source toolbox that turns one spare Mac you already own into a reliable, shared build and test host for AI coding agents working from Linux.**

---

## The Problem

Developers who work heavily with AI coding agents often keep their code, editors, and agent environments on Linux (across several servers and laptops), while owning a single spare Mac. Even when Android, web, and backend work stay comfortably on Linux, real Apple hardware is still required for:

- **Native iOS apps:** compiling, checking, testing, and running builds on iOS Simulators.
- **Expo apps:** live development against Linux dev servers, plus native iOS dev-client builds when native dependencies or toolchains change.
- **Native macOS desktop apps (such as GPUI apps):** compiling, launching, and visually verifying apps on macOS.
- **Real macOS WebKit and Safari verification:** catching Safari- and Apple-WebKit-specific issues that Linux browsers cannot reproduce.
- **Isolated macOS VMs (post-v1):** clean macOS desktop environments for computer-use agents.

While individual tools now exist for many of these pieces—simulator pooling, warm build caching, job queuing, macOS GUI inspection, and macOS VMs—three real problems remain:

1. **Assembling and operating the stack safely on one Mac is painful:** Wiring together young, fast-moving tools on a single 24 GB Mac, preventing them from fighting over simulators or memory, keeping versions predictable across macOS/Xcode releases, and surviving headless server quirks (reboots, display rendering, battery wear, disk growth) is brittle and tedious.
2. **Parallel Linux agents still lack clean remote Mac execution:** Agents work across multiple Linux hosts and parallel git worktrees. Naive remote scripts collide on workspaces, lose incremental build caches, fail on long builds or disconnects, or thrash memory.
3. **Existing Linux workflows should stay untouched:** Users want to keep working across all their Linux environments (especially T3 Code) and have iOS simulators and Mac builds feel as natural as working locally, without buying extra hardware or babysitting the Mac.

### Why Not Extend an Existing Bridge (e.g., `macsim`)?
Existing lightweight Linux-to-Mac bridges such as `macsim` are built around a single-worktree, single-simulator iOS workflow and bundle their own simulator streaming and proxy layer—which overlaps with T3 Code's built-in device layer and lacks multi-worktree concurrency, job queuing, and non-iOS Mac workloads (such as GPUI desktop apps). `outboard` starts from a narrower, composable core instead of inheriting those assumptions.

---

## Core Philosophy & The Thinness Rule

1. **Made for agents, effortless for humans:** Agents are the day-to-day users. The human sets up and verifies the Mac once—pausing cleanly for unavoidable Apple steps—and rarely touches it again.
2. **Transport-only core + skills, zero tool wrapping:** `outboard` owns only the cross-machine transport, workspace mapping, work lanes, job lifecycle, artifact/patch retrieval, and host setup/diagnostics. Agents invoke the underlying Mac tools directly through `outboard` via curated skills. **The thinness test: when an upstream tool adds a feature, `outboard` needs no change.**
3. **Replaceable components, not a fragile distribution:** Upstream tools in this space are young and evolving quickly. `outboard` keeps loose boundaries around each composed tool so any component can be swapped or dropped cleanly, lets self-managing tools (such as T3 Code's own device helpers) manage themselves, and pins the rest explicitly.
4. **Honest ownership & security:** Every scarce resource (simulators, heavy builds, GUI focus) has a single clear owner, and agent jobs run without access to personal Apple credentials or the rest of your private network.

---

## What We Want to Build (v1)

### 1. Narrow Cross-Machine Execution Layer
The minimal glue bridging any `(Linux host, worktree)` to the Mac:
- **Worktree-aware sync & warm incremental builds:** map each Linux worktree cleanly without collisions, preserving incremental build caches across fresh worktrees (composing or adopting fixed-slot caching) and respecting ignore rules so secrets are never synced by default.
- **Disconnect-safe execution with named work lanes:** run arbitrary Mac commands asynchronously with inspection, waiting, cancellation, and exit codes—separating heavy builds, quick tasks, and single-slot Safari runs so fast jobs never queue behind long builds, and supporting per-project Xcode version selection.
- **Deliberate artifact & change retrieval:** keep build outputs on the Mac by default, fetch artifacts back to Linux only when required (determined by the chosen simulator host model), and return Mac-only generated source changes safely as conflict-checked patches (leaving Linux-capable Swift formatting on Linux).

### 2. Opinionated Host Setup, Update Policy & Diagnostics
Everything needed to turn a spare Mac into a predictable 24/7 server without becoming a heavy distribution:
- **Setup & pinning:** configure the Mac's 24/7 host settings and install/pin the chosen supporting tools with clear pauses for unavoidable human steps—never conflicting with tools that self-manage.
- **Explicit update policy:** disable unattended macOS and App Store Xcode updates (which reboot the host or break builds mid-run). `doctor` is strictly read-only and never auto-upgrades; upgrades happen only through an explicit update step followed by a smoke test, and Xcode versions are installed side-by-side so projects pin their version.
- **macOS headless `doctor` & pruning:** check pre-login network reachability, unattended reboot recovery, FileVault vs. auto-login, lid-closed display rendering, laptop battery charge protection, graphical session readiness, memory pressure, disk usage, and tool health; provide explicit cleanup/pruning and fail fast when the Mac is offline so agents don't retry blindly.

### 3. Curated Agent Skills & T3 Code Onboarding
Teach agents how to combine `outboard` and the underlying Mac tools without coupling `outboard`'s core to any orchestrator:
- **Native iOS & Expo:** build native iOS targets on the Mac, hand off builds according to the chosen simulator owner, cache Expo native dev-client builds keyed by **native fingerprint + Xcode version + build configuration + simulator architecture** (invalidating on Xcode changes), and give each worktree its own Metro port with an explicit dev-client URL.
- **Remote Mac builds:** offload Apple-toolchain builds and tests cleanly through the heavy/light lanes, ensuring tests that require a simulator respect the simulator owner's leasing and capacity rules.
- **Native macOS desktop apps (including GPUI):** build, launch, and visually verify desktop apps in the Mac's graphical session.
- **WebKit & real Safari verification:** use Linux WebKit for fast general checks, and offload macOS-specific WebKit and single-slot real Safari checks to the Mac.
- **T3 Code onboarding doc:** concise setup instructions so every Linux T3 Code environment connects to the Mac once and treats iOS simulators as local.

---

## Single Simulator Owner (Pre-Design Validation Gate)

**Rule: Only one system owns simulators on the Mac.** Never install a second simulator daemon alongside T3 Code's own managed helpers.

Before finalizing the design, run a **1-day real-Mac test with two parallel agents** to choose between T3 Code's two self-hosted remote simulator modes:
- **T3 SSH device host:** T3 self-manages its own simulator tools; `outboard` installs nothing simulator-related; app installs happen locally on the Mac (no `.app` transfer back to Linux); trade-off is no formal multi-agent lease isolation.
- **Simlock pool (currently alpha in T3):** Provides real per-agent leases and wipe-on-release; requires fetching `.app` builds back to Linux to install through T3; any test job needing a simulator must also take a lease rather than launching unmanaged simulators directly.

Artifact transfer rules and setup scope follow directly from this choice.

---

## Planned Post-v1 (Keep Room For It)

- **Real macOS VMs & Computer Use:** Isolated macOS virtual machines for full desktop automation. Left out of v1, with one architectural rule decided up front so VMs fit later without redesign: **a running macOS VM occupies the heavy lane** (off by default, mutually exclusive with heavy host builds on a 24 GB Mac).

---

## Explicit Non-Goals (v1)

- **Code signing, physical iOS devices, and App Store distribution:** Simulator builds and ad-hoc local macOS builds only.
- **Wrapping upstream tool flags or rebuilding dedicated tools:** No custom simulator pool or streamer, no custom job-queue daemon, no custom browser-automation proxy, and no custom VM orchestrator.
- **Self-hosted CI runner orchestration** (e.g., GitHub Actions runners).
- **Multi-Mac fleet orchestration** or **multi-tenant untrusted isolation**.
- **Android builds and emulators** (handled directly on Linux).

---

## Account, Security & Hardware Realities

- **Account separation:**
  - **Dedicated unprivileged agent account = the auto-login GUI account.** Simulators, macOS screen/accessibility permissions, and Safari automation are per-user and require a logged-in graphical session; both T3 Code and `outboard` connect as this same account so they share the same simulator set.
  - **Separate admin account** holds the Apple ID used for Xcode downloads and one-time privileged setup.
- **Secret & network hygiene:**
  - **No synced secrets by default:** ignored files (such as `.env`) stay on Linux unless explicitly opted in.
  - **Restricted network pivot:** private-network access rules restrict the Mac to accepting connections from authorized Linux nodes and prevent it from pivoting across the rest of the private network (e.g., tailnet). Isolating the Mac from the local LAN (router, NAS, other LAN hosts) requires a separate network segment or host firewall rules.
  - **Unattended reboot trade-off:** unattended recovery after a power loss requires disk encryption (FileVault) to be off on the agent volume—an accepted trade-off on a dedicated, personal-data-free Mac, mitigated by short-lived network keys, strict access rules, and keeping Apple IDs off the agent account.
- **24 GB RAM & independent limiters:** Job lanes, build-slot limits, and simulator pool caps are independent limiters (simulators opened from T3's Device panel bypass `outboard`'s queue). Realistic envelope: **one heavy build + 1–2 iOS simulators** alongside lightweight tasks and a single shared GUI-focus lane for Safari and desktop visual checks (or one VM in the heavy lane post-v1), backed by memory-pressure checks.
- **Target host realities:** Single spare Apple Silicon Mac (e.g., M4 Pro, 24 GB RAM) running 24/7—accounting for Apple Silicon external-boot trade-offs vs. a dedicated volume/user, pre-login network reachability, lid-closed display rendering, battery charge limiting, and rapid disk growth from Xcode/runtimes/caches.

---

## Success Criteria

`outboard` succeeds when a developer with multiple Linux T3 Code environments and one spare Mac can:

1. **Set up and verify the Mac once** with minimal manual effort, and recover unattended from a cold reboot to a green health check in **under 3 minutes**.
2. **Build and run a native iOS app** (such as Dossard Club) from a Linux T3 Code thread—with fresh-worktree incremental rebuilds completing in **under 15 seconds** once warm—and interact with it transparently in T3 Code's Device panel while a second Linux environment uses the Mac concurrently without collisions.
3. **Develop an Expo app** from Linux with live reload on a Mac iOS simulator, reusing cached native dev-client builds across worktrees whenever the native fingerprint and toolchain match.
4. **Build, launch, and visually verify a native macOS app** (such as a GPUI app) from a Linux repo without blank/black captures.
5. **Verify web apps in macOS WebKit and real Safari** without manual Mac intervention or colliding GUI sessions.
6. **Operate cleanly over weeks** with explicit, smoke-tested upgrades, automated disk pruning, safe secret/network boundaries, and clear fail-fast behavior whenever the Mac is offline.
