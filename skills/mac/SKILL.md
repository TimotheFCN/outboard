---
name: mac
description: Use the shared Mac, from another machine or from a T3 Code thread on the Mac itself. Covers running macOS and Xcode commands on a copy of your worktree with outboard, building and testing Mac and iOS apps, seeing and controlling Mac apps, simulators, real Safari and iOS Safari, Expo with Metro on your machine, and what to do when macOS asks for a permission. Use when a task needs macOS, Xcode, Swift, a simulator, an iPhone app or Safari.
---

# The shared Mac

One Mac, many agents at once. You use the normal tools (`xcodebuild`, `swift`, `cargo`, `simctl`, `agent-device`); `outboard` adds what a remote, shared Mac lacks.

**You are on the Mac** (`uname` says Darwin): work in your folder as usual. Skip "Run a command"; the rest applies. `outboard run` works there too, without copying anything.

**You are on another machine:** choose by where most of the work is.
- *A build, a test run, a check in Safari or a simulator, while you edit here:* `outboard run`.
- *Work that lives on the Mac* (a Mac or iOS app, many build-and-look rounds): give it to an agent in T3 Code on the Mac, where there is nothing to copy. `t3_environment_links` lists the Mac's `environmentId`; `delegate_task` with `target.environmentId` runs a subagent there and brings back its answer. Push your branch first, or paste the patch in the brief: it doesn't see your files. Start a top-level thread there (`t3_thread_launch`) only if the user asked for one.

## Run a command

```sh
outboard run -- swift test                  # one command, its arguments untouched
outboard run 'cd ios && pod install'        # or a bash script
outboard run -d -- ./long-build.sh          # don't wait: prints the job's id
outboard logs [JOB]                         # follow it to its end; --tail 50 to peek
outboard cancel [JOB]                       # without a JOB: the one running from this folder
outboard pull build/Report.xcresult         # bring back something the Mac made, to the same place here
```

