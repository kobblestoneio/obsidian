-- Webhooks, sent by HAProxy (requires HAProxy >= 3.1).
--
-- Events come from two places:
--   * player connections: the filter "minecraft_webhooks" on the minecraft frontend sees each connection
--     reach its backend, fail, or close;
--   * obsidian: route changes arrive as "obsidian event ..." commands on the runtime socket.
-- Events are queued and sent by background tasks with HAProxy's HTTP client, so connections never wait for
-- a webhook receiver. Delivery is best effort: one attempt per event, no retries.
--
-- The webhooks are read from the file given as argument to lua-load, written by obsidian; the runtime command
-- "obsidian webhooks reload" reads it again.

local CONFIG = table.pack(...)[1]
local QUEUE_LIMIT = 10000 -- queued requests; more are dropped
local SENDERS = 4         -- concurrent requests

-- Connection events per format; any of them makes the handshake action read the player.
local CONNECTION_EVENTS = {
    ["connect"] = true, ["disconnect"] = true,
    ["connection.opened"] = true, ["connection.failed"] = true, ["connection.closed"] = true,
}
local CLOSE_EVENTS = { ["disconnect"] = true, ["connection.closed"] = true }

local webhooks = {}
local want_connections, want_close, want_player = false, false, false
local queue = core.queue()
local dropped = 0

-- Delivery counters per webhook id, reported by "obsidian webhooks stats" for obsidian's metrics. They are
-- kept across config reloads, so they only grow while HAProxy runs.
local stats = {}
local function stat(id)
    local s = stats[id]
    if s == nil then
        s = { succeeded = 0, failed = 0, dropped = 0 }
        stats[id] = s
    end
    return s
end

function obsidian.want_player()
    return want_player
end

-- Loading ---------------------------------------------------------------------------------------------------

local function load_config()
    if CONFIG == nil then
        return {}
    end
    -- An empty environment: the file is data and cannot call anything.
    local chunk, err = loadfile(CONFIG, "t", {})
    if not chunk then
        return nil, err
    end
    local ok, conf = pcall(chunk)
    if not ok then
        return nil, conf
    end
    if type(conf) ~= "table" or type(conf.webhooks) ~= "table" then
        return nil, "webhook config must return { webhooks = {...} }"
    end
    return conf.webhooks
end

local function apply(list)
    local connections, close, player = false, false, false
    for _, w in ipairs(list) do
        for event in pairs(w.events) do
            connections = connections or CONNECTION_EVENTS[event] == true
            close = close or CLOSE_EVENTS[event] == true
            player = player or event == "route.wake"
        end
    end
    webhooks, want_connections, want_close, want_player = list, connections, close, connections or player
end

do
    local list, err = load_config()
    if not list then
        error("webhooks: " .. tostring(err))
    end
    apply(list)
end

-- JSON ------------------------------------------------------------------------------------------------------

local function json_string(s)
    return '"' .. s:gsub('[%c"\\\128-\255]', function(c)
        if c == '"' then return '\\"' end
        if c == "\\" then return "\\\\" end
        if c == "\n" then return "\\n" end
        if c == "\r" then return "\\r" end
        if c == "\t" then return "\\t" end
        return string.format("\\u%04x", c:byte())
    end) .. '"'
end

-- object builds a JSON object from a list of {key, value} pairs, in order. Values are strings, numbers,
-- booleans, or already encoded JSON (wrapped with raw); nil values are left out.
local RAW = {}
local function raw(json) return { [RAW] = json } end

