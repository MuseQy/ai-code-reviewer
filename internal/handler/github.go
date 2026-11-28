package handler

import (
	"errors"   // 分辨请求体超限。
	"io"       // 一次读取原始字节，供验签和解析共同使用。
	"log"      // 接入统一日志工具。
	"mime"     // 支持 application/json; charset=utf-8。
	"net/http" // Webhook 是 GitHub 主动发送的 POST 请求。
	"time"     // 单次接收预算，与后台执行时间独立。

	"ai-code-reviewer/internal/github"
	"ai-code-reviewer/internal/model"
)

// NewWebhookRouter 只暴露一个 POST 路由；公网隧道应转发此监听端口，查询端口留在本机。
func NewWebhookRouter(svc ReviewService, logger *log.Logger, secret string, allowed []string, timeout time.Duration) http.Handler {
	logger = safeLogger(logger)
	h := &Handler{service: svc, logger: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook/github", func(w http.ResponseWriter, r *http.Request) {
		media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || media != "application/json" {
			h.writeError(w, 415, "unsupported_media_type", "Content-Type 必须为 application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes) // 1 MiB 入站限制，不信任 Content-Length。
		defer r.Body.Close()
		raw, err := io.ReadAll(r.Body) // 不先解码：签名针对收到的原始字节。
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				h.writeError(w, 413, "body_too_large", "Webhook 请求体不能超过 1 MiB")
			} else {
				h.writeError(w, 400, "invalid_body", "读取请求体失败")
			}
			return
		}
		if !github.Verify(secret, raw, r.Header.Get("X-Hub-Signature-256")) {
			h.writeError(w, 401, "invalid_signature", "Webhook 签名缺失或不匹配")
			return // 验签失败不解析业务、不访问 GitHub、不创建任务、更不调用模型。
		}
		delivery := r.Header.Get("X-GitHub-Delivery")
		source, reason, err := github.Parse(r.Header.Get("X-GitHub-Event"), delivery, raw, allowed)
		if err != nil {
			h.writeServiceError(w, err)
			return
		}
		if reason != "" {
			h.writeJSON(w, 200, map[string]string{"status": "ignored", "reason": reason, "delivery_id": delivery})
			return // 明确确认已忽略；HTTP 200 不等于发生了审查。
		}
		review, err := svc.Create(r.Context(), model.ReviewInput{Source: source}) // 生产运行注入 Async：只完成事务提交。
		if err != nil {
			h.writeServiceError(w, err)
			return
		} // TaskError 会提供失败查询 ID。
		w.Header().Set("Location", "/reviews/"+review.ID) // 这个查询路径属于本机 8091 管理端口。
		statusCode := http.StatusOK
		if review.Status == model.StatusPending && !review.Replayed {
			statusCode = http.StatusAccepted
		} // GitHub 接受 2xx。
		if review.Replayed {
			w.Header().Set("Idempotency-Replayed", "true")
		}
		h.writeJSON(w, statusCode, map[string]any{"status": review.Status, "task_id": review.ID, "delivery_id": delivery, "duplicate": review.Replayed})
	})
	return requestMiddleware(mux, logger, timeout)
}
