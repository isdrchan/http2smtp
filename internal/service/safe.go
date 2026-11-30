// Package service 实现业务逻辑：配置缓存、SMTP 发送、定时任务、重试与安全 goroutine 封装。
package service

import (
	"log/slog"
	"runtime/debug"
	"sync"
)

// SafeGo 统一的安全 goroutine 启动器：内部 recover 捕获 panic，仅记录日志与堆栈，
// 绝不让后台 goroutine 的异常击穿进程。全工程禁止裸起 goroutine，一律经由此封装。
//
// 参数：
//   - logger: 日志器
//   - name:   goroutine 业务名（排障定位用）
//   - wg:     可选 WaitGroup（优雅退出时等待收尾）；不需要等待时传 nil
//   - fn:     业务函数
func SafeGo(logger *slog.Logger, name string, wg *sync.WaitGroup, fn func()) {
	if wg != nil {
		wg.Add(1)
	}
	go func() {
		if wg != nil {
			defer wg.Done()
		}
		defer func() {
			if rec := recover(); rec != nil {
				logger.Error("后台 goroutine panic 已恢复，进程继续运行",
					"name", name, "panic", rec, "stack", string(debug.Stack()))
			}
		}()
		fn()
	}()
}

// Truncate 按 rune 截断字符串（避免按字节截断破坏 UTF-8 序列导致入库失败），
// 用于日志字段与 error_msg 列宽保护。
func Truncate(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}
