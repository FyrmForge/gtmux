# Multi machine gtmux: plan (2026-12-17)

Replaces the 2026-08-29 plan. Status: waiting for approval, nothing built.

Goal: one client on the laptop, one gtmux server per machine, one sidebar that
shows every machine. Enter on any session goes there, whichever machine it is on.

```
 SESSIONS
 laptop
 > gtmux
     ⠹ Claude
   notes
 devbox
   api
     ! Codex
 gpu-box (offline)
```

## Config (client.lua)

```lua
gtmux.hosts{
  {
    name = "devbox",
    host = "devbox.your-tailnet.ts.net",
  },
  {
    name = "gpu-box",
    host = "10.0.0.5",
    user = "darth",
    port = 22,
    key = "~/.ssh/id_ed25519",
  },
}

gtmux.options.new_session_host = "local"
```

- `name` is required. `host` defaults to `name`. `user`, `port`, `key` are optional.
- `forward_agent = true` turns ssh agent forwarding on for that machine.
- `hostname` is optional: the machine's own hostname, when it differs from both
  `name` and the first label of `host`.
- `new_session_host` is `"local"` (default), `"current"` (the machine you are
  looking at) or a machine name.
- `gtmux.hostname` is the short hostname of the machine the client runs on, for
  per-machine settings in a shared config.
- It is a list, so the sidebar keeps this order.
- `~/.ssh/config` is not needed. ssh still reads it, so existing aliases work.

## Decisions

1. Transport: `ssh <host> gtmux proxy`. Its stdin/stdout is the connection.
2. Only the viewed session streams its screen. Other machines send their session list.
3. No windows mixing panes from different machines.
4. Targets: `machine:session[:%pane]`. A configured machine name wins. Next, a
   local session with that exact full name. Next (CLI only), the part before the
   first `:` is an ssh host. A bare name means the machine you are attached to;
   `local:` is reserved for the laptop.
5. One ssh login per machine, shared through ControlMaster.
6. Background connections never prompt (`BatchMode=yes`).
7. Anything that must prompt (password, new host key, install) runs in a normal
   terminal before raw mode. From the sidebar, the client restores the terminal
   and execs itself as `gtmux attach <target> --return <previous target>`. Same
   trick as `runAction` in internal/client/workspace.go. Failure goes back to
   the previous session.
8. Install: offer y/n when gtmux is missing or older on the remote. Never
   downgrade a newer remote; say to update the laptop instead.
9. Outage: keep the last frame, show "reconnecting devbox 12s", retry with 1s to
   10s backoff until detach or switch. Typed input is dropped, not queued.
10. The laptop's environment is never sent to a remote, it can hold secrets.
    `gtmux proxy` supplies the remote's own environment instead.
11. Agent forwarding is off by default, opt in per machine (changes the
    2026-08-29 decision). Each machine uses its own git key, so pushes keep
    working with the laptop closed. Risk when on: root on that machine can use
    your ssh keys while you are connected.
12. `gtmux.sessions()` and `gtmux.find_panes()` keep meaning "the attached
    machine", so existing widgets do not break.
13. `gtmux.on(...)` events fire for the attached machine only. Pane ids repeat
    across machines, so a remote event could recolour the wrong local pane.
14. The config is shared between machines, so a host entry may be the machine the
    client runs on. If `hostname`, `name` or the first label of `host` equals
    os.Hostname() (first label, ignoring case), that entry is the local machine:
    direct socket, no ssh, listed once.
15. New sessions and the workspace picker open on `new_session_host`. An explicit
    target (`gtmux new devbox:api`) wins. New windows and splits always stay on
    the current session's machine.
16. Enter on a machine's name in the sidebar goes to the last session used there,
    or creates one if it has none.

## Task cards

Built in order by Sonnet subagents, one at a time: most cards touch
internal/client/client.go. Each card ends with `go vet ./...`, `go test ./...`
and its own tests passing. No git writes.

### Card 1: one place that connects
Files: internal/client/transport.go (new), oneshot.go, list.go, spawn.go, client.go, workspace.go
- `dial(m machine) (io.ReadWriteCloser, error)`. Local means today's unix socket.
- Move every `net.Dial("unix", proto.SockPath())` in internal/client onto it.
  `probeSocket` stays as is.
- `oneShot`, `oneShotReply`, `listSessions` and `workspaceQuery` take a machine.
  The attached client passes the machine it is on; the CLI passes local.
- Behaviour does not change in this card.
- Test: the existing suite.

### Card 2: hosts config and target parsing
Files: internal/config/client.go, default_client.lua, internal/client/target.go (new)
- `gtmux.hosts{...}` fills `ClientConfig.Hosts`. Reject duplicates, the name
  `local`, names containing `:`, and any host or user starting with `-`.
- `parseTarget` implements decision 4.
- `new_session_host` option; an unknown machine name is reported and falls back
  to local.
- Entries matching this machine resolve to local (decision 14).
- `gtmux.hostname`: os.Hostname() up to the first dot, set before the user file
  runs. Decision 14 compares against the same value.
- Test: table test covering bare, machine, unlisted host, `sess:%7`, a local
  session whose name contains a colon, and an entry matching this hostname.

### Card 3: proxy and ssh
Files: cmd/gtmux/main.go, internal/client/proxy.go (new), transport.go, internal/proto/proto.go, internal/server/server.go
- `gtmux proxy`: ensureServer, print `gtmux-proto <N>`, send `ClientMsg.ProxyEnv`,
  then copy both ways. Nothing else may be written to stdout.
- The server accepts ProxyEnv as an optional first message and uses it as the
  env for an Attach that follows on that connection.
