-- Minecraft handshake inspection for HAProxy (requires HAProxy >= 3.1).
--
-- The action peeks at the start of the client stream without consuming it, so HAProxy forwards the
-- untouched bytes to the backend. It sets these transaction variables:
--
--   txn.mc_host      normalized hostname the client connected with (lowercase, without the Forge/FML
--                    marker and trailing dots)
--   txn.mc_protocol  protocol version number
--   txn.mc_port      port the client connected with
--   txn.mc_state     next state: 1 = status (server list ping), 2 = login, 3 = transfer
--   txn.mc_legacy    set for a pre-1.7 server list ping (0xFE), which carries no usable hostname
--   txn.mc_player_name, txn.mc_player_uuid
--                    the player from the Login Start packet that follows a login handshake; only read
--                    while a webhook needs it (obsidian.want_player), the UUID only when the client sent one
--
-- No variable is set for data that is not a Minecraft handshake; the frontend rejects those.

-- Shared with webhooks.lua (both files run in the same Lua state).
obsidian = obsidian or {}
obsidian.want_player = obsidian.want_player or function() return false end

local MAX_PACKET = 1100 -- Handshake: id + protocol + string(255 UTF-16 units, <= 1020 bytes) + port + state
local MAX_HOST = 1020
local MAX_LOGIN_PACKET = 4096 -- Login Start: name, and on 1.19-1.19.2 an optional public key and signature
local PLAYER_WAIT_MS = 1000 -- how long to wait for Login Start after the handshake

-- Reads a VarInt starting at pos (1-based). Returns value, next position; or nil, "short" when the data
-- ends before the VarInt does; or nil, "bad" for a VarInt longer than 5 bytes.
local function varint(data, pos, last)
    local value, shift = 0, 0
    for i = 0, 4 do
        local p = pos + i
        if p > last then
            return nil, "short"
        end
        local b = data:byte(p)
        value = value | ((b & 0x7F) << shift)
        if b & 0x80 == 0 then
            if value >= 0x80000000 then
                value = value - 0x100000000
            end
            return value, p + 1
        end
        shift = shift + 7
    end
    return nil, "bad"
end

-- Returns "ok", host, protocol, port, state, position after the packet | "more" | "legacy" | "invalid".
local function parse(data)
    local n = #data
    if n == 0 then
        return "more"
    end
    if data:byte(1) == 0xFE then
        return "legacy"
    end

    local length, p = varint(data, 1, n)
    if length == nil then
        return p == "short" and "more" or "invalid"
    end
    if length < 1 or length > MAX_PACKET then
        return "invalid"
    end
    -- The packet id follows the length; checking it early rejects other protocols without waiting.
    if n >= p and data:byte(p) ~= 0 then
        return "invalid"
    end
    local last = p + length - 1
    if n < last then
        return "more"
    end

    -- The whole packet is buffered from here on, so running out of bytes means it is malformed.
    local id, protocol, hostlen, state
    id, p = varint(data, p, last)
    if id ~= 0 then
        return "invalid"
    end
    protocol, p = varint(data, p, last)
    if protocol == nil then
        return "invalid"
    end
    hostlen, p = varint(data, p, last)
    if hostlen == nil or hostlen < 0 or hostlen > MAX_HOST or p + hostlen - 1 > last then
        return "invalid"
    end
    local host = data:sub(p, p + hostlen - 1)
    p = p + hostlen
    if p + 1 > last then
        return "invalid"
    end
    local port = (data:byte(p) << 8) | data:byte(p + 1)
    p = p + 2
    state = varint(data, p, last)
    if state == nil then
        return "invalid"
    end
    return "ok", host, protocol, port, state, last + 1
end

local function format_uuid(raw)
    local hex = raw:gsub(".", function(c) return string.format("%02x", c:byte()) end)
    return hex:sub(1, 8) .. "-" .. hex:sub(9, 12) .. "-" .. hex:sub(13, 16) .. "-" .. hex:sub(17, 20) .. "-" ..
        hex:sub(21, 32)
end

