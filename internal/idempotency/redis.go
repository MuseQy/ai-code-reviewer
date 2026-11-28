// Package idempotency 提供短时间的入口互斥；永久去重记录仍以 PostgreSQL 为准。
package idempotency

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisGate 只锁住“提交数据库事务”的几毫秒，不锁住整个 AI 审查过程。
// 字段只在构造时写入；go-redis 的连接池可供多个请求 goroutine 并发使用。
type RedisGate struct {
	client  *redis.Client
	prefix  string
	ttl     time.Duration
	timeout time.Duration
}

func NewRedisGate(client *redis.Client, prefix string, ttl, timeout time.Duration) *RedisGate {
	return &RedisGate{client: client, prefix: prefix, ttl: ttl, timeout: timeout}
}

func (g *RedisGate) key(delivery string) string {
	// 哈希让键长固定，也避免将外部字符串直接拼成 Redis 命名空间。
	return fmt.Sprintf("%s:delivery:%x", g.prefix, sha256.Sum256([]byte(delivery)))
}

func (g *RedisGate) Acquire(ctx context.Context, delivery, owner string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	// SetNX(..., ttl) 在 Redis 上是一次 SET key owner NX PX/EX 命令。
	// 不能拆成 SETNX + EXPIRE：中途崩溃会留下没有过期时间的锁。
	return g.client.SetNX(ctx, g.key(delivery), owner, g.ttl).Result()
}

var releaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
end
return 0
`)

func (g *RedisGate) Release(ctx context.Context, delivery, owner string) error {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	// 比较 owner 再删除必须原子完成。旧请求超过 TTL 后不能误删新请求的锁。
	// Lua 在 Redis 内执行；0 表示锁已到期或已经属于别人，也是安全结果。
	return releaseScript.Run(ctx, g.client, []string{g.key(delivery)}, owner).Err()
}
