-- Servers that are not up (requires HAProxy >= 3.1): the offline MOTD and the wake option.
--
-- Routes with the wake option or an offline MOTD are listed in the file given as first argument to lua-load,
-- written by obsidian; the runtime command "obsidian wake reload" reads it again. The second argument is "1" when
-- backends expect a PROXY protocol header.
--
-- For such a route, a connection that finds no player online through the route checks first whether the
-- server answers a status ping (minecraft_wake, in the backend, so its inspect-delay can cover the hold):
--   * the server answers: the connection is routed as usual;
--   * server list ping: the minecraft_sleeping service answers it with the route's offline MOTD;
--   * login or transfer, only with the wake option: a route.wake webhook event is sent, and the connection waits
--     until the server answers, then is routed as usual. When the hold time runs out first, minecraft_sleeping
--     disconnects the player with the route's message. Without the wake option, logins are routed as usual.
--
-- Data of the client is never consumed before the connection is routed: the actions only peek and sleep. Only
-- minecraft_sleeping, which replaces the server, reads the client's packets.

local CONFIG = table.pack(...)[1]
local PROXY = table.pack(...)[2] == "1"

local PROBE_CONNECT_TIMEOUT = 0.25 -- seconds; HAProxy retries a failed connect 3 times, ~1 s in total
local PROBE_READ_TIMEOUT = 2       -- seconds for the server to answer the status request
local PROBE_TTL_MS = 5000          -- how long a probe result is reused
local HOLD_INTERVAL_MS = 1000      -- probes while a login waits
local WAKE_INTERVAL_MS = 10000     -- at most one route.wake per route in this time

-- route key (hostname or "@default") -> { wake = bool, hold = ms, offline_motd = string or nil, message }; routes
-- without the wake option have an offline_motd and nothing else.
local routes = {}
local state = {}  -- route key -> { up = bool, at = ms of the probe, woken = ms of the last route.wake }

local function now_ms()
    local t = core.now()
    return t.sec * 1000 + t.usec // 1000
end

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
    if type(conf) ~= "table" or type(conf.routes) ~= "table" then
        return nil, "wake config must return { routes = {...} }"
    end
    return conf.routes
end

do
    local list, err = load_config()
    if not list then
        error("wake: " .. tostring(err))
    end
    routes = list
end

-- Minecraft packets ----------------------------------------------------------------------------------------

