// relay 是独立发布器：扫描数据库 Outbox，把承诺接收的任务送入 RabbitMQ。
package main

import (
	"ai-code-reviewer/internal/app"
	"ai-code-reviewer/internal/config"
	"ai-code-reviewer/internal/queue"
	"ai-code-reviewer/internal/repository"
	"context"   // 进程生命周期。
	"log"       // 仅输出安全日志。
	"os"        // 输出、退出码、中断信号。
	"os/signal" // Ctrl+C 转为取消。
	"syscall"   // 服务管理器的 SIGTERM。
	"time"      // 轮询与重连间隔。
)

func main() {
	logger := log.New(os.Stdout, "[ai-code-reviewer-relay] ", log.LstdFlags)
	if err := run(logger); err != nil {
		logger.Print(err)
		os.Exit(1)
	}
}

func run(logger *log.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dbOptions, err := config.LoadDatabase()
	if err != nil {
		return err
	}
	cfg, err := config.LoadAsync(dbOptions.Timeout)
	if err != nil {
		return err
	}
	db, err := app.OpenDB(ctx, dbOptions)
	if err != nil {
		return err
	}
	defer db.Close()
	repo := repository.NewPostgres(db, dbOptions.Timeout)
	for ctx.Err() == nil {
		client, err := queue.Connect(cfg.URL, cfg.Prefix)
		if err == nil {
			logger.Print("connected; dispatching outbox and recovering expired tasks")
			err = dispatch(ctx, repo, client)
			client.Close() // 未确认发布保留 Outbox，重连允许再次发布。
		}
		if ctx.Err() != nil {
			break
		}
		logger.Printf("session stopped: %v; retry in 2s", err)
		app.Wait(ctx, 2*time.Second)
	}
	return nil
}

func dispatch(ctx context.Context, repo *repository.PostgresRepository, client *queue.Client) error {
	for ctx.Err() == nil {
		for i := 0; i < 20; i++ { // 有界批次保证恢复和取消检查始终有机会运行。
			if _, err := repo.RecoverOne(ctx); err != nil {
				return err
			}
			sent, err := repo.DispatchOne(ctx, client.Publish)
			if err != nil {
				return err
			}
			if !sent {
				break
			}
		}
		app.Wait(ctx, 500*time.Millisecond)
	}
	return nil
}
