package reviewer // Chat Completions 兼容实现；只依赖标准库 HTTP 客户端。

import (
	"bytes"         // 将编码后的 JSON 字节包装成请求体 Reader。
	"context"       // 将取消/截止时间传入真正的网络请求。
	"encoding/json" // 编码请求、解码外层供应商响应。
	"errors"        // 判断嵌套的超时错误。
	"fmt"           // 为错误添加可排查且不含密钥的说明。
	"io"            // 有上限地读取响应体。
	"math/rand/v2"  // 退避重试抖动，避免多 Worker 同时重试产生惊群效应。
	"net"           // 检查 loopback 地址，并识别网络超时。
	"net/http"      // 复用连接的 HTTP Client。
	"net/url"       // 检查配置 URL 的结构。
	"strconv"       // 解析 429 的 Retry-After 秒数。
	"strings"       // 清理 URL 末尾斜杠、检查必要配置。
	"time"          // 超时配置和调用耗时。

	"ai-code-reviewer/internal/model"
)

// maxResponseBytes 限制供应商响应最多 1 MiB，防止异常大响应撑大内存；它不是 Token 限制。
const maxResponseBytes int64 = 1024 * 1024

// maxDrainBytes 非 200 响应体排空上限，确保 Keep-Alive 连接可安全放回连接池复用。
const maxDrainBytes int64 = 8 * 1024

// 单次协议用量的防御性上限，远高于常规模型上下文窗口。
// 防止异常供应商用量在最多 32 块相加时发生 int 溢出；不是 tokenizer 或计费校正。
const maxReportedTokens = 10_000_000

// Options 只含本适配器需要的参数；不会依赖整个应用的 Config。
type Options struct {
	BaseURL         string        // 如 https://api.openai.com/v1，不含 /chat/completions。
	APIKey          string        // 发送给配置的供应商；不能来自用户提交的代码请求。
	Model           string        // 选择账户有权限、支持此协议的模型。
	Timeout         time.Duration // 包含连接、发送请求、读取整个响应体的时间。
	MaxOutputTokens int           // 供应商输出上限。
	TokenLimitField string        // max_completion_tokens 或 max_tokens。
	ResponseFormat  string        // json_object 或 prompt。
	Temperature     *float64      // 可选采样温度（0..2）；nil 时省略字段以兼容不支持 temperature 的推理模型。
	MaxRetries      int           // 针对 429 / 502 / 503 / 504 的局部指数退避重试次数（0 表示不重试）。
	RetryBaseDelay  time.Duration // 局部重试基础退避时长；<=0 时默认 500ms。
}

// CompatibleReviewer 在启动时创建，所有并发请求共享只读配置和并发安全的 http.Client。
type CompatibleReviewer struct {
	options  Options      // 配置复制进来；运行中不修改。
	endpoint string       // 验证后拼好的请求地址。
	client   *http.Client // 不要为每次 Review 新建 Client，否则连接池难以复用。
}