local function object(fields)
    local out = {}
    for _, kv in ipairs(fields) do
        local k, v = kv[1], kv[2]
        if v ~= nil then
            local enc
            if type(v) == "table" then
                enc = v[RAW]
            elseif type(v) == "string" then
                enc = json_string(v)
            elseif type(v) == "boolean" then
                enc = v and "true" or "false"
            else
                enc = string.format("%d", v)
            end
            out[#out + 1] = json_string(k) .. ":" .. enc
        end
    end
    return raw("{" .. table.concat(out, ",") .. "}")
end

local function timestamp()
    local t = core.now()
    return os.date("!%Y-%m-%dT%H:%M:%S", t.sec) .. string.format(".%06dZ", t.usec)
end

-- Events ----------------------------------------------------------------------------------------------------
--
-- An event is a table:
--   kind      "open" | "fail" | "close" | "route" | "default-route"
--   action    for route events: "created" | "updated" | "deleted"; default-route: "set" | "deleted"
--   time      RFC 3339 timestamp
--   host      hostname the client connected with (connection events) or of the route
--   backend   backend as configured, "host:port"
--   ...       connection details (see from_txn)

-- backend_of turns a map entry ("ip/<addr>/<port>" or "dns/<name>/<port>") into "host:port".
local function backend_of(dst)
    if dst == nil then
        return nil
    end
    local _, host, port = dst:match("^(%a+)/(.+)/(%d+)$")
    if host == nil then
        return nil
    end
    if host:find(":", 1, true) then
        host = "[" .. host .. "]"
    end
    return host .. ":" .. port
end

local INTENTS = { [1] = "status", [2] = "login", [3] = "transfer" }

local function from_txn(txn, kind)
    local state = txn:get_var("txn.mc_state")
    local dst = txn:get_var("txn.mc_dst")
    return {
        kind = kind,
        time = timestamp(),
        host = txn:get_var("txn.mc_host"),
        protocol = txn:get_var("txn.mc_protocol"),
        intent = txn:get_var("txn.mc_legacy") and "legacy-status" or INTENTS[state],
        player_name = txn:get_var("txn.mc_player_name"),
        player_uuid = txn:get_var("txn.mc_player_uuid"),
        client_ip = txn.f:src(),
        client_port = txn.f:src_port(),
        route = txn:get_var("txn.mc_route"),
        backend = backend_of(dst),
        ip = txn:get_var("txn.mc_ip"),
        port = dst and tonumber(dst:match("/(%d+)$")),
    }
end

-- mc-router's payload (WebhookNotifierPayload in mc-router's server/webhook_notifier.go).
local MCROUTER_EVENT = {
    open = "connect", fail = "connect", close = "disconnect",
    ["route created"] = "route-added", ["route updated"] = "route-added", ["route deleted"] = "route-removed",
    ["default-route set"] = "default-route-set", ["default-route deleted"] = "default-route-removed",
}

local function mcrouter_body(ev)
    local status, err = "success", nil
    if ev.kind == "fail" then
        if ev.reason == "no-route" then
            status, err = "missing-backend", "No backend found"
        else
            status, err = "failed-backend-connection", ev.reason_text
        end
    end
    local client, player
    if ev.client_ip then
        client = object({ { "host", ev.client_ip }, { "port", ev.client_port } })
    end
    if ev.player_name then
        player = object({ { "name", ev.player_name }, { "uuid", ev.player_uuid or "00000000-0000-0000-0000-000000000000" } })
    end
    local server = ev.host or ""
    if ev.kind == "default-route" then
        server = ""
    end
    -- mc-router sends no backend for removals.
    local backend = ev.backend
    if ev.action == "deleted" then
        backend = nil
    end
    return object({
        { "event", MCROUTER_EVENT[ev.name] },
        { "timestamp", ev.time },
        { "status", status },
        { "client", client },
        { "server", server },
        { "player", player },
        { "backend", backend },
        { "error", err },
    })[RAW]
end

-- obsidian's own payload (see docs/webhooks.md).
local OBSIDIAN_EVENT = {
    open = "connection.opened", fail = "connection.failed", close = "connection.closed",
    ["route created"] = "route.created", ["route updated"] = "route.updated", ["route deleted"] = "route.deleted",
    ["default-route set"] = "default-route.set", ["default-route deleted"] = "default-route.deleted",
    ["route idle"] = "route.idle", wake = "route.wake",
}

