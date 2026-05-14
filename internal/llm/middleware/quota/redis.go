package quota

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisLimiter implements Limiter against a shared Redis instance. The
// token-bucket math runs inside a single atomic Lua script (no
// round-trip races between read-state and write-state), so a fleet of
// gateway processes can share buckets safely.
//
// Storage layout (per key K):
//
//	quota:K           HASH { tokens, last_refill_us }   bucket state
//	quota:cfg:K       HASH { capacity, rate }           policy
//
// Reservations are modeled as an immediate debit; the returned
// Reservation handle holds the amount reserved so Settle() can refund
// or top up by the difference.
type RedisLimiter struct {
	client redis.UniversalClient
}

// NewRedisLimiter wraps an existing go-redis client.
func NewRedisLimiter(c redis.UniversalClient) *RedisLimiter {
	return &RedisLimiter{client: c}
}

// luaTake atomically refills the bucket from the elapsed time since
// last_refill, then debits `n` tokens if available. Returns:
//   {1, current_tokens}        on success
//   {0, retry_after_micros}    on refusal
//   {-1}                       when bucket is unconfigured (= unbounded)
const luaTake = `
local stateKey = KEYS[1]
local cfgKey   = KEYS[2]
local n        = tonumber(ARGV[1])
local nowUs    = tonumber(ARGV[2])

local cfg = redis.call('HMGET', cfgKey, 'capacity', 'rate')
local capacity = tonumber(cfg[1])
local rate     = tonumber(cfg[2])
if capacity == nil or rate == nil then
    return {-1, 0}
end

local state = redis.call('HMGET', stateKey, 'tokens', 'last_refill_us')
local tokens = tonumber(state[1])
local last   = tonumber(state[2])
if tokens == nil then
    tokens = capacity
    last   = nowUs
end
local elapsedUs = nowUs - last
if elapsedUs > 0 then
    local refill = (elapsedUs / 1000000.0) * rate
    tokens = math.min(capacity, tokens + refill)
    last = nowUs
end

if tokens >= n then
    tokens = tokens - n
    redis.call('HMSET', stateKey, 'tokens', tokens, 'last_refill_us', last)
    redis.call('PEXPIRE', stateKey, 86400000)  -- 24h idle TTL
    return {1, tostring(tokens)}
end

-- Compute Retry-After in micros to recover the deficit.
local deficit = n - tokens
local waitUs = 0
if rate > 0 then
    waitUs = math.floor((deficit / rate) * 1000000.0)
end
-- Persist refilled-but-not-debited state so the next call picks up.
redis.call('HMSET', stateKey, 'tokens', tokens, 'last_refill_us', last)
redis.call('PEXPIRE', stateKey, 86400000)
return {0, tostring(waitUs)}
`

// luaRefund credits `n` tokens back, capped at capacity.
const luaRefund = `
local stateKey = KEYS[1]
local cfgKey   = KEYS[2]
local n        = tonumber(ARGV[1])

local cfg = redis.call('HMGET', cfgKey, 'capacity', 'rate')
local capacity = tonumber(cfg[1])
if capacity == nil then
    return {-1, 0}
end
local state = redis.call('HMGET', stateKey, 'tokens', 'last_refill_us')
local tokens = tonumber(state[1])
if tokens == nil then
    return {0, "0"}
end
tokens = math.min(capacity, tokens + n)
redis.call('HSET', stateKey, 'tokens', tokens)
return {1, tostring(tokens)}
`

var (
	takeScript   = redis.NewScript(luaTake)
	refundScript = redis.NewScript(luaRefund)
)

// Configure stores the bucket's capacity and rate in Redis. Buckets
// are lazily created on first Take.
func (l *RedisLimiter) Configure(k Key, cfg Config) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfgKey := "quota:cfg:" + k.String()
	stateKey := "quota:" + k.String()
	pipe := l.client.TxPipeline()
	pipe.HSet(ctx, cfgKey, map[string]any{
		"capacity": cfg.Capacity,
		"rate":     cfg.RefillRate,
	})
	// Initialize the bucket at full capacity so a brand-new tenant has
	// budget to spend on first call.
	pipe.HSet(ctx, stateKey, map[string]any{
		"tokens":         cfg.Capacity,
		"last_refill_us": time.Now().UnixMicro(),
	})
	pipe.Expire(ctx, cfgKey, 24*time.Hour)
	pipe.Expire(ctx, stateKey, 24*time.Hour)
	_, _ = pipe.Exec(ctx)
}

func (l *RedisLimiter) Take(ctx context.Context, k Key, n float64) error {
	if n < 0 {
		return fmt.Errorf("quota: take negative not allowed (got %f)", n)
	}
	cfgKey := "quota:cfg:" + k.String()
	stateKey := "quota:" + k.String()
	now := time.Now().UnixMicro()
	res, err := takeScript.Run(ctx, l.client, []string{stateKey, cfgKey}, n, now).Result()
	if err != nil {
		return fmt.Errorf("quota redis: take script: %w", err)
	}
	arr, ok := res.([]any)
	if !ok || len(arr) < 1 {
		return fmt.Errorf("quota redis: unexpected script result: %v", res)
	}
	status := toInt64(arr[0])
	switch status {
	case -1:
		// Unconfigured = unbounded.
		return nil
	case 1:
		return nil
	case 0:
		retryUs := toInt64(arr[1])
		return &ErrLimited{
			Key:        k,
			Need:       n,
			Available:  0,
			RetryAfter: time.Duration(retryUs) * time.Microsecond,
		}
	default:
		return fmt.Errorf("quota redis: unexpected status %d", status)
	}
}

func (l *RedisLimiter) Reserve(ctx context.Context, k Key, n float64) (Reservation, error) {
	if err := l.Take(ctx, k, n); err != nil {
		return nil, err
	}
	return &redisReservation{limiter: l, key: k, reserved: n}, nil
}

// refund credits tokens back via the refund Lua script.
func (l *RedisLimiter) refund(ctx context.Context, k Key, n float64) error {
	cfgKey := "quota:cfg:" + k.String()
	stateKey := "quota:" + k.String()
	_, err := refundScript.Run(ctx, l.client, []string{stateKey, cfgKey}, n).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("quota redis: refund script: %w", err)
	}
	return nil
}

type redisReservation struct {
	limiter  *RedisLimiter
	key      Key
	reserved float64
	settled  bool
}

func (r *redisReservation) Settle(actual float64) error {
	if r.settled {
		return errors.New("quota: reservation already settled")
	}
	r.settled = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if actual <= r.reserved {
		return r.limiter.refund(ctx, r.key, r.reserved-actual)
	}
	// Overrun: try to debit the extra; if insufficient, surface ErrLimited
	// so audit captures the overrun.
	extra := actual - r.reserved
	return r.limiter.Take(ctx, r.key, extra)
}

// toInt64 coerces the various Lua return-value shapes that go-redis
// surfaces (int64, json.Number, string) into a single int64.
func toInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case string:
		var n int64
		_, _ = fmt.Sscanf(x, "%d", &n)
		return n
	default:
		return 0
	}
}

// Compile-time check.
var _ Limiter = (*RedisLimiter)(nil)
