// 迁移是显式操作，和长期运行的 HTTP 服务分成两个入口。
package main

import (
	"context" // 给连接、锁等待、DDL 设置总预算。
	"fmt"     // 输出版本状态。
	"os"      // 读取子命令，设置非零失败退出码。
	"time"    // 迁移最多等待 30 秒。

	"ai-code-reviewer/internal/config"
	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/migrations"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	} // run 中 defer 先执行，再退出。
}

func run() error {
	if len(os.Args) != 2 || (os.Args[1] != "up" && os.Args[1] != "status") {
		return fmt.Errorf("用法：go run ./cmd/migrate up 或 go run ./cmd/migrate status")
	}
	options, err := config.LoadDatabase() // 不读取 Key，也不创建审查器。
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := database.Open(ctx, options)
	if err != nil {
		return err
	}
	defer db.Close() // 成功和失败都关闭连接池。
	if os.Args[1] == "up" {
		if err := migrations.Up(ctx, db); err != nil {
			return err
		}
	}
	states, err := migrations.Status(ctx, db) // status 不改表，up 完也打印状态供确认。
	if err != nil {
		return err
	}
	for _, state := range states {
		label := "pending"
		if state.Applied {
			label = "applied"
		}
		fmt.Printf("%s %s\n", state.Version, label)
	}
	return nil
}
