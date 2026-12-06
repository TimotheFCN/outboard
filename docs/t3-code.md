# Connecting a T3 Code environment to the Mac

Do this once per Linux T3 Code environment (a server, a laptop). Afterwards agents there build on the Mac with `outboard`, and open iOS simulators from T3's device tools as if they were local.

Two connections, both tailnet-only:

| What | From Linux to the Mac | Credential |
| --- | --- | --- |
| `outboard` (builds, jobs, Safari, desktop apps) | SSH to `agent@codebox-macbook` | an SSH key per Linux host, restricted with `from=` |
| Simulators (T3's Simlock device host) | HTTPS to `https://codebox-macbook.bearded-godzilla.ts.net:4701` | a Simlock agent token per Linux host |

The Mac itself is set up already (`outboard setup`, green `outboard doctor`). Below, **Linux** means the new environment and **Mac** means a shell on `codebox-macbook` as `agent`.

## 1. SSH key (Linux, then Mac)

```sh
# Linux
ssh-keygen -t ed25519 -N '' -C "outboard@$(hostname -s)" -f ~/.ssh/outboard_ed25519
tailscale ip -4                                   # this host's tailnet address, for from=
cat >> ~/.ssh/config <<'EOF'
Host codebox-macbook
  User agent
  IdentityFile ~/.ssh/outboard_ed25519
  IdentitiesOnly yes
EOF
```

On the Mac, add one line to `~/.ssh/authorized_keys` (one line per Linux host):

```
from="<tailnet IP>",no-agent-forwarding,no-X11-forwarding ssh-ed25519 AAAA… outboard@<host>
```

- `from=` pins the key to that host's tailnet address, so a leaked key is useless elsewhere.
- Keep port forwarding allowed: `outboard forward` (Expo Metro, Safari against a Linux dev server) uses `ssh -R`.
- First connection from Linux: `ssh codebox-macbook true`, and check the host key fingerprint against the Mac's (`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on the Mac). `outboard` runs SSH with `BatchMode=yes`, so it never answers that prompt for you.

## 2. The outboard client (Linux)

A release directory holds two binaries: `outboard` for Linux, and `outboard-darwin-arm64`, which the client uploads to the Mac (`~/.outboard/bin/<version>/`) the first time it connects. Keep them together:

```sh
mkdir -p ~/.local/share/outboard ~/.local/bin ~/.config/outboard
# from a build: dist/linux-amd64/{outboard,outboard-darwin-arm64} (or dist/linux-arm64)
cp outboard outboard-darwin-arm64 ~/.local/share/outboard/
ln -sf ~/.local/share/outboard/outboard ~/.local/bin/outboard
echo '{"host": "codebox-macbook"}' > ~/.config/outboard/config.json
outboard status          # first call installs the Mac binary; prints lanes, disk, memory
```

`~/.config/outboard/config.json` accepts `host` (an SSH destination; the `Host` alias above carries the user and key) and `ssh_options` (extra `ssh` arguments). The client creates `~/.config/outboard/client-id` on first use: a random ID that keys this host's workspaces on the Mac. Don't copy it between hosts.

Exit code `69` from any command means the Mac is unreachable: agents stop and tell a human instead of retrying.

## 3. Simulators: T3's Simlock device host

Simlock owns every simulator on the Mac and caps them at 2 (see [phase0](phase0.md)). Each Linux environment gets its own agent token:

```sh
# Mac
simlock token create --role agent --label <linux host>      # prints the token once
simlock token list                                          # ids, to revoke later: simlock token revoke <id>
```

In T3 Code's settings for the Linux environment (search "Simlock"), under **Simlock device hosts → Add Simlock host**, choose **Simlock pool (alpha)** and enter:
- a label: `codebox-macbook`;
- the gateway URL: `https://codebox-macbook.bearded-godzilla.ts.net:4701`;
- the agent token.

T3 stores it in `~/.t3/userdata/settings.json` under `simlockDeviceHosts` (`maxLeases: 2`, matching Simlock's cap), and installs its own agent-device helper. Don't also add an SSH device host for the Mac: it would boot simulators outside Simlock's cap.

Check from a T3 thread: `device_list` shows `codebox-macbook` (kind `simlock`) as `ready`, with the iOS 27.2 simulators available and none booted. `device_open` of an iPhone gives a lease in about 75 s; `device_close` deletes the simulator.

Pass the token to T3 directly. Don't paste it in a chat or commit it. The Mac keeps its copies in `~/.outboard-secrets/` (mode 0600).

## 4. Skills

The skills live in this repository's `skills/`. Until it has a remote, copy them from the Mac. Then link each folder into every agent's skills directory (Claude Code: `~/.claude/skills`, Codex: `~/.codex/skills`), so an update is one copy:

```sh
mkdir -p ~/.local/share/outboard
rsync -a --rsync-path=/opt/homebrew/bin/rsync codebox-macbook:/Users/agent/.t3/projects/outboard/skills/ ~/.local/share/outboard/skills/
for d in ~/.claude/skills ~/.codex/skills; do
  mkdir -p "$d"
  for s in ~/.local/share/outboard/skills/*/; do ln -sfn "$s" "$d/$(basename "$s")"; done
  find "$d" -maxdepth 1 -xtype l -delete   # links to renamed skills (macos-gpui is now macos-app)
done
```

Keep the folders whole: `webkit-safari` and `macos-app` ship a script next to their `SKILL.md`.

| Skill | For |
| --- | --- |
| [`mac-build`](../skills/mac-build/SKILL.md) | lanes, `run`/`wait`/`logs`, exit codes, Xcode builds with xcslot, `pull` and patches. Read first |
| [`ios-expo`](../skills/ios-expo/SKILL.md) | native and Expo dev-client builds, Metro over `outboard forward`, installing into a Simlock simulator |
| [`ios-app`](../skills/ios-app/SKILL.md) | native iOS apps: simulator builds, a Simlock lease, install, pre-granted permissions, screenshots and taps |
| [`macos-app`](../skills/macos-app/SKILL.md) | building, launching, capturing and driving a native macOS app (SwiftUI/AppKit, GPUI/Rust), menu bar apps included, in the gui lane; permission dialogs; signing |
| [`webkit-safari`](../skills/webkit-safari/SKILL.md) | Playwright WebKit on Linux and on the Mac, real Safari in the gui lane, and iOS Safari in a Simlock simulator |

## 5. Smoke test (Linux)

```sh
outboard --json status | jq .status.lanes                              # heavy 1, light 4, gui 1
outboard --json run --host --lane light --wait 1m -- sw_vers -productVersion   # succeeded, about 0.3 s
outboard doctor          # read-only; "32 ok" on a healthy Mac, and a red line names its fix
```

## Agents working on the Mac itself

T3 Code also runs on the Mac. Agents there build directly in their worktree, and `outboard` defaults to local mode (no SSH). Nothing to tell them: `outboard setup` installs the same skills there (`agent-skills`: `~/.outboard/skills`, linked into `~/.claude/skills`, and `~/.codex/skills` when Codex is set up), and their descriptions cover local sessions. For iOS, switch on **Agent device access** (Settings → Integrations → Devices) in the Mac's T3 too; the Simlock host is already configured there. macOS charges everything such a session starts to "t3", so:

- **Screen, UI, LAN and launching the app under test: the gui lane.** It runs as Outboard, which already holds Screen Recording, Accessibility and Local Network, and apps it starts by executable inherit them: no dialog, no re-grant after a rebuild.
  ```sh
  outboard run --lane gui --host --wait 3m --env APP=$PWD/build/Release/App.app --env OUT=$PWD/shots/app.png --sh -- "$(cat <macos-app skill>/app-shot.sh)"
  outboard run --lane gui --host --wait 1m -- agent-device snapshot -i     # after `agent-device open <bundle id> --platform macos`
  ```
- **Dialogs:** `outboard prompts` lists any on screen and names the System Settings switch for each. Neither agents nor remote screen sharing can click them; the switches can be clicked remotely. `--dismiss` closes them.
- **A build for the human to try:** `outboard mac sign build/Release/App.app`, so the permissions they grant survive rebuilds.

Setup covers the human side: t3's Full Disk Access (`t3-access`, run setup from a T3 terminal on the Mac to check it) and Screen Sharing (`screen-sharing`). Connect in Standard mode, not High Performance.

## Removing an environment

Delete its line from the Mac's `~/.ssh/authorized_keys`, `simlock token revoke <id>`, and let `outboard prune` evict its workspaces (14 days idle by default).
