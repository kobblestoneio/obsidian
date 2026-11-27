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
--
-- No variable is set for data that is not a Minecraft handshake; the frontend rejects those.

local MAX_PACKET = 1100 -- Handshake: id + protocol + string(255 UTF-16 units, <= 1020 bytes) + port + state
local MAX_HOST = 1020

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

-- Returns "ok", host, protocol, port, state | "more" | "legacy" | "invalid".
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
    return "ok", host, protocol, port, state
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
    local status, host, protocol, port, state = parse(data)

    if status == "more" then
        local started = txn:get_priv()
        if started == nil then
            started = now_ms()
            txn:set_priv(started)
        end
        -- HAProxy calls the action again when more data arrives, and a last time when the inspect-delay
        -- expires. That last call cannot yield, so give up just before it.
        if txn.req:may_recv() and now_ms() - started < tonumber(timeout) - 10 then
            return act.YIELD
        end
        return act.CONTINUE
    end

    if status == "ok" then
        txn:set_var("txn.mc_host", normalize(host))
        txn:set_var("txn.mc_protocol", protocol)
        txn:set_var("txn.mc_port", port)
        txn:set_var("txn.mc_state", state)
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
