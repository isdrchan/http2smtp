// Package handler HTTP 接口层：接收发送请求（仅入库即返回）与健康检查。
package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"http2smtp/internal/model"
	"http2smtp/internal/service"
)

// 业务响应码（HTTP 状态码恒为 200，业务结果以 code 区分，README 有完整说明）
const (
	CodeOK            = 0 // 成功（已入库，异步发送）
	CodeBadParam      = 1 // 参数校验失败（JSON 非法/字段缺失/超长等）
	CodeInternalError = 2 // 服务内部错误（入库失败等）
	CodeNoRecipient   = 3 // 未配置收信邮箱
)

// 请求体限制
const (
	maxBodyBytes    = 2 << 20         // 请求体上限 2MB（MaxBytesReader 保护内存）
	maxSubjectRunes = 998             // 主题最大长度（RFC 5322 单行上限 998 字符，超长自动截断不报错）
	maxBodyRunes    = 1000000         // 正文最大长度（1 百万字符，MEDIUMTEXT 足够容纳）
	maxSenderNRunes = 128             // 发件人显示名最大长度（对齐列宽 varchar(128)）
	insertTimeout   = 5 * time.Second // 入库超时
	healthzTimeout  = 3 * time.Second // 健康检查 DB Ping 超时
)

// SendRequest POST /api/send 请求体
type SendRequest struct {
	Subject    string `json:"subject"`     // 邮件主题（允许为空）
	Body       string `json:"body"`        // 邮件正文（允许为空，某些通知只有主题）
	SenderName string `json:"sender_name"` // 发件人显示名（可选，空则用配置的 smtp_from_name）
	Cmd        string `json:"cmd"`         // 设备指令（可选，如 "now" 对时指令，响应中原样回显）
}

// SendResponse 统一业务响应体。
// cmd/p1/p3 为设备对时附加字段：cmd 回显请求指令（缺省 "now"），
// p1 为服务器当前时间（yyyyMMddHHmmss），p3 为服务器时区（-12~14，北京时间=8）。
type SendResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Cmd  string `json:"cmd"`
	P1   string `json:"p1"`
	P3   any    `json:"p3"`
	ID   int64  `json:"id,omitempty"` // 入库记录 ID（管理后台发信测试页用于追踪调试；设备侧可忽略）
}

// Handler HTTP 接口处理器
type Handler struct {
	dbh    *sql.DB
	cache  *service.ConfigCache
	logger *slog.Logger
}

// New 创建 HTTP 接口处理器
func New(dbh *sql.DB, cache *service.ConfigCache, logger *slog.Logger) *Handler {
	return &Handler{dbh: dbh, cache: cache, logger: logger}
}

