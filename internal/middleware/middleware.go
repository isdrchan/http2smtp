// Package middleware 提供 HTTP 中间件（panic 恢复等），保障长期稳定运行。
package middleware

import (
	"log/slog"
	"net/http"
	"runtime/debug"
)

// Recover 返回 panic 恢复中间件：单个请求的 panic 只记录日志与堆栈，
// 不会导致进程崩溃，后续请求不受影响。
func Recover(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					logger.Error("HTTP handler panic 已恢复，进程继续运行",
						"panic", rec,
						"method", r.Method,
						"path", r.URL.Path,
						"remote", r.RemoteAddr,
						"stack", string(debug.Stack()))
					// 尽力返回 500；若响应头已写出（例如 panic 发生在流式输出中途），
					// WriteHeader 会报错，这里再兜一层 recover，保证中间件自身绝不二次 panic
					func() {
						defer func() { _ = recover() }()
						w.Header().Set("Content-Type", "application/json; charset=utf-8")
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = w.Write([]byte(`{"code":500,"msg":"internal server error"}` + "\n"))
					}()
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}