- Each run first updates a copy of your worktree on the Mac, in about a second: tracked and new files as they are now, uncommitted edits included. It starts in the directory you are in.
- Ignored files are not copied (`.env`, `node_modules`, `build/`). What commands create on the Mac stays in the copy, so the next build is incremental; a new worktree usually starts from what an earlier one built. Old copies delete themselves. Need an ignored file there? List it in `.outboard.json` at the root: `{"include": [".env.local"]}` (or `"exclude"` for a large tracked folder the Mac doesn't need).
- The output and exit code are the command's own (143 when it was cancelled). 255 means outboard failed, and says why.
- The command doesn't depend on you: if your tool times out or the connection drops, it continues. Use `outboard logs` instead of starting it again.
- `-e NAME` passes one of your variables on, `-i` your stdin, `--no-sync` skips the copy.
- Runs from the same worktree share the copy. Two builds in it at once wait for each other's locks, as they would on your machine.
- "The Mac cannot be reached": tell the user. Don't retry in a loop.

## Share it

- Start work right away. Nothing is reserved, and builds of different agents run side by side. When memory is nearly out, outboard holds a new `xcodebuild`, `swift` or `cargo` back for up to five minutes and says so: let it wait.
- `outboard status` shows what runs, and what is wrong with the Mac if something is.
- Stop only what you started, by its PID or job id. Never `pkill`, `killall`, `simctl shutdown all` or `simctl erase all`: a name also matches other agents' processes. If a port is taken, use another one.
- Use your own simulator, never one that is already booted.
- Don't wipe `~/Library/Developer/Xcode/DerivedData` or shared caches to fix a build. Delete your project's own `build` folder.
- Quit the apps, servers and simulators you started when you are done.

## Xcode and other builds

```sh
xcodebuild -scheme App -destination 'platform=macOS' -derivedDataPath build build
xcodebuild -scheme App -destination 'generic/platform=iOS Simulator' ARCHS=arm64 CODE_SIGNING_ALLOWED=NO -derivedDataPath build build
```

- `-derivedDataPath build` keeps the products next to your code (`build/Build/Products/Debug*/App.app`) and out of other agents' way. Add `build/` to `.gitignore`.
- `ARCHS=arm64` halves the time of a simulator build.
- No Apple ID is signed in, so no real devices or TestFlight unless the user is there for it. If a Mac app asks for a team, sign locally: `CODE_SIGN_IDENTITY=- CODE_SIGN_STYLE=Manual DEVELOPMENT_TEAM=`.
- Node, pnpm, Bun, Rust, Go, uv, CocoaPods, XcodeGen and Docker are there. Run formatters and linters on your own machine.

## iOS simulators

Use T3 Code's device tools, so the user can watch. They lease simulators from Simlock, which keeps their number within the Mac's memory.

1. `device_open` with the Mac's Simlock host (kind `simlock`, from `device_list`; ignore "This machine") and a device such as `simlock:ios:iPhone 17`. It returns an `agent-device` command bound to your own simulator (`$AD` below) and how to use it. Keep the simulator for the whole task: closing wipes it.
2. Install the app you built. `t3-…` is the session name that `device_open` returned:
   ```sh
   UDID=$($AD devices --json | jq -r '.. | objects | select(.claimedBy.session? // "" | endswith(":t3-…")).id')
   outboard run --no-sync -- simlock simctl install $UDID build/Build/Products/Debug-iphonesimulator/App.app
   ```
3. Allow what the app will ask for before it asks (`$AD settings permission grant camera --app com.example.app`), then `$AD open com.example.app` (`--relaunch` after a new install).
4. Look with `device_screenshot`. `@refs` expire after each action: use the new ones `--settle` prints, or name the control (`press 'label="Add"'`). When a control is missing from `snapshot -i`, tap its coordinates from a screenshot. An alert inside the simulator is yours to answer: `$AD alert accept`.
5. `device_close` with `shutdown: true` when the task is done.

`simlock simctl` is `simctl` for these simulators; plain `simctl` doesn't see them. To read what the app prints, start it as a job, then attach without `--relaunch`:

```sh
outboard run -d --no-sync -- simlock simctl launch --console-pty --terminate-running-process $UDID com.example.app
$AD open com.example.app
outboard logs JOB --tail 50
```

The user's iPhone is for when they are trying things with you, and ask for it.

## Mac apps

Start the app's executable yourself. It then has Outboard's permissions (screen, accessibility, local network), so nothing asks for them and a rebuild doesn't lose them:

```sh
outboard run -d --no-sync -- build/Build/Products/Debug/App.app/Contents/MacOS/App   # or target/debug/app
```

Then see and control it with `agent-device`, always through `outboard run`, on the Mac too:

```sh
ad() { outboard run --no-sync -- agent-device "$@"; }
ad open com.example.app --platform macos       # attaches to the running app; --surface menubar for a menu bar app
ad snapshot -i                                 # controls, with @refs
ad press @e4 --settle                          # acts, then prints what changed, with new refs: the old ones expire
ad fill 'label="Name"' "text" --settle         # a name works at any time
ad screenshot shot.png                         # its window, even behind others; `outboard pull shot.png` to look at it
ad close                                       # ends the session; the app is yours to stop: outboard cancel JOB
```

- `open` finds an app by its bundle id only while it runs, or if it is installed.
- Several apps can be controlled at once, each in the background. Give each session a name when you drive more than one: `--session NAME`.
- For what accessibility can't do (dragging, a long press, a view without controls), use the real pointer, on the one screen: `outboard run --screen --no-sync 'cliclick dd:400,300 du:700,300; screencapture -x full.png'`. The screen is 1920×1080, and a pixel of a capture is a point.
- `--screen` waits for the screen and holds it until the command ends. UI tests of a Mac app (XCUITest) need it too. Keep it short, others may wait.
- Launched with `open`, or sandboxed, an app has its own identity and asks for its own permissions. Do that only to test that part.
- Look at the picture. A window that isn't blank can still show the wrong thing.

## Safari and web pages

```sh
outboard safari http://localhost:5173 -o shot.png --wait '#app' --js 'return document.fonts.status'
```

- It opens the page in the Mac's real Safari and prints one line of JSON: title, `result` of the script, `error`. A `localhost` page is the one on *your* machine: nothing to forward or expose. `--size 390x844` for a narrow page.
- Each page starts with no cookies or logins. Safari takes one page at a time and quits after each, so don't leave work in it.
- Most differences show sooner in Playwright's WebKit on your own machine. Use Safari for what only Safari has, and for the last look.
- iOS Safari: lease a simulator, then `$AD open com.apple.mobilesafari "http://localhost:5173"` with the port forwarded.
- `outboard forward 5173` makes port 5173 of your machine `localhost:5173` on the Mac, for a simulator or a test suite there, until you stop it. `5173:8000` when the port is taken there.

## Expo and React Native

Metro runs next to your code; the native part is built on the Mac, and only again when it changes (`@expo/fingerprint`).

1. Build the dev client in the copy: `outboard run 'pnpm install && cd apps/mobile && npx expo prebuild -p ios && xcodebuild -workspace ios/App.xcworkspace -scheme App …'` with the simulator flags above.
2. Start Metro on a port of your own (`npx expo start --dev-client --port 8091`), and `outboard forward 8091` in the background.
3. Install as above, then `$AD open com.example.app --relaunch --metro-port 8091`. An edit shows within a second, and `console.log` prints in Metro's output. Relaunch the app if the forward reconnected.

## When macOS asks something

A permission or password dialog on the Mac can't be clicked by you, nor over Screen Sharing. `outboard status` shows each open dialog and what settles it, usually a switch in System Settings that the user can flip remotely. Tell them exactly that.

If the Mac itself is wrong (tools missing, permissions off, Safari refusing), `outboard setup` repairs it; `outboard setup --check` only looks.
