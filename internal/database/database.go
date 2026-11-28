// Package database 管理连接池和安全错误分类；不包含审查业务或建表逻辑。
package database

import (
	"context"      // 让连接和查询遵守超时。
	"database/sql" // 标准库连接池与事务 API。
	"errors"       // 提取驱动错误的稳定 SQLSTATE。
	"fmt"          // 生成不含连接串、密码和 SQL 参数的诊断。
	"time"         // 配置连接生命周期。

	"ai-code-reviewer/internal/model"
	"github.com/jackc/pgx/v5"        // 解析 PostgreSQL 连接配置。
	"github.com/jackc/pgx/v5/pgconn" // 识别 PostgreSQL 错误码。
	"github.com/jackc/pgx/v5/stdlib" // 把 pgx 适配为 database/sql 驱动。
)

// Options 是数据库自身需要的配置，不依赖完整应用 Config。
type Options struct {
	URL         string        // PostgreSQL URL，可能含密码，绝不直接打印。
	MaxOpen     int           // 最多同时建立的连接数。
	MaxIdle     int           // 最多保留的空闲连接数。
	MaxLifetime time.Duration // 连接复用的最大寿命。
	Timeout     time.Duration // 启动 Ping 的时间上限。
}

// Open 返回的是连接池，不是一根连接。所有 HTTP 请求共享这一份池。
func Open(ctx context.Context, options Options) (*sql.DB, error) {
	if options.MaxOpen < 1 || options.MaxIdle < 0 || options.MaxIdle > options.MaxOpen || options.MaxLifetime <= 0 || options.Timeout <= 0 {
		return nil, fmt.Errorf("数据库连接池参数不合法")
	}
	cfg, err := pgx.ParseConfig(options.URL) // 只解析，不访问数据库。
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL 格式不合法，请检查配置；连接串已隐藏")
	}
	cfg.ConnectTimeout = options.Timeout       // 限制新建物理连接的时间。
	db := stdlib.OpenDB(*cfg)                  // 注册好的 pgx 驱动提供 SQL 连接池，尚不保证已连通。
	db.SetMaxOpenConns(options.MaxOpen)        // 达到上限时请求等待连接，等待也受 context 控制。
	db.SetMaxIdleConns(options.MaxIdle)        // 用过的连接可归还复用，不是每次请求都重连。
	db.SetConnMaxLifetime(options.MaxLifetime) // 避免永久复用同一物理连接。
	pingCtx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()                                  // 正常结束也及时回收计时器。
	if err := db.PingContext(pingCtx); err != nil { // 真正验证网络、账号、数据库可用性。
		_ = db.Close() // 启动失败也释放已分配资源。
		return nil, SafeError("connect/ping", err)
	}
	return db, nil // 调用者 main 负责在所有请求结束后 Close。
}

// SafeError 只保留操作名、SQLSTATE 和安全的 context 错误，不泄露驱动 Detail/连接串。
func SafeError(operation string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %s: %w", model.ErrPersistence, operation, err) // 两个 %w 均可被 errors.Is 识别。
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("%w: %s (SQLSTATE %s)", model.ErrPersistence, operation, pgErr.Code)
	}
	return fmt.Errorf("%w: %s；检查数据库可达性和配置", model.ErrPersistence, operation)
}
