-- One invocation per budget. Checks never allocate keys or advance expiry.
-- Keep the two halves of a uint64 below Lua's exact integer limit.
local function add(a, b)
    local lo = tonumber(a:sub(11)) + tonumber(b:sub(11))
    local hi = tonumber(a:sub(1, 10)) + tonumber(b:sub(1, 10)) + math.floor(lo / 1e10)
    local sum = string.format("%010d%010d", hi, lo % 1e10)
    if sum > '18446744073709551615' then return '18446744073709551615' end
    return sum
end

local now = tonumber(redis.call('TIME')[1])
local over = {}
local totals = {}
for i, key in ipairs(KEYS) do
    local current = redis.call('GET', key) or '00000000000000000000'
    if #current ~= 20 or current:find("%D") then return redis.error_reply("invalid budget counter") end
    local debit = ARGV[3*i-2]
    if debit ~= '0' then
        current = add(current, debit)
        totals[i] = current
    end
    over[i] = current >= ARGV[3*i-1] and 1 or 0
end
for i, total in pairs(totals) do
    local period = tonumber(ARGV[3*i])
    redis.call('SET', KEYS[i], total, 'EXAT', now - now % period + period)
end
return over