- Remote dial runs ssh with `-T -C`, `ServerAliveInterval=5`,
  `ServerAliveCountMax=3`, `ConnectTimeout=5`, `ControlMaster=auto`,
  `-A` only when `forward_agent` is set and `-a` otherwise,
  `ControlPersist=10m` and a `ControlPath` in the 0700 socket directory. Create
  that directory if missing. Use `--` before the host.
- The remote command runs through `sh -c` with `~/.local/bin` and `~/go/bin`
  added to PATH, because non-interactive ssh often lacks them.
- Skip up to 50 lines of shell startup noise while looking for the handshake.
- Typed errors: login needed, not installed, version mismatch, offline.
- `GTMUX_SSH` overrides the ssh binary for tests.
- Test: e2e with a fake ssh script that execs `gtmux proxy` on a second socket.

### Card 4: attach, switch and reconnect
Files: internal/client/client.go, cmd/gtmux/main.go, internal/proto/proto.go, internal/server/server.go
- `attach`, `new`, `ls`, `run` and `kill` accept machine targets.
- First dial happens before `term.MakeRaw`. Remote attach sends no Cwd and no Env.
  The nested-session check applies to local targets only.
- The client handles a `switch-client` or `switch-session` aimed at another
  machine itself: one-shot `select-pane` there if a pane was given, then
  reconnect. The server only knows its own sessions.
- If the new machine cannot be reached, stay where you are and show why.
- `switch-client -l` goes back across machines.
- `--return` as in decision 7.
- New session and workspace actions follow decision 15: when the chosen machine is
  not the attached one, the client asks that machine's server, then switches.
- Ping/Pong every 2s on remote connections. Over 1s shows "lagging", 10s of
  silence reconnects. Local connections still fail fast.
- Test: e2e switch local to remote and back; kill the fake ssh and check it
  reconnects with the session alive.

### Card 5: background feed
Files: internal/proto/proto.go, internal/server/server.go, internal/client/hosts.go (new), compositor.go, internal/config/client.go
- `ClientMsg.Watch`: the server streams a StateSnapshot each second, only when it
  changed. It holds `reg.wantSnapshot(1)` while connected and releases it on close.
- A watch connection also answers PreviewRequest, via `session.previewScreen`.
- With hosts configured, the client runs one watch goroutine per machine
  (including local), with backoff. State lives outside the compositor, which is
  rebuilt on every switch. No hosts configured means no watches.
- Split the classifier out of `detectAgentStates` so each machine has its own state.
- `gtmux.hosts()` with no argument returns, per machine: name, status, attached,
  sessions, agent panes with state, and options.
- Test: unit test that the same pane id on two machines keeps separate agent
  state; e2e that a new remote session appears.

### Card 6: sidebar sections
Files: internal/config/sidebar.lua, default_client.lua, internal/client/client.go, internal/config/sidebarlist_test.go
- No hosts configured: draws exactly as today.
- Laptop first, then config order. Unlisted machines go last, while attached.
- Header shows the machine name plus offline, login needed or not installed.
  Enter or click on a header needing attention starts the decision 7 flow.
- Enter or click on a connected machine's header follows decision 16.
- An entry matching this machine is the local section, not a second one.
- `sort = "recent"` applies inside each section. Cursor memory, last-used and
  "seen" marks are keyed by machine.
- "Seen" marks for a machine you are not attached to stay in this client, so a
  mark is never written to the wrong server.
- Preview requests for another machine go over that machine's watch connection.
- Test: extend sidebarlist_test.go with two machines that both have `api`.

### Card 6b: machine switcher in the workspace picker
Status: design agreed 2026-12-17, waiting for "go".
Files: internal/config/default_client.lua, internal/config/client.go, internal/client/client.go, switch.go, workspace.go
- The picker opens on `new_session_host`. `C-t` cycles machines in sidebar order.
  The title shows the machine. No hosts configured: looks and works as today.
- The list, open, new project, temp folders and refresh all act on the machine
  shown. That choice lasts for this picker only, it does not change the option.
- Enter opens the project there (cloning if needed) and switches to it.
- Changing machine keeps the workspace tab when that machine has it, and keeps
  the filter. An offline or login needed machine shows its reason, not an empty list.
- The picker never blocks on ssh (it already goes through `workspaceHook`).
- `gtmux ws` outside gtmux gets the same switcher.
- Each machine needs its workspaces in server.lua, `gh` logged in and a git key.
  Goes in the docs.
- Test: two machines with different projects; open, new and temp on the remote.

### Card 7: install offer
Files: internal/client/deploy.go (new), cmd/gtmux/main.go
- `gtmux deploy <machine>`, and the same code behind the y/n offer.
- Compare `uname -sm` with the local build. On a mismatch, stop and print how to
  install by hand.
- Install over the path the remote already uses (`command -v gtmux`), else
  `~/.local/bin/gtmux`. Upload to a temp file, then `mv`, so a running binary is
  never half written.
- If a server is running there, run `gtmux upgrade` so it keeps its sessions.
- Never copies client.lua or server.lua.
- Test: fake ssh covering missing, older, newer and wrong CPU.

### Card 8: docs
Files: README.md, PARITY.md
- Hosts config, `new_session_host`, target format, deploy, agent forwarding risk.

### Final check
Main loop reviews every card, then drives the client in the test pane against a
second local daemon, and takes a screenshot of the sidebar.

## Known risk
Some Linux setups kill a user's processes on logout (`KillUserProcesses=yes` in
systemd-logind). There the remote server dies when ssh drops. The fix is
`loginctl enable-linger`. Documented in card 8, not handled in code.

## Skipped, add when needed
- cross-compiling for a different OS or CPU
- one merged project list across machines (the sidebar shows what is open where)
- alerts and agent-state events from machines you are not attached to
- moving or linking windows between machines
