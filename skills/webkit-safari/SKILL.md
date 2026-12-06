---
name: webkit-safari
description: Check a web app in WebKit, in real Safari and in iOS Safari from Linux. Fast checks run with Playwright WebKit on Linux; macOS WebKit and real Safari run on the shared Mac through outboard, with screenshots pulled back; iOS Safari runs in a Simlock simulator driven with T3's device tools (touch gestures, phone layouts, bottom sheets). Use when a change may behave differently in Safari or on an iPhone (CSS, layout, fonts, form controls, date inputs, touch, Apple Pay, storage), or when asked to verify a page in Safari or iOS Safari.
---

# WebKit, Safari and iOS Safari

Go up the tiers only as far as you need. Wall times were measured from codebox-01, warm:

| Tier | Where | Engine | Wall | Use for |
| --- | --- | --- | --- | --- |
| 1 | Linux | Playwright WebKit (GTK port) | 1.1–1.4 s per run | most checks: layout, JS, CSS support |
| 2 | Mac, `light` lane | Playwright WebKit (macOS port) | 2.4–3.5 s per run | macOS fonts and text rendering, the project's Playwright suite on macOS |
| 3 | Mac, `gui` lane | real Safari via `safaridriver` | 1.4–2.5 s per page | "does it work in Safari", Safari-only APIs, final visual check |
| 4 | Mac, Simlock simulator | iOS Safari via T3's device tools | 30–75 s to lease, then seconds per step | touch gestures, iPhone layout, the on-screen keyboard |

Read `mac-build` first for lanes, `wait` and the exit codes.

## Tier 1: Linux

Use the project's pinned `@playwright/test` and its `webkit` project: `pnpm exec playwright install --with-deps webkit` (works with `sudo -n`), then `pnpm exec playwright test --project=webkit`. Playwright 1.65 ships a WebKit build for Ubuntu 26.04.

## Tier 2: macOS WebKit through outboard

The project's own Playwright runs on the Mac against the synced worktree. `node_modules` isn't synced, so install in the job (it takes under a second once the pnpm store is warm):

```sh
outboard --json run --lane light --wait 10m --sh -- \
  'pnpm install --frozen-lockfile --silent && pnpm exec playwright install webkit && pnpm exec playwright test --project=webkit'
outboard pull test-results ./mac-results        # or the screenshot paths your tests write
```

- Headless WebKit doesn't need the screen: use `light`, not `gui`.
- Playwright's `webServer` starts on the Mac, next to the tests. To test a dev server running on Linux instead, `outboard forward` its port (tier 3) and keep `reuseExistingServer: true`.
- Browsers live in `~/Library/Caches/ms-playwright`, one per Playwright version, shared by all repos. Playwright deletes versions no project uses any more.

## Tier 3: real Safari in the gui lane

`safari.sh`, next to this file, drives Safari over WebDriver with only curl and jq. outboard doesn't ship it; you pass it as a script:

```sh
outboard --json run --lane gui --wait 3m \
  --env URL=http://localhost:5173 --env WAIT_FOR='#app' --env 'JS=return document.fonts.status' \
  --sh -- "$(cat <this skill>/safari.sh)" | jq -r .log_tail | grep '^{"url"'
outboard pull shots/safari.png ./shots/
```

It prints one JSON line per page: `{url, title, safari, result, screenshot[, error]}`.
- `URL` is required. Several space-separated URLs share one Safari session, and the screenshots become `shots/safari-1.png`, `-2.png`, and so on. Two pages took 4.3 s in total.
- The other env vars:
  - `OUT`: the screenshot path, relative to your copy (default `shots/safari.png`).
  - `WIDTH`/`HEIGHT`: the window size (default 1280×900).
  - `WAIT_FOR`: a CSS selector to wait for, up to 15 s.
  - `JS`: a function body; its return value lands in `result`.
- It exits 1 in three cases:
  - a WebDriver error, printed on stderr as `webdriver: …`;
  - Safari's own error page (server down, tunnel missing): `"error"` in the JSON, `result` null;
  - `WAIT_FOR` not found: `"error"` in the JSON.
- The screenshot is the viewport only (1280×848 at 1×). For a long page, raise `HEIGHT`, or scroll with `JS` and shoot again.

**Pages served from Linux.** Safari runs on the Mac, so tunnel your dev server first:

```sh
outboard --json forward 5173 > /tmp/forward-5173.jsonl &    # Mac localhost:5173 -> this machine; {"event":"up"} after ~6 s
```

Point Safari at `localhost`, not at your Linux hostname. The tunnel works whatever the tailnet ACLs allow, and `localhost` is a secure context (service workers, `crypto.subtle`), as on your machine.

