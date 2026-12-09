-- 原子 GCRA（虚拟调度理论到达时间 TAT）分布式限流脚本。
-- KEYS[1]: 限流键（格式 "<prefix><key>"），键值为 "<rps>:<burst>|<tat_us>"。
-- ARGV[1]: rps（每秒速率，<=0 表示不限制直接放行）。
-- ARGV[2]: burst（突发容量，<=0 时回退为 rps）。
-- 返回值: {1, 0} 表示放行；{0, wait_us} 表示拒收及最小等待微秒数。
--
-- 不变量：
-- 1. 使用 Redis 服务端 TIME 与 1700000000 秒 epoch 偏移，保证多副本时钟一致且微秒值落在 Lua 5.1 53-bit double 精确整数区间内；
-- 2. 使用 string.format('%.0f', new_tat) 防止 Lua tostring 输出科学计数法丢失低位微秒；
-- 3. 参数变更或键值损坏时立即按满桶重新起步；
-- 4. NTP 时钟回跳时将 tat 夹逼至 now_us + burst_offset，防止等待时间异常膨胀；
-- 5. 超限拒收时不写 Redis，放行时按回满时长 + 1s 设置 PX 自动清理冷键。

local rps = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
if not rps or rps <= 0 then
	return {1, 0}
end
if not burst or burst <= 0 then
	burst = rps
end

local t = redis.call('TIME')
local now_us = (tonumber(t[1]) - 1700000000) * 1000000 + tonumber(t[2])

local emission = 1000000.0 / rps
local burst_offset = burst * emission
local cfg = tostring(rps) .. ':' .. tostring(burst)

local tat = now_us
local raw = redis.call('GET', KEYS[1])
if raw then
	local sep = string.find(raw, '|', 1, true)
	if sep then
		local stored_cfg = string.sub(raw, 1, sep - 1)
		local stored_tat = tonumber(string.sub(raw, sep + 1))
		if stored_cfg == cfg and stored_tat then
			tat = stored_tat
			if tat > now_us + burst_offset then
				tat = now_us + burst_offset
			end
		end
	end
end

local base = tat
if now_us > base then
	base = now_us
end
local new_tat = base + emission
local allow_at = new_tat - burst_offset

if now_us < allow_at then
	local wait_us = math.ceil(allow_at - now_us)
	if wait_us < 1 then
		wait_us = 1
	end
	return {0, wait_us}
end

local ttl_ms = math.ceil((new_tat - now_us) / 1000.0) + 1000
if ttl_ms < 1000 then
	ttl_ms = 1000
end
redis.call('SET', KEYS[1], cfg .. '|' .. string.format('%.0f', new_tat), 'PX', ttl_ms)
return {1, 0}
