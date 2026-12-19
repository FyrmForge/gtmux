-- gtmux.sidebar: a bordered left dock holding one list — every session, with
-- the agent panes running inside it (claude/codex/opencode…) nested beneath,
-- coloured by whether the agent is working or awaiting your input.
--
-- Click any row to go there — a session row or one of its agent rows. Or focus
-- the dock (gtmux.focus_dock(name), or pane-navigate into it) and it becomes
-- the session switcher: j/k walks the SESSION rows (agents are context, not
-- stops), the pane area previews the one you're on WITHOUT switching, Enter
-- commits, Esc backs out. The preview is a snapshot per row, not a live feed.
-- Unfocused, the cursor sits on the session you're attached to.
--
-- With gtmux.hosts{...} configured the list gains one section per machine, in
-- that order (this laptop first, under its hostname). A section header is a
-- cursor stop too; the status under it says what is wrong with that machine
-- (connecting, offline, login needed, not installed, update needed). Enter or
-- click on a header: an online machine goes to the session you last used there
-- (else its first, else makes one); the machine you are on goes to your most
-- recent other session; login needed / not installed / update needed hand the
-- terminal over to sign in or install, offline retries now. sort and the
-- cursor are per machine. Without hosts nothing of this shows.
--
-- Usage (all fields optional, defaults shown):
--   require("gtmux.sidebar"){
--     dock = "left", size = 25, name = "sidebar", interval = 1,
--     min_cols = 110,   -- auto-hide on narrower clients; gtmux.toggle_dock(name) forces it
--     spinner = true,   -- animate a spinner glyph on working agents
--     title = true,     -- show the agent's current task title
--     preview = true,   -- preview the cursor's row in the pane area while focused
--     focus = "both",   -- "nav" | "bind" | "both" | "" (not focusable)
--     sort = "server",  -- "server" (server order) | "recent" (current on top, then
--                       --   last used by THIS client; never-visited keep server order)
--     -- Agent row template; "\n" starts a new line, indented under its session.
--     -- Fields: {tag} {glyph} {name} {session} {window} {pane} {title} {command}.
--     fmt = "{glyph} {name}\n{title}",
--     agents = { claude = "cl", codex = "cx", opencode = "oc",
--                aider = "ai", gemini = "gm", amp = "am" }, -- command -> tag
--     names  = { claude = "Claude", codex = "Codex", opencode = "OpenCode",
--                aider = "Aider", gemini = "Gemini", amp = "Amp" }, -- command -> display name
--   }
local defaults = {
  dock = "left", size = 25, name = "sidebar", interval = 1, min_cols = 110,
  spinner = true, title = true, preview = true, focus = "both", sort = "server",
  fmt = "{glyph} {name}\n{title}",
  agents = { claude = "cl", codex = "cx", opencode = "oc",
             aider = "ai", gemini = "gm", amp = "am" },
  names = { claude = "Claude", codex = "Codex", opencode = "OpenCode",
            aider = "Aider", gemini = "Gemini", amp = "Amp" },
}

