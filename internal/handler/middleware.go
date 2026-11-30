package handler // 中间件也属于 HTTP 层，不进入业务层。

import (
	"context"
	"crypto/subtle"
	"io"
	"log"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

type trackedResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *trackedResponseWriter) WriteHeader(code int) {
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *trackedResponseWriter) Write(p []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(p)
}

func safeLogger(logger *log.Logger) *log.Logger {
	if logger == nil {
		return log.New(io.Discard, "", 0)
	}
	return logger
}

// requestMiddleware 接收一个 Handler，返回包裹后的 Handler，统一负责超时、耗时日志与 panic 兜底。
func requestMiddleware(next http.Handler, logger *log.Logger, requestTimeout time.Duration) http.Handler {
	logger = safeLogger(logger)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		tw := &trackedResponseWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				logger.Printf("panic recovered: method=%s path=%s err=%v\n%s", r.Method, r.URL.Path, rec, debug.Stack())
				if !tw.wroteHeader {
					tw.Header().Set("Content-Type", "application/json; charset=utf-8")
					tw.WriteHeader(http.StatusInternalServerError)
					_, _ = tw.Write([]byte(`{"error":{"code":"internal_error","message":"服务内部错误"}}` + "\n"))
				}
			}
			logger.Printf("method=%s path=%s duration=%s context_error=%v", r.Method, r.URL.Path, time.Since(started), ctx.Err())
		}()
		next.ServeHTTP(tw, r.WithContext(ctx))
	})
}

// bearerAuthMiddleware 为管理端口的敏感 API 路由提供可选的 Bearer Token 鉴权。
// token 为空时不启用鉴权（兼容本机开发演示）；配置后保护 /reviews 与 /api/metrics，放行健康探针与静态页面壳。
func bearerAuthMiddleware(next http.Handler, token string, logger *log.Logger) http.Handler {
	if token == "" {
		return next
	}
	expected := []byte(token)
	h := &Handler{logger: safeLogger(logger)}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health", "/ready", "/", "/ui":
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		provided, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(provided), expected) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ai-code-review-admin"`)
			h.writeError(w, http.StatusUnauthorized, "unauthorized", "缺少或无效的管理接口 Bearer Token")
			return
		}
		next.ServeHTTP(w, r)
	})
}