// Send POST /api/send：接收邮件信息，仅入库（status=0, retry_count=0）后立即返回，
// 实际发送由定时任务异步完成。只要请求到达服务端，一律返回 HTTP 200。
func (h *Handler) Send(w http.ResponseWriter, r *http.Request) {
	// 方法校验（mux 未按 method 注册，这里显式检查；此时未读到 cmd，回显缺省值 now）
	if r.Method != http.MethodPost {
		h.writeJSON(w, CodeBadParam, "仅支持 POST 方法", "", 0)
		return
	}

	// 限制请求体大小，防止超大请求打爆内存
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		h.writeJSON(w, CodeBadParam, "请求体读取失败（可能超过 2MB 限制）: "+err.Error(), "", 0)
		return
	}

	// JSON 容错：客户端可能提交含未转义换行/制表/回车符的 JSON，先清洗再解析
	cleaned := service.SanitizeJSON(raw)
	var req SendRequest
	if err := json.Unmarshal([]byte(cleaned), &req); err != nil {
		h.writeJSON(w, CodeBadParam, "JSON 解析失败（已尝试容错清洗，仍非法）: "+err.Error(), "", 0)
		return
	}

	// ---- 纯对时请求短路 ----
	// 设备发送 {"cmd":"now"} 校准时间：不入库、不产生空邮件，直接携带时间参数返回
	if req.Cmd == "now" && req.Subject == "" && req.Body == "" {
		h.logger.Info("收到对时请求，直接返回服务器时间")
		h.writeJSON(w, CodeOK, "ok", req.Cmd, 0)
		return
	}

	// ---- 参数校验与规整 ----
	// subject 允许为空（空标题邮件合法）；超长不报错，自动截断（预留 3 字符放省略号，总长不超过列宽 998）
	if len([]rune(req.Subject)) > maxSubjectRunes {
		origLen := len([]rune(req.Subject))
		req.Subject = service.Truncate(req.Subject, maxSubjectRunes-3)
		h.logger.Warn("subject 超长，已自动截断", "original_runes", origLen, "truncated_runes", len([]rune(req.Subject)))
	}
	if len([]rune(req.Body)) > maxBodyRunes {
		h.writeJSON(w, CodeBadParam, "body 长度超过 100 万字符上限", req.Cmd, 0)
		return
	}
	if len([]rune(req.SenderName)) > maxSenderNRunes {
		h.writeJSON(w, CodeBadParam, "sender_name 长度超过 128 字符", req.Cmd, 0)
		return
	}

	// 收信人取配置表预置邮箱（请求方不可指定，防止被滥用为任意投递通道）
	recipient := h.cache.SMTPConfig().Recipient
	if recipient == "" {
		h.writeJSON(w, CodeNoRecipient, "服务端未配置收信邮箱（t_config.recipient_email）", req.Cmd, 0)
		return
	}

	// 入库即返回：status=0 待发送、retry_count=0
	ctx, cancel := context.WithTimeout(r.Context(), insertTimeout)
	defer cancel()
	res, err := h.dbh.ExecContext(ctx, `
		INSERT INTO t_send_record (subject, body, sender_name, recipient_email, status, retry_count)
		VALUES (?, ?, ?, ?, ?, ?)`,
		req.Subject, req.Body, req.SenderName, recipient, model.StatusPending, 0)
	if err != nil {
		h.logger.Error("发送请求入库失败", "subject", service.Truncate(req.Subject, 64), "error", err.Error())
		h.writeJSON(w, CodeInternalError, "入库失败，请稍后重试", req.Cmd, 0)
		return
	}
	id, err := res.LastInsertId()
	if err != nil {
		// 自增 ID 获取失败不影响主流程（邮件已入库），仅记录
		h.logger.Warn("获取入库自增 ID 失败", "error", err.Error())
	}

	h.logger.Info("收到发送请求并已入库，等待异步发送",
		"id", id, "subject", service.Truncate(req.Subject, 64),
		"body_runes", len([]rune(req.Body)), "sender_name", req.SenderName)
	h.writeJSON(w, CodeOK, "ok", req.Cmd, id)
}

// Healthz GET /healthz 健康检查（含 DB Ping，带超时；DB 异常返回 503）
func (h *Handler) Healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"status":"method not allowed"}` + "\n"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), healthzTimeout)
	defer cancel()
	if err := h.dbh.PingContext(ctx); err != nil {
		h.logger.Error("健康检查 DB Ping 失败", "error", err.Error())
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"down"}` + "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
}

// writeJSON 恒定 HTTP 200 + JSON 业务响应（本接口约定：到达即 200，结果看 code）。
// cmd 为回显的设备指令（空则默认 "now"）；p1/p3 为服务器时间与时区，每次响应实时生成；
// id 为入库记录 ID（未入库场景为 0，序列化时省略）。
func (h *Handler) writeJSON(w http.ResponseWriter, code int, msg, cmd string, id int64) {
	if cmd == "" {
		cmd = "now"
	}
	p1, p3 := serverTimeParams()
	body, err := json.Marshal(SendResponse{Code: code, Msg: msg, Cmd: cmd, P1: p1, P3: p3, ID: id})
	if err != nil {
		// Marshal 固定结构不可能失败，防御式兜底
		h.logger.Error("响应序列化失败", "error", err.Error())
		body = []byte(`{"code":2,"msg":"response marshal error"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(body, '\n'))
}

// serverTimeParams 返回服务器当前时间（14 位 yyyyMMddHHmmss）与时区偏移。
// p3 取值 -12~14：整时区返回整数（如北京时间 8），半时区带小数（如印度 5.5）。
func serverTimeParams() (string, any) {
	now := time.Now()
	_, offsetSec := now.Zone() // 当前时区相对 UTC 的偏移秒数（北京时间 +28800）
	if offsetSec%3600 == 0 {
		return now.Format("20060102150405"), offsetSec / 3600
	}
	return now.Format("20060102150405"), float64(offsetSec) / 3600.0
}
