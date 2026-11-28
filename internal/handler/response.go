package handler // 与 review.go 同属一个包，所以可以直接调用彼此的小写函数和类型。

import (
	"context"       // 识别取消和超时错误。
	"encoding/json" // 将返回值编码为 JSON 字节。
	"errors"        // errors.Is/As 可以识别被 %w 包装的错误。
	"net/http"      // HTTP 状态码和 ResponseWriter。
	"strings"       // 从查询地址提取服务端生成的任务 ID。

	"ai-code-reviewer/internal/model" // 各层共享的业务错误值。
)

// errorDetail 是错误响应的内部对象；Code 供程序判断，Message 给人阅读。
type errorDetail struct {
	Code    string `json:"code"`              // 如 invalid_input、not_found。
	TaskID  string `json:"task_id,omitempty"` // 已确认创建任务时提供查询 ID。
	Message string `json:"message"`           // 不包含数据库连接信息、密钥或原始提交代码。
}

// errorResponse 统一业务接口的错误 JSON：{"error":{"code":"...","message":"..."}}。
type errorResponse struct {
	Error errorDetail `json:"error"` // 结构体嵌套，编码后也是嵌套对象。
}

// writeJSON 先完成序列化，再写状态码，避免序列化失败时已经承诺返回成功。
func (h *Handler) writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.MarshalIndent(value, "", "  ") // 两空格缩进便于观察；any 接收不同响应类型。
	if err != nil {                                  // 当前模型都可编码，但新增字段时仍可能引入不支持的类型。
		h.logger.Printf("encode response: %v", err)                             // 详细原因只进入服务端日志。
		status = http.StatusInternalServerError                                 // 改成 500，不把编码失败包装成成功。
		data = []byte(`{"error":{"code":"internal_error","message":"响应编码失败"}}`) // 可用的兜底 JSON。
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8") // 必须先设置头，再写状态码。
	w.WriteHeader(status)                                             // 状态码一旦发出，后续不能再修改。
	if _, err := w.Write(append(data, '\n')); err != nil {            // 末尾加换行；客户端断开时写入可能失败。
		h.logger.Printf("write response: %v", err) // 已经发送响应，不能再尝试追加另一个错误响应。
	}
}

// writeError 复用 writeJSON，确保业务错误格式保持一致。
func (h *Handler) writeError(w http.ResponseWriter, status int, code, message string) {
	detail := errorDetail{Code: code, Message: message}
	if location := w.Header().Get("Location"); location != "" {
		detail.TaskID = strings.TrimPrefix(location, "/reviews/") // 只来自服务端已保存的 ID。
	}
	h.writeJSON(w, status, errorResponse{Error: detail})
}

// writeDecodeError 区分请求体超限与一般 JSON 格式错误。
func (h *Handler) writeDecodeError(w http.ResponseWriter, err error) {
	var sizeError *http.MaxBytesError // 声明指针变量，errors.As 会把匹配到的错误赋给它。
	if errors.As(err, &sizeError) {   // errors.As(nil, ...) 返回 false，也能处理第二个 JSON 值的情况。
		h.writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "JSON 请求体不能超过 1 MiB")
		return
	}
	h.writeError(w, http.StatusBadRequest, "invalid_json", "请求体必须是单个 JSON 对象，且只能包含字符串类型的 code、language、repo、commit_id、file 字段")
}

// writeServiceError 根据错误类型做映射，不通过匹配错误文字来猜测类型。
func (h *Handler) writeServiceError(w http.ResponseWriter, err error) {
	var taskError *model.TaskError
	if errors.As(err, &taskError) {
		w.Header().Set("Location", "/reviews/"+taskError.TaskID)
	} // 失败也可追踪。
	switch { // 没有表达式的 switch，按顺序检查各 case 的布尔条件。
	case errors.Is(err, model.ErrDeliveryConflict):
		h.writeError(w, http.StatusConflict, "delivery_conflict", "同一 Delivery ID 对应不同审查输入，请检查发送方")
	case errors.Is(err, model.ErrDeliveryInProgress):
		w.Header().Set("Retry-After", "1")
		h.writeError(w, http.StatusConflict, "delivery_in_progress", "同一投递正在提交，请使用相同 Delivery ID 稍后重试")
	case errors.Is(err, model.ErrPersistence):
		h.logger.Printf("database operation failed: %v", err) // 仓库已去掉敏感参数。
		h.writeError(w, http.StatusServiceUnavailable, "persistence_error", "数据库操作未确认成功；若返回 task_id，请先查询实际状态")
	case errors.Is(err, model.ErrGitHubBusy):
		h.writeError(w, http.StatusServiceUnavailable, "github_busy", "GitHub API 限流，请稍后手动重投")
	case errors.Is(err, model.ErrGitHub):
		h.logger.Printf("GitHub operation failed: %v", err) // 适配器已丢弃原始响应体。
		h.writeError(w, http.StatusBadGateway, "github_error", "GitHub Diff 获取失败，请检查令牌权限、提交和服务日志")
	case errors.Is(err, model.ErrDiffLimit):
		h.writeError(w, http.StatusUnprocessableEntity, "diff_limit", "Diff 超过当前范围或无法确认完整性；请拆小变更")
	case errors.Is(err, model.ErrStateConflict):
		h.writeError(w, http.StatusConflict, "state_conflict", "任务已被领取或已结束，当前状态不允许重复执行")
	case errors.Is(err, model.ErrInvalidInput):
		h.writeError(w, http.StatusBadRequest, "invalid_input", err.Error()) // 已知校验错误可以直接说明原因。
	case errors.Is(err, model.ErrNotFound):
		h.writeError(w, http.StatusNotFound, "not_found", "未找到该审查记录")
	case errors.Is(err, context.DeadlineExceeded):
		h.writeError(w, http.StatusGatewayTimeout, "request_timeout", "处理超时，请稍后重试")
	case errors.Is(err, model.ErrUpstreamBusy):
		h.writeError(w, http.StatusServiceUnavailable, "upstream_busy", "大模型服务限流，请稍后重试")
	case errors.Is(err, model.ErrInvalidResult):
		h.logger.Printf("invalid model result: %v", err) // 适配器错误只包含程序生成的说明。
		h.writeError(w, http.StatusBadGateway, "invalid_model_output", "大模型未返回符合约定的完整 JSON 审查结果，请检查服务端日志")
	case errors.Is(err, model.ErrUpstream):
		h.logger.Printf("LLM request failed: %v", err)
		h.writeError(w, http.StatusBadGateway, "upstream_error", "大模型调用失败，请检查地址、模型、Key 和服务端日志")
	case errors.Is(err, context.Canceled):
		h.writeError(w, http.StatusRequestTimeout, "request_canceled", "请求已取消") // 断开的客户端未必能收到。
	default: // 随机 ID 冲突、存储故障、审查器故障都属于当前请求的内部错误。
		h.logger.Printf("review operation failed: %v", err)
		h.writeError(w, http.StatusInternalServerError, "internal_error", "服务内部错误")
	}
}
