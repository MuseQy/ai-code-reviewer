// Package handler 把 HTTP 请求翻译成业务调用，再把业务结果翻译回 HTTP 响应。
package handler

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"ai-code-reviewer/internal/model"
	"ai-code-reviewer/web"
)

// maxBodyBytes 限制整个 JSON 请求体为 1 MiB；它与解码后的 code 字节限制是两件事。
// JSON 中一个字符可能写成 \uXXXX，因此外层限制为业务代码限制留出转义开销。
const maxBodyBytes int64 = 1024 * 1024

// createReviewRequest 是 HTTP 输入格式。服务端生成的 id/status 不允许由客户端指定。
type createReviewRequest struct {
	Repo     string `json:"repo"`      // 可选仓库标签。
	CommitID string `json:"commit_id"` // 可选提交标签。
	File     string `json:"file"`      // 可选文件标签，不读取此路径。
	Language string `json:"language"`  // 可选语言名。
	Code     string `json:"code"`      // 必填代码；业务规则在 Service 中校验。
}

// ReviewService 描述 HTTP 层需要的用例；Async 的 Create 只提交，耗时执行留给 Worker。
type ReviewService interface {
	Create(context.Context, model.ReviewInput) (model.Review, error)
	GetByID(context.Context, string) (model.Review, error)
	List(context.Context, model.ListOptions) (model.ReviewPage, error)
	Ready(context.Context) error
}

// Handler 保存 HTTP 层需要的服务和日志工具。
type Handler struct {
	service ReviewService // 指针指向启动时组装的同一个业务服务。
	logger  *log.Logger   // 日志不返回给客户端，也不记录用户代码。
}

// NewRouter 创建路由表并返回 http.Handler；main 可以直接交给 HTTP Server。
func NewRouter(svc ReviewService, metrics MetricsReader, logger *log.Logger, requestTimeout time.Duration) http.Handler {
	return NewRouterWithAuth(svc, metrics, logger, requestTimeout, "")
}

// NewRouterWithAuth 创建带可选 Bearer Token 鉴权的管理路由表。
func NewRouterWithAuth(svc ReviewService, metrics MetricsReader, logger *log.Logger, requestTimeout time.Duration, adminToken string) http.Handler {
	logger = safeLogger(logger)
	h := &Handler{service: svc, logger: logger} // 把依赖注入 Handler。
	mux := http.NewServeMux()                   // 使用独立路由表，避免全局默认路由造成隐式共享。
	mux.HandleFunc("GET /{$}", web.ServeIndex)
	mux.HandleFunc("GET /ui", web.ServeIndex)
	mux.HandleFunc("GET /api/metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		since, ok := parseMetricsWindow(r.URL.RawQuery, time.Now().UTC())
		if !ok {
			h.writeError(w, http.StatusBadRequest, "invalid_input", "window 仅支持 24h、7d、30d 或 all")
			return
		}
		if metrics == nil {
			h.writeError(w, http.StatusServiceUnavailable, "metrics_unavailable", "暂时无法读取审查统计")
			return
		}
		var (
			snapshot model.DashboardMetrics
			err      error
		)
		if since != nil {
			windowed, supported := metrics.(WindowedMetricsReader)
			if !supported {
				h.writeError(w, http.StatusServiceUnavailable, "metrics_unavailable", "当前存储不支持时间窗口聚合")
				return
			}
			snapshot, err = windowed.MetricsSince(r.Context(), since)
		} else {
			snapshot, err = metrics.Metrics(r.Context())
		}
		if err != nil {
			h.writeError(w, http.StatusServiceUnavailable, "metrics_unavailable", "暂时无法读取审查统计")
			return
		}
		h.writeJSON(w, http.StatusOK, snapshot)
	})
	mux.HandleFunc("GET /health", h.health)          // 匹配 GET；标准库同时支持对应的 HEAD 请求。
	mux.HandleFunc("GET /ready", h.ready)            // 数据库能响应才返回就绪。
	mux.HandleFunc("GET /reviews", h.listReviews)    // 分页历史列表。
	mux.HandleFunc("POST /reviews", h.createReview)  // 方法和路径共同决定要运行哪个函数。
	mux.HandleFunc("GET /reviews/{id}", h.getReview) // {id} 匹配一个路径段，不能写成 :id。
	authed := bearerAuthMiddleware(mux, adminToken, logger)
	return requestMiddleware(authed, logger, requestTimeout) // 包一层中间件：所有匹配和处理都从这里经过。
}

// MetricsReader grants the management router a single read-only query.
type MetricsReader interface {
	Metrics(context.Context) (model.DashboardMetrics, error)
}

// WindowedMetricsReader is an optional extension supporting time-windowed snapshots.
type WindowedMetricsReader interface {
	MetricsSince(context.Context, *time.Time) (model.DashboardMetrics, error)
}

func parseMetricsWindow(rawQuery string, now time.Time) (*time.Time, bool) {
	if rawQuery == "" {
		return nil, true
	}
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, false
	}
	for key, values := range query {
		if key != "window" || len(values) != 1 {
			return nil, false
		}
	}
	var delta time.Duration
	switch query.Get("window") {
	case "", "all":
		return nil, true
	case "24h":
		delta = 24 * time.Hour
	case "7d":
		delta = 7 * 24 * time.Hour
	case "30d":
		delta = 30 * 24 * time.Hour
	default:
		return nil, false
	}
	since := now.Add(-delta)
	return &since, true
}

