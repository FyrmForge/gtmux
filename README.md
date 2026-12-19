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
- With hosts configured, `prefix+s` shows `machine:session` for every session,
  using this computer’s hostname for local sessions. The local machine stays
  first, followed by remotes in config order. A green dot marks the attached
  session without changing the order. Type a machine name to
  filter by host. Other machines’ sessions update while the finder is open.
  The selection follows the same session as rows move.
- In `prefix+s`, press Ctrl+G or Tab to cycle through all hosts, this
  computer, and each configured remote. Shift+Tab goes back. Press Ctrl+O
  to create a session. Check the destination in the title, change it with
  Ctrl+G if needed, type the name and press Enter to create and attach.
  From the all-hosts view, creation starts on this computer. You can also
  type `devbox:api` before pressing Ctrl+O to prefill both fields.
- In `prefix+P`, Ctrl+G changes the machine and Tab cycles that machine’s
  workspaces. Enter opens a project and Ctrl+O starts the creation wizard
  on the displayed machine. The picker starts on this computer even while
  you are attached elsewhere. The standalone `gtmux ws` picker outside
  a session has the same controls.
- When the link drops the last frame stays and the bottom row shows
  `reconnecting devbox 12s`, retried every 1s growing to 10s, until it works or
  you detach. `lagging devbox` means the link answers slowly; 10s of silence
  counts as dropped. Input typed while disconnected is dropped, not queued.

### Pasting images over SSH

Press **Ctrl+V** in a remote Codex or OpenCode pane to attach a local
clipboard image. Both the attaching client and the running remote daemon
need image paste support. Local panes, older servers, unknown commands and
text clipboards keep their usual Ctrl+V behaviour. Explicit key bindings
take precedence.

The client uses `wl-paste` on Wayland, `xclip` on X11, AppKit via
`osascript` on macOS, or Windows PowerShell on WSL. Only the client needs
a clipboard. The client checks the image header and accepts PNG or JPEG
up to 10 MiB and 64 megapixels. Clipboard lookup times out after two
seconds. Later keystrokes wait for the paste so Enter cannot overtake it.

The image travels over the attached SSH connection. The server writes a
private file in `/tmp` (mode 0600), pastes its path into the foreground job
and leaves submission to you. The server removes the file after an hour
or when the session ends. An abrupt daemon exit can leave a file behind.
The remote host receives the image, so enable this only on hosts you trust.

In `client.lua`, set `image_paste = false` on a host entry to disable transfers
to that machine. Agent settings match the exact foreground command. Use
`"path"` for a plain path, a template containing one `{path}` for a different
syntax, or `"off"` to disable a default. Check your agent's handling of
pasted paths before enabling it.

```lua
gtmux.hosts{ { name = "shared", image_paste = false } }
gtmux.agents{
  { match = "codex", image_paste = "off" },
  { match = "myagent", image_paste = "@{path}" },
}
```

### Per-machine settings

- `gtmux.hostname` is this machine's short hostname, for settings in a config
  shared between machines.
- `gtmux.options.new_session_host` sets the destination for unqualified
  new-session and workspace commands. Its values are `"local"` (default), `"current"` (the machine you are looking at)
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