-- Parses the Login Start packet at pos. Returns "ok", name, uuid (nil when the client sent none) |
-- "more" | "invalid". The layout depends on the protocol version, as in mc-router's DecodeLoginStart:
-- 1.19-1.19.2 (759-760) may carry key and signature data, 1.19.2-1.20.1 (760-763) an optional UUID,
-- and 1.20.2 (764) and later always a UUID.
local function parse_login(data, pos, protocol)
    local n = #data
    if pos > n then
        return "more"
    end
    local length, p = varint(data, pos, n)
    if length == nil then
        return p == "short" and "more" or "invalid"
    end
    if length < 1 or length > MAX_LOGIN_PACKET then
        return "invalid"
    end
    local last = p + length - 1
    if n < last then
        return "more"
    end
    local id, namelen
    id, p = varint(data, p, last)
    if id ~= 0 then
        return "invalid"
    end
    namelen, p = varint(data, p, last)
    if namelen == nil or namelen < 1 or namelen > 64 or p + namelen - 1 > last then
        return "invalid"
    end
    local name = data:sub(p, p + namelen - 1)
    p = p + namelen

    if protocol >= 759 and protocol <= 760 then
        if p > last then
            return "invalid"
        end
        local has_signature = data:byte(p) == 1
        p = p + 1
        if has_signature then
            p = p + 8 -- expiry time
            for _ = 1, 2 do -- public key, then signature
                local size
                size, p = varint(data, p, last)
                if size == nil or size < 0 then
                    return "invalid"
                end
                p = p + size
            end
            if p - 1 > last then
                return "invalid"
            end
        end
    end

    local has_uuid = protocol >= 764
    if protocol >= 760 and protocol < 764 then
        if p > last then
            return "invalid"
        end
        has_uuid = data:byte(p) == 1
        p = p + 1
    end
    local uuid
    if has_uuid then
        if p + 15 > last then
            return "invalid"
        end
        uuid = format_uuid(data:sub(p, p + 15))
    end
    return "ok", name, uuid
end

-- Forge appends "\0FML\0" (or FML2/FML3), some clients a trailing dot (absolute DNS name).
local function normalize(host)
    local nul = host:find("\0", 1, true)
    if nul then
        host = host:sub(1, nul - 1)
    end
    host = host:gsub("%.+$", "")
    return host:lower()
end

local function now_ms()
    local t = core.now()
    return t.sec * 1000 + t.usec // 1000
end

-- Argument: the handshake timeout in milliseconds, equal to the frontend's tcp-request inspect-delay.
core.register_action("minecraft_handshake", { "tcp-req" }, function(txn, timeout)
    local data = txn.req:data() or ""
    local status, host, protocol, port, state, rest = parse(data)

    local priv = txn:get_priv()
    if priv == nil then
        priv = { started = now_ms() }
        txn:set_priv(priv)
    end
    -- HAProxy calls the action again when more data arrives, and a last time when the inspect-delay
    -- expires. That last call cannot yield, so waiting always stops just before it.
    local function can_wait()
        return txn.req:may_recv() and now_ms() - priv.started < tonumber(timeout) - 10
    end

    if status == "more" then
        return can_wait() and act.YIELD or act.CONTINUE
    end

    if status == "ok" then
        txn:set_var("txn.mc_host", normalize(host))
        txn:set_var("txn.mc_protocol", protocol)
        txn:set_var("txn.mc_port", port)
        txn:set_var("txn.mc_state", state)
        if state == 2 and obsidian.want_player() then
            local login, name, uuid = parse_login(data, rest, protocol)
            if login == "more" then
                -- Clients send Login Start right after the handshake; wait for it only briefly.
                priv.handshake_done = priv.handshake_done or now_ms()
                if can_wait() and now_ms() - priv.handshake_done < PLAYER_WAIT_MS then
                    return act.YIELD
                end
            elseif login == "ok" then
                txn:set_var("txn.mc_player_name", name)
                if uuid then
                    txn:set_var("txn.mc_player_uuid", uuid)
                end
            end
        end
    elseif status == "legacy" then
        txn:set_var("txn.mc_legacy", true)
    end
    return act.CONTINUE
end, 1)

-- Last good DNS answer per backend name. do-resolve only caches answers for "hold valid" and fails as soon
-- as the DNS server does; these two actions keep routing to the last known address for up to the stale
-- time instead. lua-load runs one Lua state for all threads, so the table is shared by every connection.
local dns_cache = {} -- name -> { ip = string, at = ms of the last good answer, failed = ms of the last failure }

-- Runs before do-resolve. Argument: hold time in milliseconds. After a failed lookup, connections use the
-- stale answer directly for the hold time, so a DNS outage does not add a resolver timeout to each of them.
core.register_action("minecraft_dns_before", { "tcp-req" }, function(txn, hold)
    local entry = dns_cache[txn:get_var("txn.mc_name")]
    if entry ~= nil and entry.failed ~= nil and now_ms() - entry.failed < tonumber(hold) then
        txn:set_var("txn.mc_ip", entry.ip)
        txn:set_var("txn.mc_dns_stale", true)
    end
    return act.CONTINUE
end, 1)

-- Runs after do-resolve. Argument: stale time in milliseconds.
core.register_action("minecraft_dns_after", { "tcp-req" }, function(txn, stale)
    local name = txn:get_var("txn.mc_name")
    local now = now_ms()
    if txn:get_var("txn.mc_ip") ~= nil then
        dns_cache[name] = { ip = tostring(txn:get_var("txn.mc_ip")), at = now }
        return act.CONTINUE
    end
    local entry = dns_cache[name]
    if entry == nil then
        return act.CONTINUE
    end
    if now - entry.at >= tonumber(stale) then
        dns_cache[name] = nil
        return act.CONTINUE
    end
    entry.failed = now
    txn:set_var("txn.mc_ip", entry.ip)
    txn:set_var("txn.mc_dns_stale", true)
    return act.CONTINUE
end, 1)
