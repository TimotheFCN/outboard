# How Outboard works, and why

What the code doesn't say by itself: the shape, and the facts about macOS that decided it.

## Shape

```
another machine                          the Mac
outboard run ──── ssh ────────────────►  ~/.outboard/bin/<version>/outboard mac serve
  git push + rsync ───────────────────►    copies/<client>/<id>/<worktree's name>
                                           │ asks
                                           ▼
                                         Outboard.app (LaunchAgent, holds the permissions)
                                           ├─ outboard mac service ──► jobs
                                           └─ outboard-display
                                         Outboard.app run t3 … (T3 Code's own LaunchAgent)
```

One Go program is both ends. Nothing listens on the network: SSH is the only way in. The client uploads the Mac's program when it isn't there yet, one per version, so clients of different versions can share a Mac.

## Copies

- Files go into a real git worktree at your commit, so tools that ask git for a version or a diff get true answers. What builds leave there stays.
- **A new worktree takes over the copy of one that is gone, in the same place.** Xcode and SwiftPM tie their state to absolute paths: a clone of a warm copy, at another path, compiles everything again. Prefix mapping and Xcode's compilation cache didn't change that. Measured on a project of 150 files: 10 s from nothing, 9 s in a clone at a new path, 1 s in a copy taken over.
- A copy not used for three days may be taken over too. Old ones are deleted.

## Jobs

- A job belongs to the Mac, not to the connection that started it: it goes on when an agent's tool times out.
- Every job gets the same environment. Xcode hashes it into its build plan, so one changing variable would make each warm build plan again.
- There is no queue for builds. macOS shares processors well; only running out of memory hurts. So `xcodebuild`, `swift` and `cargo` go through a small guard that holds a new build back while memory is nearly out, for five minutes at most.
- A job can't use the last few hundred of the processes macOS allows a user. Without that, one runaway script stops every agent on the Mac from starting any program, and SSH with them.
- `--screen` is the one lock agents use, for what needs the real pointer, keyboard or front window. macOS has one of each per login session. `agent-device` controls Mac apps in the background instead, several at once, when its *daemon* was started with `AGENT_DEVICE_MACOS_APP_BACKEND=native`; so that is set everywhere.

## Permissions

- macOS gives a permission to the *responsible process*: the one launchd started, on behalf of all its children. So there is one LaunchAgent, `Outboard.app`, and jobs run under it. T3 Code's own LaunchAgent starts through `Outboard run`, which puts its agents behind the same permissions; T3 Code's updates keep that.
- The grant is tied to the app's id and certificate. Setup makes a certificate once, in a keychain of its own under `~/.outboard-secrets`, so a rebuild keeps the permissions. An unsigned app would lose them each time.
- The previous app stays as `Outboard.app.old`: T3 Code may still run behind it until its next restart.
- The LaunchAgent's file never changes between versions, because macOS announces a changed one as a new background item. What the app runs is in `agent/services.json`.
- An app started by its executable inherits Outboard's permissions. Started with `open`, it is its own and asks for its own.
- Permission dialogs ignore remote and synthetic clicks. Left open they sit in the middle of the screen and swallow clicks. `outboard status` says which switch settles each; after an hour they are closed unanswered.
- System Settings has renamed the permission to control apps twice: Accessibility, then in macOS 27 "Device Control and Data Access", then in 27.3 "System & App Protection Override".
- From 27.3, asking for it no longer adds a switch: a person adds the app with "+". `/Applications/Outboard.app` is a link, so that the file chooser, which hides `~/.outboard`, shows it.
- Developer Tools stops macOS from scanning each new program before its first run. The pane exists only after `spctl developer-mode enable-terminal`, and the grant can't be read, so setup only mentions it.
- Local Network can't be read. `Outboard netstatus` connects to the router instead, only after setup has asked: the first attempt ever would show the dialog.

## Safari

- `safaridriver` allows one session per user, so callers take turns. A page takes about 1.4 s.
- macOS starts the helper it needs, `webinspectord`, once per ten seconds at most, and stops it with the last `safaridriver`. So the last one is kept for ten minutes.
- Safari sometimes refuses to start for WebDriver until it was opened normally once. Outboard does that and tries again.

## Simulators

They belong to [Simlock](https://github.com/callstackincubator/simlock), which T3 Code's device tools speak to. It limits how many run at once to what memory allows, and keeps one agent from using another's. Its pool of idle simulators is off: they would hold the memory builds need.

## Cleaning up

The service looks every few minutes, and ends what a finished T3 Code thread left: simulators, dev servers. It never touches the daemons agents share (`agent-device`, Simlock, tmux). Old copies, job logs and versions go after a while.

## Known gaps

- macOS may ask again now and then whether Outboard may keep recording the screen. Only device management can turn that off.
- "Wants access to control System Events" is asked per app that is controlled, so setup can't settle it in advance. Use `agent-device` or `cliclick` instead of AppleScript.
- Each rebuild of `Outboard.app` shows a notification about background activity. It waits for nothing.
- No signing for real devices or TestFlight: that takes a person signed in to an Apple ID.
