// Package migrations 将有序 SQL 嵌入程序，记录版本和校验和；只支持向前迁移。
package migrations

import (
	"context"       // 迁移也有总时间上限，锁等待不会无限进行。
	"crypto/sha256" // 检测已应用脚本是否被修改。
	"database/sql"  // 迁移 DDL 和版本记录共用事务。
	"embed"         // 编译时把 SQL 文件打包进二进制。
	"fmt"           // 构造版本错误和打印校验和。
	"strings"       // 统一 CRLF/LF，避免不同系统换行改变校验和。

	"ai-code-reviewer/internal/database"
)

//go:embed *.sql
var files embed.FS // 运行时不依赖启动工作目录，也不从外部下载 SQL。

type migration struct {
	name     string // 如 001_init.sql；文件名就是版本标识。
	sql      string // 完整 SQL 脚本。
	checksum string // 规范化换行后内容的 SHA-256。
}

type State struct {
	Version string // 给命令行展示的文件名。
	Applied bool   // 是否已确认写入 schema_migrations。
}

// queryer 同时由 *sql.DB 和 *sql.Tx 满足，复用读取版本逻辑而不隐藏事务边界。
type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func load() ([]migration, error) {
	entries, err := files.ReadDir(".") // embed 的 ReadDir 按名称排序，因此使用三位数字前缀。
	if err != nil {
		return nil, err
	}
	result := make([]migration, 0, len(entries))
	for index, entry := range entries {
		if !strings.HasPrefix(entry.Name(), fmt.Sprintf("%03d_", index+1)) {
			return nil, fmt.Errorf("迁移文件必须从 001_ 开始连续编号")
		}
		raw, err := files.ReadFile(entry.Name())
		if err != nil {
			return nil, err
		}
		body := strings.ReplaceAll(string(raw), "\r\n", "\n") // Git 在 Windows 上可能转换换行。
		result = append(result, migration{name: entry.Name(), sql: body, checksum: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))})
	}
	return result, nil
}

func applied(ctx context.Context, db queryer) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, database.SafeError("read migrations；请先运行 go run ./cmd/migrate up", err)
	}
	defer rows.Close()
	versions := make(map[string]string)
	for rows.Next() {
		var name, checksum string
		if err := rows.Scan(&name, &checksum); err != nil {
			return nil, database.SafeError("scan migration", err)
		}
		versions[name] = checksum
	}
	if err := rows.Err(); err != nil {
		return nil, database.SafeError("iterate migrations", err)
	}
	return versions, nil
}

// validate 要求数据库中已应用的版本恰好是代码版本的一个前缀，拒绝改旧脚本或旧程序连接新结构。
func validate(all []migration, saved map[string]string) error {
	count := 0       // 统计匹配上的已应用版本。
	pending := false // 一旦出现未应用版本，后面不能又出现已应用版本。
	for _, item := range all {
		checksum, exists := saved[item.name]
		if !exists {
			pending = true
			continue
		}
		if pending || checksum != item.checksum {
			return fmt.Errorf("迁移 %s 的顺序或校验和不匹配；不要修改已应用的 SQL", item.name)
		}
		count++
	}
	if count != len(saved) {
		return fmt.Errorf("数据库含当前代码未知的迁移，请使用对应版本的程序")
	}
	return nil
}

// Up 在一个事务中加锁、建版本表、执行待应用 DDL、记录版本；任何失败都整体回滚。
func Up(ctx context.Context, db *sql.DB) error {
	all, err := load()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return database.SafeError("begin migration", err)
	}
	defer tx.Rollback() // DDL 或版本写入失败时不留下半套表。
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(7224202)`); err != nil {
		return database.SafeError("lock migration", err)
	} // 事务级 advisory lock 随事务释放，防止两个本项目迁移进程同时建表。
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
        version TEXT PRIMARY KEY, checksum TEXT NOT NULL,
        applied_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp())`); err != nil {
		return database.SafeError("create migration table", err)
	}
	saved, err := applied(ctx, tx)
	if err != nil {
		return err
	}
	if err := validate(all, saved); err != nil {
		return err
	}
	for _, item := range all {
		if _, exists := saved[item.name]; exists {
			continue
		} // 已应用版本直接跳过，可重复运行 up。
		if _, err := tx.ExecContext(ctx, item.sql); err != nil {
			return database.SafeError("apply "+item.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, checksum) VALUES ($1,$2)`, item.name, item.checksum); err != nil {
			return database.SafeError("record migration", err)
		}
	}
	return database.SafeError("commit migration", tx.Commit())
}

// Status 是只读检查；首次完全没有版本表时，所有脚本都为 pending。
func Status(ctx context.Context, db *sql.DB) ([]State, error) {
	all, err := load()
	if err != nil {
		return nil, err
	}
	var table sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('schema_migrations')::text`).Scan(&table); err != nil {
		return nil, database.SafeError("find migration table", err)
	}
	saved := map[string]string{}
	if table.Valid {
		saved, err = applied(ctx, db)
		if err != nil {
			return nil, err
		}
	}
	if err := validate(all, saved); err != nil {
		return nil, err
	}
	states := make([]State, 0, len(all))
	for _, item := range all {
		_, exists := saved[item.name]
		states = append(states, State{Version: item.name, Applied: exists})
	}
	return states, nil
}

// Check 供服务启动使用；服务不偷偷自动迁移，也不接受尚未应用的版本。
func Check(ctx context.Context, db *sql.DB) error {
	states, err := Status(ctx, db)
	if err != nil {
		return err
	}
	for _, state := range states {
		if !state.Applied {
			return fmt.Errorf("%s 尚未应用；请先运行 go run ./cmd/migrate up", state.Version)
		}
	}
	return nil
}
