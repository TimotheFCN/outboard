# Outboard

One Mac, shared by many coding agents, without them getting in each other's way. A companion to [T3 Code](https://t3.codes); it also works without it.

Agents reach the Mac in three ways, and Outboard serves all three:

- a T3 Code thread **on the Mac**;
- an agent **on another machine** that runs a command there: `outboard run -- swift test`;
- an agent on another machine that **gives a task to an agent on the Mac**, through T3 Code.

They use the normal tools: `xcodebuild`, `swift`, `cargo`, `simctl`, `agent-device`. Outboard adds only what macOS and T3 Code lack:

- **`outboard setup`** turns a fresh Mac into one that is ready for agents, and later repairs and updates it.
- **`Outboard.app`** holds macOS's permissions for everything agents run, so permission dialogs don't stop them. It also provides a screen when the lid is closed.
- **A copy of your worktree on the Mac**, updated in about a second at each `outboard run`. Builds in it stay incremental, for a new worktree too.
- **Sharing**: work starts at once and runs side by side. Only two things ever wait: what needs the one real screen, and new builds when memory is nearly out.

## Set up a Mac

1. On the Mac: System Settings → General → Sharing → **Remote Login: on**.
2. On your machine, with [Go](https://go.dev) installed:
   ```sh
   make install
   outboard setup USER@MAC --password-file FILE   # the password of the Mac's user, needed once
   ```
3. Setup prints what only a person can do: install Xcode (an Apple ID), sign in to Tailscale and the agents, allow Outboard's permissions. Do it, over Screen Sharing if you like, and run `outboard setup` again until it says "The Mac is ready." That last run builds an iOS app, starts it in a simulator, opens a page in Safari and has a T3 Code thread look at the screen.

Run `outboard setup` again whenever something is off, or after `make install` brought a new version. It changes only what isn't right. `--check` only looks.

The Mac is meant for agents alone: setup turns off its screen lock, its password at login and FileVault, and lets its user run `sudo` without a password. Don't use a Mac that holds anything you want protected.

## Use it

```sh
outboard run -- swift test            # in a copy of this worktree
outboard run -d -- ./long-build.sh    # don't wait; then `outboard logs`, `outboard cancel`
outboard pull build/App.app           # bring back something the Mac made
outboard forward 8081                 # localhost:8081 on the Mac is this machine's
outboard safari http://localhost:5173 # a screenshot from real Safari
outboard status                       # is the Mac well, and what is running on it
```

Agents learn all of this from [one skill](skills/mac/SKILL.md), which setup adds to every Claude Code and Codex account on both machines.

`.outboard.json` at the root of a repository, if you need it: `{"include": [".env.local"], "exclude": ["big-assets/"]}`, for ignored files the Mac needs and tracked ones it doesn't.

## Develop it

[How it works, and why](docs/how-it-works.md). `make test` runs everything on Linux, with a pretend Mac. `make install && outboard setup` puts your version on the Mac.
