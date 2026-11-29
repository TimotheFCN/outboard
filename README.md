<img src="assets/icon.svg" width="64" height="64" alt="">

# Outboard

Turn one spare Mac into a shared build and test host for AI coding agents that live on Linux.

`outboard` is a thin layer. It handles the transport, a per-worktree copy on the Mac, work lanes, the job lifecycle, and fetching results back. Queueing is delegated to [pueue](https://github.com/Nukesor/pueue), auth to plain SSH, and the real work to the Apple tools themselves, which agents call directly. When an upstream tool gains a feature, outboard needs no change.

Background: [project brief](outboard-project-brief.md) · [technical brief](outboard-technical-brief.md) · [architecture & decisions](docs/architecture.md) · [Phase 0 log](docs/phase0.md)

## Status

Phase 1 core (sync, run, jobs, logs, wait, cancel, pull, status) works end to end on the target Mac through the local transport (`make e2e`). Still open: the Phase 0 spikes that need Xcode and the Linux hosts, plus `setup`/`doctor`/`prune` (Phase 2) and the remaining skills (Phase 3).

## Usage (from a Linux worktree)

```sh
outboard --json run --lane heavy -- xcodebuild -scheme App build   # sync + queue, returns a job
outboard --json wait j2611291732598a49a4 --timeout 10m            # 0 ok · 1 failed · 3 still running
outboard logs j2611291732598a49a4 --tail 200
outboard pull build/App.app ./out                                 # artifacts only on request
outboard pull --patch                                             # 3-way merge Mac-generated sources
outboard status
```

Lanes: `heavy` (1), `light` (4), `gui` (1). Exit codes: `69` means the Mac is unreachable (don't retry) and `75` means the worktree is busy. See [skills/mac-build](skills/mac-build/SKILL.md) for the agent-facing guide.

Configuration: `~/.config/outboard/config.json` → `{"host": "agent@codebox-macbook"}`. Per repo, `.outboard.json` → `{"xcode": "26.1", "include": [".env.ios"], "exclude": ["big-assets/"], "lane": "heavy"}`.

## Development

```sh
make test     # unit tests (run anywhere)
make e2e      # real Mac side on this Mac, isolated OUTBOARD_HOME + its own pueued
make dist     # linux-amd64, linux-arm64 (+ bundled outboard-darwin-arm64), darwin-arm64
```