local function obsidian_body(ev)
    local fields = { { "event", OBSIDIAN_EVENT[ev.name] }, { "time", ev.time } }
    if ev.kind == "route" or ev.kind == "default-route" then
        -- route.idle can be about the default route too (ev.default).
        local default = ev.kind == "default-route" or ev.default == true
        fields[#fields + 1] = { "route", object({
            { "hostname", not default and ev.host or nil },
            { "default", default },
            { "backend", ev.backend },
        }) }
        if ev.idle_ms then
            fields[#fields + 1] = { "idle_ms", ev.idle_ms }
        end
        return object(fields)[RAW]
    end
    fields[#fields + 1] = { "connection", object({
        { "id", ev.id },
        { "client", object({ { "ip", ev.client_ip }, { "port", ev.client_port } }) },
        { "hostname", ev.host },
        { "intent", ev.intent },
        { "protocol", ev.protocol },
    }) }
    if ev.player_name then
        fields[#fields + 1] = { "player", object({ { "name", ev.player_name }, { "uuid", ev.player_uuid } }) }
    end
    if ev.route then
        fields[#fields + 1] = { "route", object({
            { "hostname", ev.route ~= "@default" and ev.route or nil },
            { "default", ev.route == "@default" },
            { "backend", ev.backend },
        }) }
    end
    if ev.ip then
        fields[#fields + 1] = { "backend", object({ { "ip", ev.ip }, { "port", ev.port } }) }
    end
    if ev.kind == "fail" then
        fields[#fields + 1] = { "failure", object({ { "reason", ev.reason }, { "message", ev.reason_text } }) }
    end
    if ev.duration_ms then
        fields[#fields + 1] = { "duration_ms", ev.duration_ms }
    end
    return object(fields)[RAW]
end

local BODIES = { ["mc-router"] = mcrouter_body, obsidian = obsidian_body }
local EVENT_NAMES = { ["mc-router"] = MCROUTER_EVENT, obsidian = OBSIDIAN_EVENT }

local function enqueue(w, body)
    if queue:size() >= QUEUE_LIMIT then
        dropped = dropped + 1
        local s = stat(w.id)
        s.dropped = s.dropped + 1
        if dropped % 1000 == 1 then
            core.Warning(string.format("webhooks: queue full, %d event(s) dropped so far", dropped))
        end
        return
    end
    local headers = {
        ["content-type"] = { "application/json" },
        ["user-agent"] = { "obsidian" },
    }
    for _, h in ipairs(w.headers) do
        headers[h[1]] = { h[2] }
    end
    queue:push({ id = w.id, url = w.url, headers = headers, body = body, timeout = w.timeout })
end

local function emit(ev)
    ev.name = ev.action and (ev.kind .. " " .. ev.action) or ev.kind
    local connection = ev.kind == "open" or ev.kind == "fail" or ev.kind == "close" or ev.kind == "wake"
    for _, w in ipairs(webhooks) do
        local name = EVENT_NAMES[w.format][ev.name]
        if name and w.events[name] and not (connection and w.logins_only and ev.player_name == nil) then
            enqueue(w, BODIES[w.format](ev))
        end
    end
end

-- Sending ---------------------------------------------------------------------------------------------------

local function send(job)
    local hc = core.httpclient()
    local res = hc:post({ url = job.url, headers = job.headers, body = job.body, timeout = job.timeout })
    local s = stat(job.id)
    if res == nil or res.status == nil or res.status == 0 then
        s.failed = s.failed + 1
        core.Warning(string.format("webhooks: %s: request to %s failed", job.id, job.url))
    elseif res.status >= 400 then
        s.failed = s.failed + 1
        core.Warning(string.format("webhooks: %s: %s answered %d", job.id, job.url, res.status))
    else
        s.succeeded = s.succeeded + 1
    end
end

for _ = 1, SENDERS do
    core.register_task(function()
        while true do
            local job = queue:pop_wait()
            local ok, err = pcall(send, job)
            if not ok then
                local s = stat(job.id)
                s.failed = s.failed + 1
                core.Warning("webhooks: " .. tostring(err))
            end
        end
    end)
end

-- Connections -----------------------------------------------------------------------------------------------

local now_ms = function()
    local t = core.now()
    return t.sec * 1000 + t.usec // 1000
end

local Connection = {}
Connection.id = "minecraft webhooks"
Connection.flags = 0
Connection.__index = Connection

function Connection:new()
    return setmetatable({}, Connection)
end

-- connection_id is the id of a connection in its events; route.wake (sleep.lua) and the filter share it.
local function connection_id(txn)
    local id = txn:get_var("txn.mc_conn_id")
    if id == nil then
        id = txn.f:uuid(4)
        txn:set_var("txn.mc_conn_id", id)
    end
    return id
end

-- Sends route.wake for a login that found its server down (called by sleep.lua).
function obsidian.emit_wake(txn)
    local ev = from_txn(txn, "wake")
    ev.id = connection_id(txn)
    emit(ev)
end

function Connection:event(txn, kind)
    local ev = from_txn(txn, kind)
    self.conn_id = self.conn_id or connection_id(txn)
    ev.id = self.conn_id
    return ev
end

function Connection:start_analyze(txn, chn)
    -- Connections answered by minecraft_sleeping (sleep.lua) never reach a server: no connection events.
    if not want_connections or not chn:is_resp() or txn:get_var("txn.mc_sleep") ~= nil then
        return
    end
    -- The response channel starts once the backend connection is established.
    self.opened = now_ms()
    emit(self:event(txn, "open"))
    if want_close then
        -- Keeps the response channel analysed until the connection closes, so end_analyze marks the end.
        filter.register_data_filter(self, chn)
        self.watching = true
    end
end

function Connection:end_analyze(txn, chn)
    if not want_connections or txn:get_var("txn.mc_sleep") ~= nil then
        return
    end
    if chn:is_resp() then
        if self.opened then
            if self.watching then
                local ev = self:event(txn, "close")
                ev.duration_ms = now_ms() - self.opened
                emit(ev)
            end
        elseif txn:get_var("txn.mc_ip") then
            local ev = self:event(txn, "fail")
            ev.reason, ev.reason_text = "backend-unreachable", "failed to connect to the backend"
            emit(ev)
        end
        return
    end
    -- The request channel ends when the tcp-request rules are done: a Minecraft connection that got no
    -- destination was rejected there.
    if txn:get_var("txn.mc_host") == nil and txn:get_var("txn.mc_legacy") == nil then
        return
    end
    if txn:get_var("txn.mc_dst") == nil then
        local ev = self:event(txn, "fail")
        ev.reason, ev.reason_text = "no-route", "no route for the hostname"
        emit(ev)
    elseif txn:get_var("txn.mc_ip") == nil then
        local ev = self:event(txn, "fail")
        ev.reason, ev.reason_text = "dns-failure", "the backend name could not be resolved"
        emit(ev)
    end
end

core.register_filter("minecraft_webhooks", Connection, function(f) return f end)

-- Runtime commands ------------------------------------------------------------------------------------------

core.register_cli({ "obsidian", "webhooks", "reload" }, "obsidian webhooks reload : read the webhook config again",
    function(applet)
        local list, err = load_config()
        if not list then
            applet:send("error: " .. tostring(err) .. "\n")
            return
        end
        apply(list)
        applet:send(string.format("ok: %d webhook(s)\n", #list))
    end)

-- Output: "queue <n>", then "webhook <id> <succeeded> <failed> <dropped>" per configured webhook.
core.register_cli({ "obsidian", "webhooks", "stats" }, "obsidian webhooks stats : webhook delivery counters",
    function(applet)
        local out = { string.format("queue %d", queue:size()) }
        for _, w in ipairs(webhooks) do
            local s = stat(w.id)
            out[#out + 1] = string.format("webhook %s %d %d %d", w.id, s.succeeded, s.failed, s.dropped)
        end
        applet:send(table.concat(out, "\n") .. "\n")
    end)

-- obsidian event route <created|updated|deleted> <hostname> <backend>
-- obsidian event route idle <hostname|@default> <backend> <idle ms>
-- obsidian event default-route <set|deleted> <backend>
core.register_cli({ "obsidian", "event" }, "obsidian event <route|default-route> <action> ... : send a webhook event",
    function(applet, _, _, kind, action, a, b, c)
        local ev = { kind = kind, action = action, time = timestamp() }
        if kind == "route" and (action == "created" or action == "updated" or action == "deleted") and a and b then
            ev.host, ev.backend = a, b
        elseif kind == "route" and action == "idle" and a and b and tonumber(c) then
            ev.host, ev.backend, ev.idle_ms = a, b, math.tointeger(tonumber(c))
            ev.default = a == "@default"
        elseif kind == "default-route" and (action == "set" or action == "deleted") and a then
            ev.backend = a
        else
            applet:send("error: usage: obsidian event route <created|updated|deleted> <hostname> <backend> | " ..
                "route idle <hostname|@default> <backend> <idle ms> | default-route <set|deleted> <backend>\n")
            return
        end
        emit(ev)
        applet:send("ok\n")
    end)
