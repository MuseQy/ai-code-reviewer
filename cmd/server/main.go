// server 只负责接收/查询；不建立 RabbitMQ 连接，也不创建模型客户端。
package main

import (
	"ai-code-reviewer/internal/app"
	"ai-code-reviewer/internal/config"
	"ai-code-reviewer/internal/handler"
	"ai-code-reviewer/internal/idempotency"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/service"
	"context" // 初始化依赖。
	"github.com/redis/go-redis/v9"
	"log"      // 请求与生命周期日志。
	"net/http" // 管理和 Webhook 两个独立监听。
	"os"       // 环境变量和退出码。
	"strings"  // 清理管理鉴权令牌空白。
	"time"     // 接收预算与模型耗时无关。
)

func main() {
	logger := log.New(os.Stdout, "[ai-code-reviewer-api] ", log.LstdFlags)
	if err := run(logger); err != nil {
		logger.Print(err)
		os.Exit(1)
	}
}

func run(logger *log.Logger) error {
	dbOptions, err := config.LoadDatabase() // 接收服务只依赖 DB，不要求 LLM Key 或 MQ 在线。
	if err != nil {
		return err
	}
	gh, err := config.LoadGitHub()
	if err != nil {
		return err
	}
	db, err := app.OpenDB(context.Background(), dbOptions)
	if err != nil {
		return err
	}
	defer db.Close()
	redisConfig, err := config.LoadRedis()
	if err != nil {
		return err
	}
	redisClient := redis.NewClient(redisConfig.Options)
	defer redisClient.Close()
	// 不要求 Redis 在线才能启动；请求时故障自动走 PostgreSQL 唯一键兜底。
	gate := idempotency.NewRedisGate(redisClient, redisConfig.Prefix, redisConfig.LockTTL, redisConfig.Timeout)
	repo := repository.NewPostgres(db, dbOptions.Timeout)
	svc := service.NewIdempotent(repo, gate, logger)
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8091"
	}
	adminToken := strings.TrimSpace(os.Getenv("ADMIN_API_TOKEN"))
	admin := &http.Server{Addr: addr, Handler: handler.NewRouterWithAuth(svc, repo, logger, 5*time.Second, adminToken),
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	webhook := &http.Server{Addr: gh.Addr,
		Handler:           handler.NewWebhookRouter(svc, logger, gh.Secret, gh.AllowedRepos, 5*time.Second),
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	logger.Printf("asynchronous intake; admin=%s; admin_auth=%v; webhook=%s; 202 means task+outbox committed", addr, adminToken != "", gh.Addr)
	return serve(logger, 10*time.Second, admin, webhook) // 双端口独立监听与优雅停机。
}
