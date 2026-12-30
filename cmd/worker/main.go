// worker 与 API 是两个独立进程；停止 API 不会取消本进程正在执行的任务。
package main

import (
	"ai-code-reviewer/internal/app"
	"ai-code-reviewer/internal/config"
	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/queue"
	"ai-code-reviewer/internal/repository"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/tokenreview"
	"ai-code-reviewer/internal/worker"
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	logger := log.New(os.Stdout, "[ai-code-reviewer-worker] ", log.LstdFlags)
	if err := run(logger); err != nil {
		logger.Print(err)
		os.Exit(1)
	}
}

func run(logger *log.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	async, err := config.LoadAsync(cfg.DBTimeout)
	if err != nil {
		return err
	}
	gh, err := config.LoadGitHubClient()
	if err != nil {
		return err
	}
	agentOptions, err := config.LoadAgent(cfg.ReviewMode)
	if err != nil {
		return err
	}
	if cfg.LLMTimeout >= async.TaskTimeout || gh.Timeout >= async.TaskTimeout {
		return fmt.Errorf("LLM_TIMEOUT 和 GITHUB_TIMEOUT 必须小于 TASK_TIMEOUT")
	}
	dbOptions, err := config.LoadDatabase()
	if err != nil {
		return err
	}
	db, err := app.OpenDB(ctx, dbOptions)
	if err != nil {
		return err
	}
	defer db.Close()
	primaryModel := cfg.LLMModel
	if primaryModel == "" {
		primaryModel = strings.TrimSpace(os.Getenv("LLM_FLAGSHIP_MODEL"))
	}
	tokenOptions, pricing, err := config.LoadTokens(cfg.MaxOutputTokens, primaryModel)
	if err != nil {
		return err
	}
	estimatorFn, estimatorName, err := reviewer.ResolveEstimator(tokenOptions.Estimator)
	if err != nil {
		return err
	}
	routingCfg, err := config.LoadRouting(cfg, pricing)
	if err != nil {
		return err
	}

	var runner *tokenreview.Runner
	if routingCfg.Enabled {
		if routingCfg.Cheap.Timeout >= async.TaskTimeout || routingCfg.Flagship.Timeout >= async.TaskTimeout {
			return fmt.Errorf("LLM_CHEAP_TIMEOUT 和 LLM_FLAGSHIP_TIMEOUT 必须小于 TASK_TIMEOUT")
		}
		maxOut := routingCfg.Cheap.MaxOutputTokens
		if routingCfg.Flagship.MaxOutputTokens > maxOut {
			maxOut = routingCfg.Flagship.MaxOutputTokens
		}
		tokenOptions.MaxOutput = maxOut
		if err := tokenOptions.Validate(); err != nil {
			return err
		}
		cheapEngine, err := app.NewEndpointReviewer(cfg.ReviewMode, routingCfg.Cheap, async.DemoDelay)
		if err != nil {
			return err
		}
		flagshipEngine, err := app.NewEndpointReviewer(cfg.ReviewMode, routingCfg.Flagship, async.DemoDelay)
		if err != nil {
			return err
		}
		metaFor := func(modelName string) model.ReviewMetadata {
			m := model.ReviewMetadata{Provider: cfg.ReviewMode, Model: modelName, PromptVersion: reviewer.PromptVersion}
			if cfg.ReviewMode != "openai-compatible" {
				m.PromptVersion = "not-applicable"
			}
			return m
		}
		runner = &tokenreview.Runner{
			Planner:         tokenreview.Planner{Options: tokenOptions, Estimate: estimatorFn, EstimatorName: estimatorName},
			FinalizeTimeout: cfg.DBTimeout,
			MaxConcurrency:  async.ChunkConcurrency,
			Routing: &tokenreview.RoutingRunnerOptions{
				Policy: routingCfg.Policy,
				Cheap: tokenreview.TierTarget{
					Reviewer:        cheapEngine,
					Pricing:         routingCfg.Cheap.Pricing,
					OutputLimit:     routingCfg.Cheap.MaxOutputTokens,
					RequestMetadata: metaFor(routingCfg.Cheap.Model),
				},
				Flagship: tokenreview.TierTarget{
					Reviewer:        flagshipEngine,
					Pricing:         routingCfg.Flagship.Pricing,
					OutputLimit:     routingCfg.Flagship.MaxOutputTokens,
					RequestMetadata: metaFor(routingCfg.Flagship.Model),
				},
			},
		}
		logger.Printf("routing enabled; cheap=%s; flagship=%s; escalate_on_invalid=%v; escalate_on_high=%v; estimator=%s; chunk_concurrency=%d",
			routingCfg.Cheap.Model, routingCfg.Flagship.Model, routingCfg.Policy.EscalateOnInvalid, routingCfg.Policy.EscalateOnHigh, estimatorName, async.ChunkConcurrency)
	} else {
		engine, err := app.NewReviewer(cfg, async.DemoDelay)
		if err != nil {
			return err
		}
		requestMetadata := model.ReviewMetadata{Provider: cfg.ReviewMode, Model: cfg.LLMModel, PromptVersion: reviewer.PromptVersion}
		if cfg.ReviewMode != "openai-compatible" {
			requestMetadata.Model = "fixture-v1"
			requestMetadata.PromptVersion = "not-applicable"
		}
		runner = &tokenreview.Runner{
			Planner: tokenreview.Planner{Options: tokenOptions, Estimate: estimatorFn, EstimatorName: estimatorName},
			Next:    engine, Pricing: pricing, FinalizeTimeout: cfg.DBTimeout,
			RequestMetadata: requestMetadata,
			MaxConcurrency:  async.ChunkConcurrency,
		}
	}
	changes, err := github.NewClient(gh.APIURL, gh.Token, gh.Timeout)
	if err != nil {
		return err
	}
	changes.MaxSourceFiles = gh.ContextMaxFiles
	var commenter worker.PRCommenter
	if gh.ContextTokens > 0 || agentOptions.Enabled {
		if gh.ContextTimeout >= async.TaskTimeout {
			return fmt.Errorf("REPO_CONTEXT_TIMEOUT 必须小于 TASK_TIMEOUT")
		}
		runner.ContextSource = changes
		runner.ContextTokens = gh.ContextTokens
		runner.ContextTimeout = gh.ContextTimeout
		if gh.ContextTokens > 0 {
			logger.Printf("Go repository context enabled, extra tokens=%d timeout=%s", gh.ContextTokens, gh.ContextTimeout)
		} else {
			logger.Printf("Go repository snapshot loader enabled on demand for PR agent, timeout=%s", gh.ContextTimeout)
		}
	}
	if agentOptions.Enabled {
		runner.Agent = agentOptions
		logger.Printf("PR agent enabled, rounds=%d tools=%d escalation_reserved_tools=%d tokens=%d",
			agentOptions.MaxRounds, agentOptions.MaxTools, agentOptions.EscalationTools, agentOptions.MaxTokens)
	}
	if gh.PostReview {
		commenter = changes
	}
	w := &worker.Worker{Repo: repository.NewPostgres(db, cfg.DBTimeout).WithPRWriteback(gh.PostReview), Reviewer: runner, Changes: changes, Commenter: commenter,
		TaskTimeout: async.TaskTimeout, Lease: async.Lease, FinalizeTimeout: cfg.DBTimeout, Logger: logger}
	for ctx.Err() == nil {
		client, err := queue.Connect(async.URL, async.Prefix)
		if err == nil {
			logger.Printf("connected; reviewer=%s; workers=%d; chunk_concurrency=%d; pr_comment_writeback=%v",
				cfg.ReviewMode, async.WorkerConcurrency, async.ChunkConcurrency, gh.PostReview)
			err = consume(ctx, client, w, async, logger)
			client.Close() // 未 Ack 消息交还 broker，不在进程内存里偷偷排队。
		}
		if ctx.Err() != nil {
			break
		}
		logger.Printf("session stopped: %v; retry in 2s", err)
		app.Wait(ctx, 2*time.Second)
	}
	return nil
}

func consume(ctx context.Context, client *queue.Client, w *worker.Worker, async config.Async, logger *log.Logger) error {
	consumerTag := fmt.Sprintf("ai-code-reviewer-worker-%d-%d", os.Getpid(), time.Now().UnixNano())
	deliveries, err := client.ConsumeWithPrefetch(ctx, async.WorkerConcurrency, consumerTag)
	if err != nil {
		return fmt.Errorf("cannot start RabbitMQ consumer")
	}
	return worker.RunPool(ctx, deliveries, worker.PoolConfig{
		Concurrency:  async.WorkerConcurrency,
		DrainTimeout: async.ShutdownDrainTimeout,
		CancelConsume: func() {
			_ = client.Cancel(consumerTag)
		},
		Logger: logger,
	}, w.Handle)
}