**Your own WebDriver client.** A project with WebdriverIO or Selenium can run its suite in the gui lane the same way: start `safaridriver -p 4444` in the job, point the client at it, and set `browserName: safari`.

## Tier 4: iOS Safari in a simulator

For what only a phone shows: touch drags, bottom sheets, the keyboard, Safari's bars. Tested 2026-12-05 on iOS 27.2 (iPhone 17) from codebox-01.

**Run it in a fresh subagent when your context is large.** Each device step is a model call that re-reads your whole context, and the screenshots stay in it. A 5-minute iOS check from a 250k-token session took 19 calls and read 4.6M cached tokens; the steps themselves (14 screenshots, snapshots, output) added only about 55k. Started from a short brief, the same check reads about 0.6M. So once your context is past about 100k tokens, hand the check to a fresh subagent and give it everything, since it starts with nothing:
- the URL to open, and how to sign in (the app's dev sign-in deep link if it has one);
- the exact steps and gestures, and what counts as pass or fail;
- the device's `hostId` and `id` if you already hold a lease (it calls `device_open` itself), or else let it lease one;
- what to send back: a verdict per step, anything unexpected, and 2 or 3 screenshot paths, not every screenshot.

**Lease and open.** Lease a simulator as in `ios-app` §2 (`device_list`, then `device_open` on the `codebox-macbook` Simlock host); `AD` is the wrapper it returns. Safari is preinstalled:

```sh
$AD open com.apple.mobilesafari "https://<a URL the Mac can reach>/page"
$AD screenshot shots/ios-1.png              # 402×874 points on an iPhone 17; or device_screenshot to look
```

- The simulator uses the Mac's network. An https dev URL on the tailnet works. `localhost` behind `outboard forward` (tier 3) should work too, but hasn't been tried from the simulator yet.
- Run `open` again to go to another page. The sign-in survives for the whole lease, so sign in once.

**Drive.**
- Tap: `$AD press <x> <y>` in points, read off a screenshot. `snapshot -i` works, but in Safari it falls back to XCTest and mixes Safari's own controls and the keyboard in with the page, so coordinates from a screenshot are often quicker.
- Drag: `$AD gesture pan <x> <y> <dx> <dy> <ms>`. For example, `gesture pan 200 520 0 -300 500` drags up 300 points in half a second. `$AD help gestures` lists the rest.
- Type: `$AD fill <ref> "text"`.
- Done: `device_close` with `shutdown: true`.

**Limits.**
- No page access: agent-device sees the accessibility tree, not the DOM, and runs no JavaScript in the page. For DOM state, computed styles or measurements, use tier 1 or 2 with touch emulation (`hasTouch: true`), and keep tier 4 for what the phone itself shows.
- No keyboard shortcuts: a dev panel opened with a key chord can't be reached. Use a sign-in URL, or tap the panel's on-screen badge.
- Safari tints its top and bottom bars from the page. A tint left behind after an overlay closes is Safari, not necessarily your page: check that the DOM is clean in tier 1 before chasing it.
- No Android here: the Simlock pool has no Android devices.

## Which engine am I looking at?

Playwright's `Desktop Safari` device fakes the Mac User-Agent on every tier, so the UA can't tell the engines apart. Check these instead:

| | `navigator.platform` | `typeof ApplePaySession` | `typeof window.safari` |
| --- | --- | --- | --- |
| Tier 1, Linux WebKit | `Linux x86_64` | `undefined` | `object` |
| Tier 2, macOS Playwright WebKit | `MacIntel` | `undefined` | `object` |
| Tier 3, Safari 27.2 | `MacIntel` | `function` | `undefined` |

Playwright's macOS WebKit is not Safari. It shares WebCore and the macOS text stack, but lacks Safari's own features (Apple Pay, its settings and privacy behaviour). Confirm a suspected Safari bug in tier 3.

## Pitfalls

- **One Safari session at a time.** Safari allows a single WebDriver session per user, and the `gui` lane (capacity 1) serializes jobs. Never run Safari from `light` or `heavy`.
- **A running build holds the worktree.** A Safari job from the same worktree waits for it ("worktree busy"). Start Safari checks before a long build, or from another worktree.
- **Batch pages into one job.** A new `safaridriver` started within about 10 s of the previous one exiting waits out Safari's cooldown: about 10 s to create a session instead of 0.4 s. Queued Safari jobs pay this one after another. Put several URLs in one `URL`.
- A cancelled job kills `safaridriver`. Safari stays open in automation mode, and the next session still works.
- `session not created … Allow Remote Automation`: tell the human to run `outboard doctor`, then `outboard setup` (`sudo safaridriver --enable`). Doctor opens a real session.
- Safari's automation window starts with no cookies, logins or extensions.
- The gui lane is shared with desktop-app checks (`macos-app`) and simulator installs. Keep jobs short: open, check, close.