local function varint(v)
    local out = {}
    v = v & 0xFFFFFFFF
    repeat
        local b = v & 0x7F
        v = v >> 7
        if v ~= 0 then
            b = b | 0x80
        end
        out[#out + 1] = string.char(b)
    until v == 0
    return table.concat(out)
end

local function mc_string(s)
    return varint(#s) .. s
end

local function packet(id, payload)
    local body = varint(id) .. payload
    return varint(#body) .. body
end

-- json_string quotes s as a JSON string. Unlike webhooks.lua's, it keeps UTF-8 as it is (obsidian only
-- accepts valid UTF-8 texts), so MOTDs can carry any characters.
local function json_string(s)
    return '"' .. s:gsub('[%c"\\]', function(c)
        if c == '"' then return '\\"' end
        if c == "\\" then return "\\\\" end
        return string.format("\\u%04x", c:byte())
    end) .. '"'
end

-- PROXY protocol v2 header with the LOCAL command: the probe's own connection, no client address.
local PROXY_LOCAL = "\r\n\r\n\0\r\nQUIT\n" .. string.char(0x20, 0x00, 0x00, 0x00)

-- Probing --------------------------------------------------------------------------------------------------

-- read_varint reads a VarInt with read(n), which returns n bytes or nil.
local function read_varint(read)
    local value, shift = 0, 0
    for _ = 1, 5 do
        local b = read(1)
        if b == nil or b == "" then
            return nil
        end
        b = b:byte()
        value = value | ((b & 0x7F) << shift)
        if b & 0x80 == 0 then
            return value
        end
        shift = shift + 7
    end
    return nil
end

local MAX_STATUS = 65536 -- status responses carry the favicon, often 10-20 KB

-- version_of returns the version object of a status response as JSON, when it is simple enough to repeat
-- verbatim: {"name":"Paper 1.21.4","protocol":769}.
local function version_of(json)
    local obj = json:match('"version"%s*:%s*(%b{})')
    if obj == nil then
        return nil
    end
    local name = obj:match('"name"%s*:%s*"([^"\\]*)"')
    local protocol = tonumber(obj:match('"protocol"%s*:%s*(-?%d+)'))
    if name == nil or protocol == nil or #name > 128 then
        return nil
    end
    return string.format('{"name":%s,"protocol":%d}', json_string(name), protocol)
end

-- probe sends a server list ping and reports whether the server started answering it, and the version
-- object of its answer (nil when it could not be read).
local function probe(ip, port, host, protocol)
    local s = core.tcp()
    s:settimeout(PROBE_CONNECT_TIMEOUT)
    if not s:connect(ip, port) then
        s:close()
        return false
    end
    s:settimeout(PROBE_READ_TIMEOUT)
    local handshake = packet(0, varint(protocol) .. mc_string(host) .. string.char(port >> 8, port & 0xFF) .. varint(1))
    if not s:send((PROXY and PROXY_LOCAL or "") .. handshake .. packet(0, "")) then
        s:close()
        return false
    end
    local read = function(n) return s:receive(n) end
    local length = read_varint(read)
    if length == nil then
        s:close()
        return false
    end
    -- The server answered: it is up. The rest is only for repeating its version while it is down.
    local version
    if length > 0 and length <= MAX_STATUS and read_varint(read) == 0 then
        local size = read_varint(read)
        local json = size and size > 0 and size < length and s:receive(size)
        if json then
            version = version_of(json)
        end
    end
    s:close()
    return true, version
end

local function route_state(key)
    local st = state[key]
    if st == nil then
        st = {}
        state[key] = st
    end
    return st
end

-- up probes the route's server, reusing a result younger than max_age.
local function up(st, txn, max_age)
    local now = now_ms()
    if st.at ~= nil and now - st.at < max_age then
        return st.up
    end
    local ip = txn:get_var("txn.mc_ip")
    local dst = txn:get_var("txn.mc_dst")
    local port = dst and tonumber(dst:match("/(%d+)$"))
    local result, version = false, nil
    if ip ~= nil and port ~= nil then
        result, version = probe(tostring(ip), port, txn:get_var("txn.mc_host") or "localhost", txn:get_var("txn.mc_protocol") or 0)
    end
    st.up, st.at = result, now_ms()
    if version ~= nil then
        st.version = version -- kept while the server is down
    end
    return result
end

-- Actions --------------------------------------------------------------------------------------------------

-- In the frontend: marks the connections minecraft_wake checks: those of routes with the wake option, and server
-- list pings of routes with an offline MOTD. They reach the backend even when their backend name did not resolve
-- (a stopped server may have no address); other connections, logins to routes without the wake option included,
-- are routed (or rejected) as usual.
core.register_action("minecraft_wake_check", { "tcp-req" }, function(txn)
    local w = routes[txn:get_var("txn.mc_route") or ""]
    if w ~= nil and txn:get_var("txn.mc_legacy") == nil
        and (w.wake or (w.offline_motd ~= nil and txn:get_var("txn.mc_state") == 1)) then
        txn:set_var("txn.mc_offline", true)
    end
    return act.CONTINUE
end, 0)

-- In the backend, for connections marked by minecraft_wake_check (txn.mc_offline). txn.mc_players is the number
-- of players online through the route; with players online the server is up and nothing is checked.
core.register_action("minecraft_wake", { "tcp-req" }, function(txn)
    local key = txn:get_var("txn.mc_route")
    local w = routes[key]
    if w == nil or (tonumber(txn:get_var("txn.mc_players")) or 0) > 0 then
        return act.CONTINUE
    end
    local st = route_state(key)
    if up(st, txn, PROBE_TTL_MS) then
        return act.CONTINUE
    end

    if txn:get_var("txn.mc_state") == 1 then
        if w.offline_motd ~= nil then
            txn:set_var("txn.mc_sleep", w.offline_motd)
        end
        return act.CONTINUE
    end
    if not w.wake then
        return act.CONTINUE
    end

    if st.woken == nil or now_ms() - st.woken >= WAKE_INTERVAL_MS then
        st.woken = now_ms()
        obsidian.emit_wake(txn)
    end
    -- Without an address (the name does not resolve while the server is down), readiness can't be checked.
    if txn:get_var("txn.mc_ip") ~= nil then
        local deadline = now_ms() + w.hold
        while now_ms() < deadline do
            core.msleep(math.min(HOLD_INTERVAL_MS, deadline - now_ms()))
            if up(st, txn, HOLD_INTERVAL_MS - 100) then
                return act.CONTINUE
            end
        end
    end
    txn:set_var("txn.mc_sleep", w.message)
    return act.CONTINUE
end, 0)

-- Service --------------------------------------------------------------------------------------------------

-- read_packet reads one packet: id, payload; nil when the client closed or sent something too large.
local function read_packet(applet)
    local length, shift = 0, 0
    for i = 1, 5 do
        local b = applet:receive(1)
        if b == nil or b == "" then
            return nil
        end
        b = b:byte()
        length = length | ((b & 0x7F) << shift)
        if b & 0x80 == 0 then
            break
        end
        if i == 5 then
            return nil
        end
        shift = shift + 7
    end
    if length < 1 or length > 4096 then
        return nil
    end
    local body = applet:receive(length)
    if body == nil or #body < length then
        return nil
    end
    -- Packet ids used here are below 0x80: one byte.
    return body:byte(1), body:sub(2)
end

-- Answers in place of a server that is down: a status response with txn.mc_sleep as MOTD, or a login
-- disconnect with txn.mc_sleep as reason.
core.register_service("minecraft_sleeping", "tcp", function(applet)
    local text = json_string(applet:get_var("txn.mc_sleep") or "")
    if read_packet(applet) == nil then -- the handshake
        return
    end
    if applet:get_var("txn.mc_state") ~= 1 then
        applet:send(packet(0, mc_string('{"text":' .. text .. '}')))
        return
    end
    if read_packet(applet) ~= 0 then -- status request
        return
    end
    -- The server's own version when a probe saw it; otherwise the client's, so it shows as compatible.
    local st = state[applet:get_var("txn.mc_route") or ""]
    local version = st and st.version or
        string.format('{"name":"Obsidian","protocol":%d}', tonumber(applet:get_var("txn.mc_protocol")) or 0)
    applet:send(packet(0, mc_string(string.format(
        '{"version":%s,"players":{"max":0,"online":0},"description":{"text":%s}}', version, text))))
    local id, payload = read_packet(applet)
    if id == 1 then
        applet:send(packet(1, payload))
    end
end)

-- Runtime commands -----------------------------------------------------------------------------------------

core.register_cli({ "obsidian", "wake", "reload" }, "obsidian wake reload : read the wake config again",
    function(applet)
        local list, err = load_config()
        if not list then
            applet:send("error: " .. tostring(err) .. "\n")
            return
        end
        routes = list
        local n = 0
        for key in pairs(state) do
            if list[key] == nil then
                state[key] = nil
            end
        end
        for _ in pairs(list) do
            n = n + 1
        end
        applet:send(string.format("ok: %d route(s)\n", n))
    end)
