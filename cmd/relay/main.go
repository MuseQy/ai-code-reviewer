// relay 是独立发布器：扫描数据库 Outbox，把承诺接收的任务送入 RabbitMQ，
// 并在开启 PR 回写时按退避异步补发未送达的 GitHub PR 评论（绝不重复调用大模型）。
package main

import (
	"ai-code-reviewer/internal/app"
	"ai-code-reviewer/internal/config"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/queue"
	"ai-code-reviewer/internal/repository"
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"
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
	gh, err := config.LoadGitHubClient()
	if err != nil {
		return err
	}
	var writeback func(context.Context, model.Review) error
	if gh.PostReview {
		ghClient, err := github.NewClient(gh.APIURL, gh.Token, gh.Timeout)
		if err != nil {
			return err
		}
		writeback = func(wbCtx context.Context, task model.Review) error {
			return ghClient.PostPRReviewForTask(wbCtx, task.ID, *task.Source, *task.Result)
		}
		logger.Print("PR writeback recovery enabled")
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
			err = dispatch(ctx, repo, client, writeback, logger)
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

func dispatch(ctx context.Context, repo *repository.PostgresRepository, client *queue.Client, writeback func(context.Context, model.Review) error, logger *log.Logger) error {
	for ctx.Err() == nil {
		hasExpired := true
		hasWriteback := writeback != nil
		for i := 0; i < 20; i++ { // 有界批次保证恢复、回写和取消检查始终有机会运行。
			if hasExpired {
				recovered, err := repo.RecoverOne(ctx)
				if err != nil {
					return err
				}
				hasExpired = recovered
			}
			sent, err := repo.DispatchOne(ctx, client.Publish)
			if err != nil {
				return err
			}
			wbRan := false
			if hasWriteback {
				wbCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				ran, wbErr := repo.DeliverWriteback(wbCtx, "", 30*time.Second, writeback)
				cancel()
				if wbErr != nil {
					logger.Printf("PR writeback delivery error: %v", wbErr)
				}
				wbRan = ran
				hasWriteback = ran
			}
			if !sent && !hasExpired && !wbRan {
				break
			}
		}
		app.Wait(ctx, 500*time.Millisecond)
	}
	return nil
}