return function(opts)
  opts = setmetatable(opts or {}, { __index = defaults })

  -- Tell the prefix+s bind which dock to drive, so a renamed sidebar still
  -- works as the session switcher instead of silently falling back.
  gtmux.session_dock = opts.name

  -- Per-pane "you've seen it" state. For the machine you are attached to it
  -- lives on the SERVER as a global user option (@seen_<paneid> = "1"), so every
  -- attached client, in any session, agrees: an idle agent focused from anywhere
  -- goes grey everywhere. Set/unset via run_command from the draw (draws may
  -- emit ops); read back from the snapshot with gtmux.global_option. Re-armed
  -- (unset) whenever the agent works again. For any other machine the marks are
  -- read from that host's options and changed only here, in this client: a set
  -- command goes to the attached server, so it must never carry another
  -- machine's pane id. Pane ids repeat across machines: everything is keyed by
  -- machine first.
  -- The local table is kept alongside for two real reasons: it masks the
  -- run_command -> next-snapshot round-trip (a focused idle pane greys
  -- instantly instead of one tick late), and it carries the behaviour on an
  -- old server whose snapshots don't include global options.
  local localSeen = {} -- machine -> id -> tri-state override: nil = trust the snapshot
  local function seen(sec, id)
    local g = sec.opt("@seen_" .. id) ~= ""
    local ov = localSeen[sec.mk]
    local o = ov and ov[id]
    if o == nil then return g end
    if o == g then ov[id] = nil; return g end -- snapshot caught up
    return o
  end
  local function sendSeen(id, v)
    gtmux.run_command((v and "set -g @seen_" or "set -g -u @seen_") .. id .. (v and " 1" or ""))
  end
  local function setSeen(sec, id, v)
    if seen(sec, id) == v then return end -- also stops re-queueing the same command every draw
    localSeen[sec.mk] = localSeen[sec.mk] or {}
    localSeen[sec.mk][id] = v
    if sec.attached then sendSeen(id, v) end
  end
  -- Agent panes of the attached machine present last draw: when one vanishes
  -- (pane closed), its @seen_ option is unset, or dead entries ride in every
  -- snapshot forever. Tagged with the machine: after a switch the old
  -- machine's panes are not "gone", and must not be unset on the new server.
  local lastAgents = { key = nil, ids = {} }
  local flushed = nil -- machine whose pending marks were last sent to its server
  local clankerFrame = 0
  local clankerSpin = { "⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏" }

  -- items is what the keyboard cursor walks: the SESSION rows (and, with hosts
  -- configured, the machine headers), in display order, rebuilt every draw.
  -- Agent rows render nested beneath their session but aren't stops, you
  -- switch to a session, and the agents under it are the reason you're picking
  -- it. They stay clickable. Each entry: { key, target | header, row }, what
  -- selecting it does and its index into the rendered row list. Indexing items
  -- (not canvas rows) also means the cursor can't land on a blank spacer.
  local items = {}
  local sel = 1        -- fallback cursor position, if selKey is gone
  -- The cursor remembers a KEY (machine + session name), not the index: the
  -- list is rebuilt every draw, and a session killed ABOVE the cursor, or a
  -- machine feed adding rows there, shifts an index onto a different row,
  -- Enter would then switch you somewhere you never saw. The machine is part
  -- of the key because two machines can both have a session called "api".
  local selKey = nil
  local scrollTop = 1  -- first rendered row shown, so the cursor can't walk off
  local rowTarget = {} -- canvas row -> item to act on, for on_click (sessions, agents, headers)
  -- When this client was last attached to each session (key as above), as a
  -- counter bumped on every switch the draw sees. Client-local and in memory:
  -- it lives in the Lua VM, which outlives a machine switch, but a fresh
  -- attach starts with only the current session known. Drives sort = "recent"
  -- and where a machine header takes you.
  local lastUsed, useClock, lastCur = {}, 0, nil
  local curName = nil  -- attached session at the last draw, for header actions

  local statusText = {
    connecting = "connecting", offline = "offline", login_needed = "login needed",
    not_installed = "not installed", version_mismatch = "update needed",
  }
  local act = "fg=yellow,bold" -- the machine wants you: sign in, install, update
  local statusStyle = {
    connecting = "fg=dark_grey", offline = "fg=dark_grey",
    login_needed = act, not_installed = act, version_mismatch = act,
  }

  -- clip cuts s to n characters, ending in an ellipsis when it had to.
  local function clip(s, n)
    local chars = {}
    for c in s:gmatch("[%z\1-\127\194-\244][\128-\191]*") do chars[#chars + 1] = c end
    if #chars <= n then return s, #chars end
    if n < 1 then return "", 0 end
    return table.concat(chars, "", 1, n - 1) .. "…", n
  end
  -- esc backslash-quotes a name for run_command's tokenizer.
  local function esc(s) return (s:gsub("[^%w_.%-]", "\\%0")) end

  -- glyphFor classifies one agent pane: the glyph + style that say whether it's
  -- working, blocked on you, or done. State comes from the client's agent
  -- classifier (gtmux.agents{} -> find_panes row .state): "busy" while the busy
  -- marker shows, "waiting" for a prompt, "done"/"idle" when the agent stopped for you, "" = no
  -- classifier matched. One classifier for the sidebar, #{pane_agent_state} and
  -- gtmux.on("agent-state") -- tune gtmux.agents{} to affect them all.
  -- focusedPane is nil for a machine you are not attached to: its pane ids
  -- mean nothing next to the one you are focused on.
  local function glyphFor(p, focusedPane, sec)
    if p.state == "waiting" or p.title:find("Action Required", 1, true) then
      setSeen(sec, p.id, false)
      return "⚠", "fg=yellow,bold"                      -- blocked on you
    elseif p.state == "busy" then
      setSeen(sec, p.id, false)                         -- re-arm for next idle
      return (opts.spinner and clankerSpin[(clankerFrame % #clankerSpin) + 1] or "~"), "fg=blue"
    elseif p.state == nil or p.state == "" then
      return "?", "fg=magenta"                          -- state unknown
    end
    if focusedPane == ("%" .. p.id) then setSeen(sec, p.id, true) end
    if seen(sec, p.id) or focusedPane == ("%" .. p.id) then
      return "·", "fg=dark_grey"                        -- seen it -> dismissed
    end
    return "!", "fg=red,bold"                           -- awaiting you
  end

  -- sections returns what to draw, one entry per machine: { mk, label, status,
  -- attached, opt, sessions = { { name, target, agents } } }. The attached
  -- machine reads the live sources, so it stays instant; the others come from
  -- the background feeds. Without hosts it is one unlabelled section.
  local function sections(ctx, bySession)
    local hosts = gtmux.hosts()
    local key = ""
    if #hosts > 0 then
      key = ctx.machine or ""
      if key == "" then
        for _, h in ipairs(hosts) do if h.attached then key = h.name end end
      end
    end
    local function live(label)
      local sec = { mk = key, label = label, status = "online", attached = true,
                    opt = gtmux.global_option, sessions = {} }
      for _, s in ipairs(gtmux.sessions()) do
        sec.sessions[#sec.sessions + 1] = { name = s.name, target = s.name, agents = bySession[s.name] or {} }
      end
      return sec
    end
    if #hosts == 0 then return { live(nil) }, key, false end
    local out, found = {}, false
    for _, h in ipairs(hosts) do
      local label = h["local"] and h.hostname or h.name
      if h.name == key then
        found = true
        out[#out + 1] = live(label)
      else
        local sec = { mk = h.name, label = label, status = h.status, attached = false,
                      opt = function(n) return h.options[n] or "" end, sessions = {} }
        for _, sv in ipairs(h.sessions) do
          local agents = {}
          for _, a in ipairs(sv.agents) do
            if opts.agents[a.command] then
              agents[#agents + 1] = { id = a.id, command = a.command, title = a.title, state = a.state,
                                      session = sv.name, window = a.window, number = a.number }
            end
          end
          sec.sessions[#sec.sessions + 1] = { name = sv.name, target = sv.target, agents = agents }
        end
        out[#out + 1] = sec
      end
    end
    if not found then out[#out + 1] = live(key) end -- a feed that lags the attach by a tick
    return out, key, true
  end

  -- headerGo is Enter or a click on a machine header. ui is nil for a click,
  -- which has no dock to close.
  local function headerGo(sec, ui)
    if sec.status ~= "online" then
      -- sign in / install / update need a terminal, offline retries: the client
      -- knows which from the feed it holds.
      gtmux.run_command("connect-machine " .. esc(sec.mk))
      return
    end
    -- Last used here, else the first. On the machine you are on, not the
    -- session you are already in.
    local best, bu
    for _, s in ipairs(sec.sessions) do
      if not (sec.attached and s.name == curName) then
        local u = lastUsed[sec.mk .. "\0" .. s.name] or 0
        if not best or u > bu then best, bu = s, u end
      end
    end
    if best then
      gtmux.switch_client("-t", best.target)
    elseif not sec.attached then
      gtmux.run_command("new-session -s " .. esc(sec.mk) .. ":")
    end
    if ui then ui:close() end
  end

  gtmux.widget{ dock = opts.dock, size = opts.size, fg = "white", bg = "", interval = opts.interval,
    name = opts.name, min_cols = opts.min_cols, -- auto-hide on narrow clients; toggle_dock(name) forces it
    focus = opts.focus,
    component = function(props, ui)
      local st = ui:state()
      -- box returns its interior as a clipped child: text drawn through `inner`
      -- is truncated at the border instead of overwriting it. The title stays on
      -- `ui` on purpose — it sits ON the top border row.
      -- Focused, the whole frame goes green: the cursor alone is one cell, easy
      -- to miss on a wide screen, and keys are being swallowed by this dock.
      local edge = st.focused and "green" or "cyan"
      local inner = ui:box(0, 0, ui.w, ui.h, "fg=" .. edge .. ",rounded")
      if not inner then return end -- canvas under 2 rows: no interior to draw in
      ui:text(2, 0, " gtmux ", "fg=" .. edge .. ",bold")
      inner:text(1, 0, "SESSIONS", "fg=cyan,bold")

      local ctx = gtmux.context()
      local cur, focusedPane = ctx.session, ctx.pane
      clankerFrame = clankerFrame + 1

      -- One pass over every agent pane of the attached machine, bucketed by
      -- session, so the nested render below is a lookup instead of a scan per
      -- session.
      local bySession, nowAgents = {}, {}
      for _, p in ipairs(gtmux.find_panes({})) do
        if opts.agents[p.command] then
          nowAgents[p.id] = true
          bySession[p.session] = bySession[p.session] or {}
          table.insert(bySession[p.session], p)
        end
      end

      local secs, attachedKey, multi = sections(ctx, bySession)
      curName = cur
      -- Marks changed here while on another machine reach its server on attach,
      -- before this draw adds its own.
      if flushed ~= attachedKey and #gtmux.sessions() > 0 then
        flushed = attachedKey
        for _, sec in ipairs(secs) do
          if sec.attached then
            for id, o in pairs(localSeen[attachedKey] or {}) do
              if o ~= (sec.opt("@seen_" .. id) ~= "") then sendSeen(id, o) end
            end
          end
        end
      end
      local curKey = (cur and cur ~= "") and (attachedKey .. "\0" .. cur) or nil
      -- Tracked always, not only for sort = "recent": header Enter needs it.
      if curKey and curKey ~= lastCur then
        useClock = useClock + 1
        lastUsed[curKey], lastCur = useClock, curKey
      end

      -- Render into a row list first, then paint a window of it: the list can
      -- be taller than the dock, and painting straight to the canvas would clip
      -- the cursor out of sight instead of scrolling to it.
      items, rowTarget = {}, {}
      local rows = {}   -- { col, text, style, target, n } in list order; text "" = spacer
      local function add(col, text, style, target)
        rows[#rows + 1] = { col = col, text = text, style = style, target = target }
        return #rows
      end

      for _, sec in ipairs(secs) do
        if multi then
          -- A heading: the machine's name with a rule running out from it, in
          -- bold, nothing a session row looks like. A machine that is down
          -- says why on the line under it.
          if #rows > 0 then add(1, "") end
          local hs = sec.status
          local style = "fg=cyan,bold"
          if hs ~= "online" then style = statusStyle[hs] == act and act or "fg=dark_grey,bold" end
          local it = { key = sec.mk .. "\0", header = sec }
          local name, n = clip(sec.label, inner.w - 4)
          local r = add(3, name, style, it)
          rows[r].n = n
          it.row = r
          items[#items + 1] = it
          if statusText[hs] then
            add(3, (clip(statusText[hs], inner.w - 4)), statusStyle[hs], it)
          elseif #sec.sessions == 0 then
            add(3, "no sessions", "fg=dark_grey", it)
          end
        end

        local sessions = sec.sessions
        if opts.sort == "recent" then
          local pos = {}
          for i, s in ipairs(sessions) do pos[s.name] = i end
          table.sort(sessions, function(a, b)
            local ua, ub = lastUsed[sec.mk .. "\0" .. a.name] or 0, lastUsed[sec.mk .. "\0" .. b.name] or 0
            if ua ~= ub then return ua > ub end
            return pos[a.name] < pos[b.name] -- never visited: server order
          end)
        end

        local firstSession, prevWasCur = true, false
        for _, s in ipairs(sessions) do
          local isCur = sec.attached and s.name == cur
          -- A dim rule between groups, not a blank line: at a glance you can see
          -- where one session's agents end and the next session begins. Inset a
          -- column each side so it reads as a divider, not a second border.
          if not firstSession then
            -- The two rules bracketing the attached session light up, so its whole
            -- block reads as one lit band even when the name scrolls out of view.
            local lit = isCur or prevWasCur
            add(1, string.rep("─", math.max(0, inner.w - 2)), lit and "fg=green" or "fg=dark_grey")
          end
          firstSession = false
          prevWasCur = isCur
          -- The current session is colour only: "> " is the cursor now.
          local it = { key = sec.mk .. "\0" .. s.name, target = s.target }
          it.row = add(3, s.name, isCur and "fg=green,bold" or "fg=white", it)
          items[#items + 1] = it
          local firstAgent = true
          for _, p in ipairs(s.agents) do
            if not firstAgent then add(1, "") end -- blank between agents, not after the last
            firstAgent = false
            local glyph, style = glyphFor(p, sec.attached and focusedPane or nil, sec)
            local disp = ""
            if opts.title and glyph ~= "?" then
              -- strip one leading status glyph (U+2000-2FFF: spinners) + space;
              -- the old %w scan ate everything before the first ASCII letter
              disp = (p.title:gsub("^\226[\128-\191][\128-\191]%s*", "", 1))
            end
            local f = { tag = opts.agents[p.command], glyph = glyph, name = opts.names[p.command] or p.command,
                        session = p.session, window = tostring(p.window), pane = tostring(p.number),
                        title = disp, command = p.command }
            local first = true
            -- Two steps on purpose: gsub's second return value must be dropped
            -- into a local before the result is chained into gmatch.
            local text = opts.fmt:gsub("{(%w+)}", function(k) return f[k] or "" end)
            for line in (text .. "\n"):gmatch("(.-)\n") do
              if line:match("%S") then                    -- skip a line that emptied out
                add(5, line, style, first and { target = s.target .. ":%" .. p.id } or nil)
                first = false
              end
            end
          end
        end
      end

      -- Unfocused, the cursor isn't a leftover selection — it's the "you are
      -- here" marker, so it tracks the attached session. Focused, it's yours.
      if not st.focused then selKey = curKey end
      sel = math.min(math.max(sel, 1), math.max(#items, 1))
      for i, it in ipairs(items) do
        if it.key == selKey then sel = i end
      end
      if items[sel] then selKey = items[sel].key end

      -- Scroll just enough to keep the cursor's row on screen. List area is
      -- every inner row below the SESSIONS header.
      local avail = math.max(1, inner.h - 1)
      local selRow = items[sel] and items[sel].row or 1
      if selRow < scrollTop then scrollTop = selRow end
      if selRow > scrollTop + avail - 1 then scrollTop = selRow - avail + 1 end
      scrollTop = math.min(math.max(scrollTop, 1), math.max(1, #rows - avail + 1))

      for i = scrollTop, math.min(#rows, scrollTop + avail - 1) do
        local r, ry = rows[i], 1 + i - scrollTop -- ry: inner row
        if r.text ~= "" then inner:text(r.col, ry, r.text, r.style) end
        if r.n then -- a header: the rule that runs out from the name
          local len = inner.w - r.n - 5
          if len > 0 then inner:text(r.col + r.n + 1, ry, string.rep("─", len), "fg=dark_grey") end
        end
        if r.target then rowTarget[ry + 1] = r.target end -- on_click gets PARENT rows
      end
      if items[sel] and selRow >= scrollTop and selRow <= scrollTop + avail - 1 then
        inner:text(1, 1 + selRow - scrollTop, ">", st.focused and "fg=green,bold" or "fg=dark_grey")
      end

      -- Only the attached machine's own panes can be gone from it. Skipped
      -- while its snapshot is not in yet, when every pane looks gone.
      local liveSec
      for _, sec in ipairs(secs) do if sec.attached then liveSec = sec end end
      if liveSec and #liveSec.sessions > 0 then
        if lastAgents.key ~= attachedKey then lastAgents = { key = attachedKey, ids = {} } end
        for id in pairs(lastAgents.ids) do
          if not nowAgents[id] then
            setSeen(liveSec, id, false)
            if localSeen[attachedKey] then localSeen[attachedKey][id] = nil end -- pane is gone; drop the override too
          end
        end
        lastAgents.ids = nowAgents
      end
    end,
    on_key = function(key, ui)
      if #items == 0 then
        if key == "Escape" or key == "q" then ui:close() end
        return
      end
      if key == "Down" or key == "j" then sel = math.min(#items, sel + 1); selKey = items[sel].key
      elseif key == "Up" or key == "k" then sel = math.max(1, sel - 1); selKey = items[sel].key
      elseif key == "Enter" then
        local it = items[sel]
        if it.header then
          headerGo(it.header, ui)
        else
          gtmux.switch_client("-t", it.target)
          ui:close()                                    -- also clears the preview
        end
        return
      elseif key == "Escape" or key == "q" then ui:close(); return
      else return                                       -- unhandled key: don't re-preview
      end
      -- Moving the cursor shows where you'd land, without going there. The
      -- client drops a snapshot that arrives after the cursor moved on. A
      -- machine header has no screen of its own: the preview is cleared.
      if opts.preview then
        if items[sel].header then gtmux.preview() else gtmux.preview(items[sel].target) end
      end
    end,
    on_click = function(hit)
      local it = rowTarget[hit.line]
      if not it then return end
      if it.header then headerGo(it.header, nil) else gtmux.switch_client("-t", it.target) end
    end }
end