// health 只证明 HTTP 进程能够响应，不验证数据库或真实 AI 的可用性。
func (h *Handler) health(w http.ResponseWriter, r *http.Request) {
	h.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"}) // 200 + JSON 对象。
}

// createReview 读取并校验传输格式，再调用 Service；不直接操作 map 或审查器。
func (h *Handler) createReview(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")) // 忽略 charset 参数。
	if err != nil || mediaType != "application/json" {                     // || 表示“任一条件成立”。
		h.writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type 必须为 application/json")
		return // 写完错误后必须退出，防止继续执行业务或重复写响应。
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes) // 在实际读取时强制限制长度，不能只信 Content-Length。
	defer r.Body.Close()                                  // 退出时关闭包装后的请求体；net/http 也负责服务端请求体的最终关闭。
	decoder := json.NewDecoder(r.Body)                    // 从请求体流中读取 JSON。
	decoder.DisallowUnknownFields()                       // 拒绝未知或拼错的字段，严格约束请求契约。
	var request *createReviewRequest                      // 初始为 nil；解码 JSON 对象后，Decoder 会分配结构体。
	if err := decoder.Decode(&request); err != nil {      // 传入变量地址，让 Decoder 能修改它。
		h.writeDecodeError(w, err) // 格式错误返回 400，超过请求体上限返回 413。
		return
	}
	var extra any                                     // any 是 interface{} 的别名，这里用于检查是否还有第二个 JSON 值。
	if err := decoder.Decode(&extra); err != io.EOF { // 只有 EOF 才表示第一个值后仅有空白。
		h.writeDecodeError(w, err) // err 为 nil 说明真的读到了第二个值，同样拒绝。
		return
	}
	if request == nil { // JSON null 是合法 JSON，但不是本接口需要的对象。
		h.writeError(w, http.StatusBadRequest, "invalid_json", "请求体必须是一个 JSON 对象，不能是 null")
		return
	}
	input := model.ReviewInput{Language: request.Language, Code: request.Code, Repo: request.Repo, CommitID: request.CommitID, File: request.File} // 传输数据转成业务输入。
	review, err := h.service.Create(r.Context(), input)                                                                                            // Context 沿 Handler → Service → 依赖向下传。
	if err != nil {                                                                                                                                // HTTP 层在这里统一将业务错误映射成 HTTP 状态码。
		h.writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/reviews/"+review.ID) // 告诉客户端新记录的查询地址。
	if review.Status == model.StatusPending {         // 202 是接收凭据，不能伪装成已完成报告。
		h.writeJSON(w, http.StatusAccepted, map[string]string{"task_id": review.ID, "status": "pending"})
		return
	}
	h.writeJSON(w, http.StatusCreated, review) // 创建成功使用 201；响应体是刚保存的完整记录。
}

// getReview 从 URL 中取出 ID，再交给业务层查询。
func (h *Handler) getReview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")                           // 例如 /reviews/review-abc 得到字符串 review-abc。
	review, err := h.service.GetByID(r.Context(), id) // 不重复运行审查器，只读已存记录。
	if err != nil {
		h.writeServiceError(w, err) // 不存在是 404；内部故障是 500。
		return
	}
	h.writeJSON(w, http.StatusOK, review) // 查询成功为 200，数据结构与创建响应相同。
}

// ready 用短预算验证数据库；/health 则只证明当前进程能响应。
func (h *Handler) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := h.service.Ready(ctx); err != nil {
		h.writeError(w, http.StatusServiceUnavailable, "database_unavailable", "数据库暂不可用")
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]string{"status": "ready", "database": "ok"})
}

// listReviews 只负责把 URL 参数翻译成业务参数，不拼接用户 SQL。
func (h *Handler) listReviews(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery) // 不静默忽略非法 % 转义或分号。
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid_input", "查询参数格式不合法")
		return
	}
	for key, values := range query {
		if (key != "status" && key != "limit" && key != "offset") || len(values) != 1 {
			h.writeError(w, http.StatusBadRequest, "invalid_input", "只允许唯一的 status、limit、offset 参数")
			return
		}
	}
	options := model.ListOptions{Status: query.Get("status"), Limit: 20} // 不传数字时用默认值。
	for _, field := range []struct {
		name   string
		target *int
	}{{"limit", &options.Limit}, {"offset", &options.Offset}} {
		if !query.Has(field.name) {
			continue
		} // 未提供与显式传空字符串不同。
		value, err := strconv.Atoi(query.Get(field.name))
		if err != nil || (field.name == "limit" && value == 0) {
			h.writeError(w, http.StatusBadRequest, "invalid_input", "limit、offset 必须是约定范围内的整数")
			return
		}
		*field.target = value // 通过地址把结果赋回对应字段。
	}
	page, err := h.service.List(r.Context(), options) // 具体范围与状态枚举在 Service 校验。
	if err != nil {
		h.writeServiceError(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, page)
}
