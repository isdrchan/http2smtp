package service

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// 本文件实现"实时日志查看"的数据通道：
//
//	slog → FanoutHandler ─┬→ 底层 handler（stdout JSON，原有控制台输出不变）
//	                       └→ LogHub（内存环形缓冲 + 订阅者广播 → SSE 推送给管理页面）

// 缓冲与广播参数
const (
	logRingCapacity  = 2000 // 环形缓冲容量：保留最近 2000 条，供新订阅者历史回放
	logSubChanBuffer = 256  // 每个订阅者 channel 缓冲大小
)

// LogKV 日志键值属性（前端展示用，值统一转字符串）
type LogKV struct {
	K string `json:"k"`
	V string `json:"v"`
}

// LogEntry 内存中的一条结构化日志（SSE 与前端页面共用此结构）
type LogEntry struct {
	Seq   int64     `json:"seq"`  // 全局单调递增序号（SSE 断线重连时按 Last-Event-ID 去重）
	Time  time.Time `json:"time"` // 日志时间
	Level string    `json:"level"` // 级别：DEBUG/INFO/WARN/ERROR
	Msg   string    `json:"msg"`  // 日志消息
	Attrs []LogKV   `json:"attrs"` // 结构化键值属性
}

// LogHub 日志枢纽：内存环形缓冲 + 多订阅者广播。
// 并发安全：单 mutex 保护；Publish 对订阅者 channel 一律非阻塞发送（消费过慢则丢弃该条，
// 实时日志允许有损，绝不反压阻塞业务日志输出）。
type LogHub struct {
	mu   sync.Mutex
	buf  []LogEntry         // 环形缓冲（简单切片实现，超容量即丢弃头部，内存有界）
	seq  int64              // 全局日志序号（单调递增，供 SSE 去重）
	subs map[chan LogEntry]struct{} // 实时订阅者集合
}

// NewLogHub 创建日志枢纽
func NewLogHub() *LogHub {
	return &LogHub{subs: make(map[chan LogEntry]struct{})}
}

// Publish 追加一条日志：分配序号 → 写入环形缓冲 → 广播给全部订阅者（非阻塞）。
func (h *LogHub) Publish(e LogEntry) LogEntry {
	h.mu.Lock()
	h.seq++
	e.Seq = h.seq
	h.buf = append(h.buf, e)
	if len(h.buf) > logRingCapacity {
		h.buf = h.buf[len(h.buf)-logRingCapacity:]
	}
	for ch := range h.subs {
		select {
		case ch <- e:
		default: // 订阅者消费过慢：丢弃该条，保证发布方绝不阻塞
		}
	}
	h.mu.Unlock()
	return e
}

// Subscribe 订阅实时日志：返回环形缓冲快照（历史回放）、实时 channel 与取消函数。
// 调用方必须在使用完毕后执行 cancel，否则 channel 无法被回收（泄漏）。
func (h *LogHub) Subscribe() (history []LogEntry, ch chan LogEntry, cancel func()) {
	ch = make(chan LogEntry, logSubChanBuffer)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	history = make([]LogEntry, len(h.buf))
	copy(history, h.buf)
	h.mu.Unlock()

	cancel = func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
	return history, ch, cancel
}

// FanoutHandler slog.Handler 适配器：同一条日志既写底层 handler（stdout JSON），
// 又推送到 LogHub（内存缓冲 + SSE 实时订阅），两路互不影响。
type FanoutHandler struct {
	inner slog.Handler // 底层 handler（保持原有控制台输出完全不变）
	hub   *LogHub
}

// NewFanoutHandler 创建风扇输出 handler
func NewFanoutHandler(inner slog.Handler, hub *LogHub) *FanoutHandler {
	return &FanoutHandler{inner: inner, hub: hub}
}

// Enabled 门槛跟随底层 handler（当前为 Info 级别）
func (h *FanoutHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

// WithAttrs 透传底层 handler，同时保持 LogHub 引用
func (h *FanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return NewFanoutHandler(h.inner.WithAttrs(attrs), h.hub)
}

// WithGroup 透传底层 handler，同时保持 LogHub 引用
func (h *FanoutHandler) WithGroup(name string) slog.Handler {
	return NewFanoutHandler(h.inner.WithGroup(name), h.hub)
}

// Handle 先推 LogHub（无错误返回，绝不影响日志主流程），再写底层 handler。
func (h *FanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	h.hub.Publish(recordToEntry(r))
	return h.inner.Handle(ctx, r)
}

// recordToEntry 将 slog.Record 转为前端友好的 LogEntry（属性值统一转字符串）
func recordToEntry(r slog.Record) LogEntry {
	e := LogEntry{Time: r.Time, Level: r.Level.String(), Msg: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		e.Attrs = append(e.Attrs, LogKV{K: a.Key, V: attrValueString(a.Value)})
		return true
	})
	return e
}

// attrValueString 属性值转字符串：字符串直接取值，分组展平，其余用 slog 默认渲染
func attrValueString(v slog.Value) string {
	switch v.Kind() {
	case slog.KindString:
		return v.String()
	case slog.KindGroup:
		// 分组属性展平为 k=v 列表（本工程未使用分组，兜底处理）
		var parts []string
		for _, a := range v.Group() {
			parts = append(parts, a.Key+"="+attrValueString(a.Value))
		}
		return fmt.Sprint(parts)
	default:
		return v.String()
	}
}