// NewCompatible 校验配置并构造客户端；真实模式配置缺失时启动失败，不自动换成 Demo。
func NewCompatible(options Options) (*CompatibleReviewer, error) {
	parsed, err := url.Parse(options.BaseURL) // URL 只来自服务器启动配置。
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, fmt.Errorf("LLM_BASE_URL 必须是无账号、查询参数和片段的 API 根地址")
	}
	if parsed.Scheme != "https" { // 真实 Key 使用 HTTPS；只给本机假服务器保留 HTTP 入口。
		ip := net.ParseIP(parsed.Hostname())
		local := parsed.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
		if parsed.Scheme != "http" || !local {
			return nil, fmt.Errorf("LLM_BASE_URL 必须使用 HTTPS；HTTP 仅允许 loopback 本机测试")
		}
	}
	if strings.HasSuffix(strings.TrimRight(parsed.Path, "/"), "/chat/completions") {
		return nil, fmt.Errorf("LLM_BASE_URL 请填写 API 根地址，去掉末尾 /chat/completions")
	}
	if strings.TrimSpace(options.APIKey) == "" || strings.TrimSpace(options.Model) == "" {
		return nil, fmt.Errorf("真实模式必须设置 LLM_API_KEY 和 LLM_MODEL")
	}
	if options.Timeout <= 0 || options.MaxOutputTokens <= 0 {
		return nil, fmt.Errorf("LLM 超时和输出 Token 上限必须为正数")
	}
	if options.TokenLimitField != "max_completion_tokens" && options.TokenLimitField != "max_tokens" {
		return nil, fmt.Errorf("LLM_TOKEN_LIMIT_FIELD 必须为 max_completion_tokens 或 max_tokens")
	}
	if options.ResponseFormat != "json_object" && options.ResponseFormat != "prompt" {
		return nil, fmt.Errorf("LLM_RESPONSE_FORMAT 必须为 json_object 或 prompt")
	}
	if options.MaxRetries < 0 || options.MaxRetries > 5 {
		return nil, fmt.Errorf("LLM_MAX_RETRIES 必须为 0..5")
	}
	if options.Temperature != nil && (*options.Temperature < 0 || *options.Temperature > 2) {
		return nil, fmt.Errorf("LLM_TEMPERATURE 必须为 0..2")
	}
	if options.RetryBaseDelay <= 0 {
		options.RetryBaseDelay = 500 * time.Millisecond
	}
	if options.Temperature != nil {
		t := *options.Temperature
		options.Temperature = &t
	}
	client := &http.Client{
		Timeout: options.Timeout, // 即使调用方未设置 deadline，网络调用也有上限。
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse // 不跟随重定向，以免 Key 和代码被带到另一个端点。
		}, // 沿用默认 Transport 的 TLS 校验、代理和连接池，不关闭证书验证。
	}
	return &CompatibleReviewer{
		options:  options,
		endpoint: strings.TrimRight(options.BaseURL, "/") + "/chat/completions",
		client:   client,
	}, nil
}

