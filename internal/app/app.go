// Package app 集中组装依赖，避免 API/发布器/Worker 各复制一份初始化逻辑。
package app

import (
	"ai-code-reviewer/internal/config"
	"ai-code-reviewer/internal/database"
	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/internal/reviewer"
	"ai-code-reviewer/internal/service"
	"ai-code-reviewer/migrations"
	"context"      // 启动检查和可取消等待。
	"database/sql" // 共享连接池，命令入口负责 Close。
	"time"         // 故障退避和 Demo 延迟。
)

func OpenDB(ctx context.Context, options database.Options) (*sql.DB, error) {
	db, err := database.Open(ctx, options)
	if err != nil {
		return nil, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()
	if err := migrations.Check(checkCtx, db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil // 迁移必须先通过 cmd/migrate up 显式完成。
}

func NewReviewer(cfg config.Config, delay time.Duration) (service.Reviewer, error) {
	if cfg.ReviewMode == "openai-compatible" {
		return reviewer.NewCompatible(reviewer.Options{
			BaseURL: cfg.LLMBaseURL, APIKey: cfg.LLMAPIKey,
			Model: cfg.LLMModel, Timeout: cfg.LLMTimeout, MaxOutputTokens: cfg.MaxOutputTokens,
			TokenLimitField: cfg.TokenLimitField, ResponseFormat: cfg.ResponseFormat,
			Temperature: cfg.LLMTemperature, MaxRetries: cfg.LLMMaxRetries,
		})
	}
	var engine service.Reviewer = reviewer.NewDemo()
	if cfg.ReviewMode == "demo-failure" {
		engine = reviewer.NewFailureDemo()
	}
	return delayedReviewer{next: engine, delay: delay}, nil // 只延迟 Demo，真实模型不额外等待。
}

// NewEndpointReviewer 为分级路由构造指定层级（cheap 或 flagship）的审查器实例。
func NewEndpointReviewer(mode string, ep config.ModelEndpoint, delay time.Duration) (service.Reviewer, error) {
	if mode == "openai-compatible" {
		return reviewer.NewCompatible(reviewer.Options{
			BaseURL:         ep.BaseURL,
			APIKey:          ep.APIKey,
			Model:           ep.Model,
			Timeout:         ep.Timeout,
			MaxOutputTokens: ep.MaxOutputTokens,
			TokenLimitField: ep.TokenLimitField,
			ResponseFormat:  ep.ResponseFormat,
			Temperature:     ep.Temperature,
			MaxRetries:      ep.MaxRetries,
		})
	}
	var engine service.Reviewer = taggedDemoReviewer{next: reviewer.NewDemo(), modelName: ep.Model}
	if mode == "demo-failure" {
		engine = reviewer.NewFailureDemo()
	}
	return delayedReviewer{next: engine, delay: delay}, nil
}

type taggedDemoReviewer struct {
	next      service.Reviewer
	modelName string
}

func (t taggedDemoReviewer) Review(ctx context.Context, input model.ReviewInput) (model.ReviewResult, error) {
	res, err := t.next.Review(ctx, input)
	if err == nil && t.modelName != "" {
		res.Metadata.Model = t.modelName
	}
	return res, err
}

type delayedReviewer struct {
	next  service.Reviewer
	delay time.Duration
}

func (d delayedReviewer) Review(ctx context.Context, input model.ReviewInput) (model.ReviewResult, error) {
	if !Wait(ctx, d.delay) {
		return model.ReviewResult{}, ctx.Err()
	}
	return d.next.Review(ctx, input)
}

// Wait 与 Sleep 不同：取消时立即结束，使 Ctrl+C 不必等完重连间隔。
func Wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
