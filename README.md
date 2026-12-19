# gtmux

A Go port of tmux's client-server architecture. One binary: `gtmux server`
runs a persistent daemon, `gtmux attach` connects over a Unix socket,
`gtmux run` scripts it. Config is Lua (`server.lua` / `client.lua`), not a
tmux.conf dialect.

Architecture in one line: a per-session owner goroutine holds all state
(window/pane tree, terminal grids); PTY-reader and client-connection
goroutines feed it via channels — gob-encoded messages, no mutexes. The
client owns all input interpretation (prefix, keybinds, copy-mode, overlays,
mouse); the server exposes actions and holds state.

## Docs

- **PARITY.md** — feature status vs real tmux, tier by tier.
- **TODO.md** — what's next: remaining parity gaps + gtmux's own features.
- **HISTORY.md** — completed design efforts (input-ownership refactor,
  runtime options, e2e harness build-out).
- **WINDOW_ACTORS.md** — in-progress redesign: windows as actor goroutines
  (unlocks linked windows / session groups / aggressive-resize).
- **FORMATS.md** — the `#{...}` format language, including the one deliberate
  tmux divergence (`#client()` / `#server()` shell sides).
- **E2E_HARNESS.md** — the full-stack pty test harness and its backends.

## Codex activity in the sidebar

The Codex spinner stays on while a subagent works, even when the main
thread is idle. With a Codex pane in the sidebar snapshot, the gtmux
server checks the local Codex app server every three seconds. It uses
the control socket under `$CODEX_HOME` (default `~/.codex`) and requests
metadata for loaded threads without turn history. After discovery, it
skips workers from projects without a Codex pane.

gtmux matches the directory (including `-C` or `--cd`) and title to one main thread, then
checks workers in that session. If the main thread or any worker needs
approval or input, the sidebar shows a yellow ⚠ and the pane state becomes
`waiting`. The spinner returns if work continues after you respond.

If a thread disappears during a poll, other sessions keep their status.
The sidebar falls back to the pane title if the socket is unavailable,
the match is ambiguous, or more than 64 threads are loaded.

## Several machines

One gtmux client here, a gtmux server on each machine, joined over plain
`ssh`. The sidebar lists every machine's sessions and Enter goes there.

Quick start. In `client.lua` (placeholder names):

```lua
gtmux.hosts{
  {
    name = "devbox",
  },
  {
    name = "gpu-box",
    host = "gpu.example.net",
    user = "alice",
    port = 2222,
    key = "~/.ssh/id_ed25519",
  },
}
```

Then `gtmux attach devbox:` (or `gtmux ls devbox:`). If gtmux is missing there,
it offers to install it. `name` is required, `host` defaults to `name`, and
`~/.ssh/config` aliases work as hosts. With no `gtmux.hosts{}` nothing changes.

After installing a new gtmux on any machine, run `gtmux upgrade` there so the
running server is the new one. Sessions are kept.

### Targets

`machine:session`, for `attach`, `new`, `ls`, `run`, `kill`, `switch-client -t`.
`local:` is this machine. A name without a machine means the machine you are
on. A configured machine name wins; otherwise a ':' in a session name reads as
a machine, unless a local session has that exact name. On the command line an
unlisted first part is taken as an ssh host.

### Moving around

- The sidebar gets one section per machine: this machine first, then the
  config order. A machine that is down says why under its name.
- Enter (or click) on a machine header: online goes to the last session you
  used there, or creates one if it has none; the machine you are on goes to
  your most recent other session; offline retries now; login needed, not
  installed and update needed hand the terminal over so you can sign in or
  install, then return you.
- `switch-client -t machine:session[:%pane]` crosses machines. `switch-client
  -l` goes back across them. If the other machine cannot be reached you stay
  where you are and a notice says why.
- `prefix+s` also lists the other machines' sessions after this one's, as
  `machine:session` (this computer by its hostname), with their screens in the
  preview. Only machines that are online are listed.
- When the link drops the last frame stays and the bottom row shows
  `reconnecting devbox 12s`, retried every 1s growing to 10s, until it works or
  you detach. `lagging devbox` means the link answers slowly; 10s of silence
  counts as dropped. Input typed while disconnected is dropped, not queued.

### Per-machine settings

- `gtmux.hostname` is this machine's short hostname, for settings in a config
  shared between machines.
- `gtmux.options.new_session_host` is where new sessions and the workspace
  picker open: `"local"` (default), `"current"` (the machine you are looking at)
  or a machine name. `gtmux new devbox:api` always wins. New windows and splits
  stay on the current session's machine.

```lua
if gtmux.hostname == "laptop" then
  gtmux.options.new_session_host = "devbox"
end
```

A host entry whose `name`, `host` or optional `hostname` (compared by first
label, ignoring case) equals this machine's hostname counts as this machine:
direct socket, no ssh, listed once. So one config can be copied everywhere.

### Install and update

Connecting to a machine with no gtmux, or a server speaking an older protocol,
asks `[y/N]` (only at a terminal). `gtmux deploy <machine>` does the same by
hand. It installs over the path `command -v gtmux` finds there, else
`~/.local/bin/gtmux`, via a temp file and `mv`, then runs `gtmux upgrade` there
so sessions are kept. Only the binary is copied, never `client.lua` or
`server.lua`. It refuses, and says how to do it by hand, when the target is a
symlink, is not writable by your login (no sudo, ever), or is another CPU or
OS.

The offer never replaces a newer remote: that stops with "update gtmux on this
machine". An explicit `gtmux deploy` compares builds only when the protocol
versions match: if the remote has a different build, it is replaced by this one
(even if that one is older), then upgraded. A remote with a newer protocol is
never touched. When the remote already has this exact binary nothing is copied,
and its server is only restarted if it speaks an older protocol.

### Workspaces on a machine

The workspace picker and `gtmux ws` act on the machine's own setup. That
machine needs its own `server.lua` with the workspaces, `gh` signed in and a
git key.

### Security

- `forward_agent = true` on a host entry turns ssh agent forwarding on for
  that machine. It is off by default. While on, root on that machine can use
  your ssh keys for as long as you are connected.
- This machine's environment is never sent. The remote uses its own.
- ssh logins are shared for 10 minutes through a control socket in gtmux's
  private (0700) socket directory.

### Limits

- A window cannot mix panes from two machines.
- `gtmux.on` events fire only for the machine you are attached to.
- Creating a session on a machine that needs a login shows an error. Sign in
  first (`gtmux attach machine:`).
- Where systemd has `KillUserProcesses=yes`, the remote server dies when your
  ssh login ends. Fix: `loginctl enable-linger` on that machine.

## Build & test

```
make install    # go install ./cmd/gtmux
go test ./...   # unit tests
go test -tags=e2e ./internal/e2e/   # full-stack e2e
```

## License

Apache License 2.0. See [LICENSE](LICENSE) for details.