// Review 执行一次调用：组织 Prompt → 编码 → HTTP → 外层解码 → 报告解码 → 添加元信息。
// 当前没有自动重试；超时或断网时供应商可能已经处理并计费，重复请求不能当作免费操作。
func (c *CompatibleReviewer) Review(ctx context.Context, input model.ReviewInput) (result model.ReviewResult, err error) {
	started := time.Now() // 同一次审查的耗时起点。
	var usage *model.TokenUsage
	actualModel := c.options.Model
	defer func() {
		result.Metadata = model.ReviewMetadata{
			Provider: "openai-compatible", Model: actualModel, PromptVersion: PromptVersion,
			LatencyMS: time.Since(started).Milliseconds(), Usage: usage,
		}
	}()
	if err := ctx.Err(); err != nil {
		return model.ReviewResult{}, err // 已经取消就不发网络请求。
	}
	messages, err := buildMessages(input) // 构造固定指令和带行号的用户消息。
	if err != nil {
		return model.ReviewResult{}, err
	}
	payload := chatRequest{Model: c.options.Model, Messages: messages, Stream: false, Temperature: c.options.Temperature}
	if c.options.TokenLimitField == "max_tokens" {
		payload.MaxTokens = c.options.MaxOutputTokens // 只设置供应商支持的一个字段。
	} else {
		payload.MaxCompletionTokens = c.options.MaxOutputTokens
	}
	if c.options.ResponseFormat == "json_object" {
		payload.ResponseFormat = &responseFormat{Type: "json_object"} // prompt 模式依赖指令，本地校验仍然开启。
	}
	body, err := json.Marshal(payload) // 请求结构体 → 字节；字符串内的 JSON 会被正确转义。
	if err != nil {
		return model.ReviewResult{}, fmt.Errorf("encode LLM request: %w", err)
	}

	var raw []byte
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return model.ReviewResult{}, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
		if err != nil {
			return model.ReviewResult{}, fmt.Errorf("%w: 无法创建大模型 HTTP 请求", model.ErrUpstream)
		}
		request.Header.Set("Content-Type", "application/json")          // 告诉上游请求体格式。
		request.Header.Set("Accept", "application/json")                // 声明期望一次性 JSON 响应。
		request.Header.Set("Authorization", "Bearer "+c.options.APIKey) // Key 不出现在 URL、日志或业务结果中。
		response, err := c.client.Do(request)
		if err != nil {
			return model.ReviewResult{}, transportError(ctx, err) // 统一分类，并去掉可能包含 URL/密钥的原始错误文字。
		}
		if response.StatusCode != http.StatusOK {
			retryAfter := response.Header.Get("Retry-After")
			statusCode := response.StatusCode
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDrainBytes)) // 排空短错误体以复用底层 Keep-Alive 连接。
			_ = response.Body.Close()
			if attempt < c.options.MaxRetries && isRetryableStatus(statusCode) {
				delay := retryDelay(c.options.RetryBaseDelay, attempt, retryAfter)
				if !waitRetry(ctx, delay) {
					return model.ReviewResult{}, ctx.Err()
				}
				continue
			}
			if statusCode == http.StatusTooManyRequests {
				return model.ReviewResult{}, model.ErrUpstreamBusy // 上游限流映射为本服务 503。
			}
			return model.ReviewResult{}, fmt.Errorf("%w: 上游 HTTP %d", model.ErrUpstream, statusCode)
		}
		raw, err = io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1)) // 多读 1 字节才能判断是否超限。
		_ = response.Body.Close()
		if err != nil {
			return model.ReviewResult{}, transportError(ctx, err)
		}
		break
	}
	if int64(len(raw)) > maxResponseBytes {
		return model.ReviewResult{}, invalidResult("上游响应超过 1 MiB")
	}
	var envelope chatResponse                              // 第一层：供应商的模型名、choices、usage。
	if err := json.Unmarshal(raw, &envelope); err != nil { // Unmarshal 也拒绝尾随的第二个 JSON 值。
		return model.ReviewResult{}, invalidResult("上游响应不是有效的 Chat Completions JSON")
	}
	if u := envelope.Usage; u != nil && u.PromptTokens != nil && u.CompletionTokens != nil && u.TotalTokens != nil {
		if *u.PromptTokens < 0 || *u.CompletionTokens < 0 || *u.TotalTokens < 0 || *u.PromptTokens > maxReportedTokens || *u.CompletionTokens > maxReportedTokens || *u.TotalTokens > maxReportedTokens {
			return model.ReviewResult{}, invalidResult("上游 Token 用量超出支持的计量范围")
		}
		usage = &model.TokenUsage{
			PromptTokens:     *u.PromptTokens,
			CompletionTokens: *u.CompletionTokens,
			TotalTokens:      *u.TotalTokens,
		} // 原样保留总量，不自行假设供应商的细分计量规则。
	}
	if name := strings.TrimSpace(envelope.Model); name != "" {
		actualModel = name
	}
	if len(envelope.Choices) != 1 {
		return model.ReviewResult{}, invalidResult("上游必须返回一个 choices 项")
	}
	choice := envelope.Choices[0] // 检查长度后才能安全访问下标 0。
	if choice.Message.Refusal != "" || choice.FinishReason != "stop" {
		return model.ReviewResult{}, invalidResult("模型拒答或生成未正常完成，请检查输出上限和模型能力")
	}
	result, err = parseReport(choice.Message.Content, input) // 第二层：字符串里的业务审查 JSON。
	if err != nil {
		return model.ReviewResult{}, err
	}
	return result, nil // Service 随后检查取消状态、保存记录，再由 Handler 写给客户端。
}

// transportError 不把 err.Error() 直接向外暴露，避免泄露请求地址或内部网络信息。
func transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err() // 优先保留父请求取消/超时的真实类别。
	}
	var timeout net.Error // Client.Timeout 可能发生在连接阶段或 Body 读取阶段。
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return fmt.Errorf("LLM timeout: %w", context.DeadlineExceeded)
	}
	return fmt.Errorf("%w: 无法连接上游或读取完整响应，请检查网络与地址", model.ErrUpstream)
}

func isRetryableStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func retryDelay(base time.Duration, attempt int, retryAfter string) time.Duration {
	if s := strings.TrimSpace(retryAfter); s != "" {
		if secs, err := strconv.Atoi(s); err == nil && secs >= 0 {
			d := time.Duration(secs) * time.Second
			if d > 30*time.Second {
				d = 30 * time.Second
			}
			return d
		}
	}
	delay := base * time.Duration(1<<attempt)
	if delay > 15*time.Second {
		delay = 15 * time.Second
	}
	// 添加 0~25% 随机抖动，防止多并发 Worker 在限流恢复瞬间同时重试。
	if jitterRange := delay / 4; jitterRange > 0 {
		delay += time.Duration(rand.Int64N(int64(jitterRange)))
	}
	return delay
}

func waitRetry(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
