// 管理后台接口：配置管理（t_config 可视化编辑 + 校验 + 热加载）、发信记录管理（分页/筛选/删除）、
// 实时日志流（SSE）、平滑重启。响应约定与 /api/send 一致：HTTP 200 + 业务 code（0=成功）。
package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"http2smtp/internal/service"
	"http2smtp/internal/version"
)

// 管理接口参数限制
const (
	adminMaxBodyBytes    = 1 << 20               // 管理接口请求体上限 1MB
	recordBodyPreview    = 200                   // 记录列表中 body 预览截断长度（rune，全文经详情接口获取）
	recordsMaxPageSize   = 100                   // 单页最大条数
	recordsMaxBatchDel   = 500                   // 单次批量删除最大条数
	restartRespFlushWait = 800 * time.Millisecond // 重启触发前等待响应送达客户端的时间
	adminQueryTimeout    = 10 * time.Second      // 管理接口 DB 操作超时
)

// AdminResponse 管理接口统一响应体
type AdminResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data any    `json:"data,omitempty"`
}

// ConfigItem t_config 配置项（管理页展示用）
type ConfigItem struct {
	ID        int64  `json:"id"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	Remark    string `json:"remark"`
	UpdatedAt string `json:"updated_at"`
}

// recordStats 发信记录统计指标（全量口径，与当前筛选条件无关，供统计卡片展示）
type recordStats struct {
	TotalAll int64 `json:"total_all"` // 全量总条数
	Today    int64 `json:"today"`     // 今日新增（按 created_at 本地时区统计）
	Month    int64 `json:"month"`     // 本月新增
}

// recordRow 发信记录行（列表 body 为截断预览）
type recordRow struct {
	ID             int64   `json:"id"`
	Subject        string  `json:"subject"`
	Body           string  `json:"body"`
	SenderName     string  `json:"sender_name"`
	RecipientEmail string  `json:"recipient_email"`
	Status         int     `json:"status"`
	RetryCount     int     `json:"retry_count"`
	ErrorMsg       string  `json:"error_msg"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
	SentAt         *string `json:"sent_at"`
}

// AdminHandler 管理后台处理器
type AdminHandler struct {
	dbh     *sql.DB
	cache   *service.ConfigCache
	logger  *slog.Logger
	hub     *service.LogHub
	restart *service.RestartSignal
}

// NewAdmin 创建管理后台处理器
func NewAdmin(dbh *sql.DB, cache *service.ConfigCache, logger *slog.Logger,
	hub *service.LogHub, restart *service.RestartSignal) *AdminHandler {
	return &AdminHandler{dbh: dbh, cache: cache, logger: logger, hub: hub, restart: restart}
}

// writeAdminJSON 统一 JSON 输出（HTTP 200 + 业务 code）
func (a *AdminHandler) writeAdminJSON(w http.ResponseWriter, code int, msg string, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	body, err := json.Marshal(AdminResponse{Code: code, Msg: msg, Data: data})
	if err != nil {
		// 固定结构 + 已知类型，Marshal 不可能失败；防御式兜底
		body = []byte(`{"code":2,"msg":"response marshal error"}`)
	}
	_, _ = w.Write(append(body, '\n'))
}

// fail 业务失败输出（统一 code=2 内部错误，msg 带明确原因）
func (a *AdminHandler) fail(w http.ResponseWriter, msg string) {
	a.writeAdminJSON(w, CodeInternalError, msg, nil)
}

// Meta GET /api/admin/meta：服务元信息（版本号、监听端口），前端页头与重启轮询探测共用。
func (a *AdminHandler) Meta(w http.ResponseWriter, r *http.Request) {
	a.writeAdminJSON(w, CodeOK, "ok", map[string]any{
		"version":     version.Version,
		"listen_port": a.cache.ListenPort(),
	})
}

// ---------------------------------------------------------------------------
// 配置管理
// ---------------------------------------------------------------------------

// GetConfig GET /api/admin/config：读取 t_config 全部配置项（按 id 排序）
func (a *AdminHandler) GetConfig(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), adminQueryTimeout)
	defer cancel()

	rows, err := a.dbh.QueryContext(ctx,
		`SELECT id, config_key, config_value, remark, updated_at FROM t_config ORDER BY id`)
	if err != nil {
		a.fail(w, "查询配置表失败: "+err.Error())
		return
	}
	defer rows.Close() // rows 必须关闭，防止连接泄漏

	items := make([]ConfigItem, 0, 16)
	for rows.Next() {
		var it ConfigItem
		var updatedAt time.Time
		if err := rows.Scan(&it.ID, &it.Key, &it.Value, &it.Remark, &updatedAt); err != nil {
			a.fail(w, "扫描配置行失败: "+err.Error())
			return
		}
		it.UpdatedAt = updatedAt.Format("2006-01-02 15:04:05")
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		a.fail(w, "遍历配置结果集失败: "+err.Error())
		return
	}
	a.writeAdminJSON(w, CodeOK, "ok", map[string]any{"items": items})
}

// configUpdateItem 单个配置项更新请求
type configUpdateItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// PutConfig PUT /api/admin/config：批量保存配置项。
// 流程：逐项校验（全部通过才写库，避免半更新）→ 事务写入 → 立即刷新缓存（热配置无需重启生效）。
// http_listen_port 为冷配置，响应携带 need_restart=true 提示前端引导重启。
func (a *AdminHandler) PutConfig(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, adminMaxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		a.fail(w, "请求体读取失败（可能超过 1MB 限制）: "+err.Error())
		return
	}
	var req struct {
		Items []configUpdateItem `json:"items"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		a.fail(w, "JSON 解析失败: "+err.Error())
		return
	}
	if len(req.Items) == 0 {
		a.fail(w, "items 不能为空")
		return
	}

	// ---- 逐项校验（与 ConfigCache 读取侧规则保持一致）----
	for _, it := range req.Items {
		if strings.TrimSpace(it.Key) == "" {
			a.fail(w, "配置键不能为空")
			return
		}
		if err := validateConfigValue(it.Key, it.Value); err != nil {
			a.fail(w, fmt.Sprintf("配置项 %s 校验失败: %s", it.Key, err.Error()))
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), adminQueryTimeout)
	defer cancel()

	// ---- 事务写入：全部成功或全部回滚 ----
	tx, err := a.dbh.BeginTx(ctx, nil)
	if err != nil {
		a.fail(w, "开启事务失败: "+err.Error())
		return
	}
	needRestart := false
	for _, it := range req.Items {
		res, err := tx.ExecContext(ctx,
			`UPDATE t_config SET config_value = ? WHERE config_key = ?`, it.Value, it.Key)
		if err != nil {
			_ = tx.Rollback()
			a.fail(w, fmt.Sprintf("更新配置项 %s 失败: %s", it.Key, err.Error()))
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			_ = tx.Rollback()
			a.fail(w, "配置项不存在: "+it.Key)
			return
		}
		if it.Key == "http_listen_port" {
			needRestart = true // 监听端口仅启动时读取，需重启生效
		}
		// 变更审计日志（密码类脱敏）
		v := it.Value
		if strings.Contains(it.Key, "password") {
			v = "***"
		}
		a.logger.Info("管理后台修改配置项", "key", it.Key, "value", v)
	}
	if err := tx.Commit(); err != nil {
		a.fail(w, "提交事务失败: "+err.Error())
		return
	}

	// ---- 立即刷新配置缓存：SMTP/重试/间隔等热配置即时生效 ----
	if err := a.cache.Refresh(ctx, a.dbh); err != nil {
		a.logger.Warn("配置保存后刷新缓存失败（下轮任务会自动重试）", "error", err.Error())
	}

	a.writeAdminJSON(w, CodeOK, "ok", map[string]any{
		"updated":      len(req.Items),
		"need_restart": needRestart,
	})
}

// validateConfigValue 按已知配置键做格式与范围校验（与 ConfigCache 读取侧的降级规则一致，
// 管理入口从严校验，把非法值拦在写库之前）；未知键（用户自行扩展）仅做长度限制。
func validateConfigValue(key, value string) error {
	v := strings.TrimSpace(value)
	switch key {
	case "smtp_host":
		if v == "" {
			return errors.New("SMTP 服务器地址不能为空")
		}
		if len(v) > 255 {
			return errors.New("长度不能超过 255")
		}
	case "smtp_port":
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 65535 {
			return errors.New("应为 1-65535 的整数")
		}
	case "smtp_encryption":
		if v != "ssl" && v != "starttls" && v != "none" {
			return errors.New("应为 ssl / starttls / none")
		}
	case "smtp_ssl_skip_verify":
		if v != "true" && v != "false" {
			return errors.New("应为 true / false")
		}
	case "http_listen_port":
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 65535 {
			return errors.New("应为 1-65535 的整数")
		}
	case "send_task_interval_seconds":
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 86400 {
			return errors.New("应为 1-86400 的整数（秒）")
		}
	case "max_retry_count":
		if n, err := strconv.Atoi(v); err != nil || n < 0 || n > 100 {
			return errors.New("应为 0-100 的整数")
		}
	case "smtp_timeout_seconds":
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 600 {
			return errors.New("应为 1-600 的整数（秒）")
		}
	case "recipient_email":
		if v == "" {
			return errors.New("收信邮箱不能为空")
		}
		if len(v) > 128 {
			return errors.New("长度不能超过 128")
		}
		if !strings.Contains(v, "@") || !strings.Contains(v, ".") {
			return errors.New("邮箱格式不正确")
		}
	case "smtp_username", "smtp_from_name":
		if len(v) > 128 {
			return errors.New("长度不能超过 128")
		}
	case "smtp_password":
		if len(value) > 512 {
			return errors.New("长度不能超过 512")
		}
	default:
		// 未知键（用户自行扩展的配置）：仅限制列宽，不限制内容
		if len(value) > 512 {
			return errors.New("长度不能超过 512（config_value 列宽）")
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 发信记录管理
// ---------------------------------------------------------------------------

// Records GET /api/admin/records：分页查询发信记录。
// 参数：page（≥1）、page_size（1-100）、status（-1=全部/0/1/2/3）、keyword（主题/发件人/收件人模糊匹配）。
func (a *AdminHandler) Records(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(q.Get("page_size"))
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > recordsMaxPageSize {
		pageSize = recordsMaxPageSize
	}
	status := -1 // -1 表示全部状态
	if s := q.Get("status"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 && n <= 3 {
			status = n
		}
	}
	keyword := strings.TrimSpace(q.Get("keyword"))

	// 动态拼装 WHERE（值全部走占位符，无注入风险；keyword 转义 LIKE 通配符）
	where := "1=1"
	args := []any{}
	if status >= 0 {
		where += " AND status = ?"
		args = append(args, status)
	}
	if keyword != "" {
		kw := "%" + escapeLike(keyword) + "%"
		where += ` AND (subject LIKE ? ESCAPE '\\' OR sender_name LIKE ? ESCAPE '\\' OR recipient_email LIKE ? ESCAPE '\\')`
		args = append(args, kw, kw, kw)
	}

	ctx, cancel := context.WithTimeout(r.Context(), adminQueryTimeout)
	defer cancel()

	// 总条数（分页控件计算总页数）
	var total int64
	if err := a.dbh.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM t_send_record WHERE "+where, args...).Scan(&total); err != nil {
		a.fail(w, "统计记录总数失败: "+err.Error())
		return
	}

	// 当前页数据（按 id 倒序，最新在前）
	query := `SELECT id, subject, body, sender_name, recipient_email, status, retry_count, error_msg, created_at, updated_at, sent_at
		FROM t_send_record WHERE ` + where + ` ORDER BY id DESC LIMIT ? OFFSET ?`
	rows, err := a.dbh.QueryContext(ctx, query, append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		a.fail(w, "查询记录失败: "+err.Error())
		return
	}
	defer rows.Close()

	items := make([]recordRow, 0, pageSize)
	for rows.Next() {
		var row recordRow
		var createdAt, updatedAt time.Time
		var sentAt sql.NullTime
		if err := rows.Scan(&row.ID, &row.Subject, &row.Body, &row.SenderName, &row.RecipientEmail,
			&row.Status, &row.RetryCount, &row.ErrorMsg, &createdAt, &updatedAt, &sentAt); err != nil {
			a.fail(w, "扫描记录行失败: "+err.Error())
			return
		}
		// 列表仅返回正文预览（正文可达 1MB，全量返回会拖垮列表页）
		row.Body = service.Truncate(row.Body, recordBodyPreview)
		row.CreatedAt = createdAt.Format("2006-01-02 15:04:05")
		row.UpdatedAt = updatedAt.Format("2006-01-02 15:04:05")
		if sentAt.Valid {
			s := sentAt.Time.Format("2006-01-02 15:04:05")
			row.SentAt = &s
		}
		items = append(items, row)
	}
	if err := rows.Err(); err != nil {
		a.fail(w, "遍历记录结果集失败: "+err.Error())
		return
	}

	// ---- 统计指标：全量总数 + 今日/本月新增（created_at 为本地时区，边界按本地时间计算）----
	var stats recordStats
	if err := a.dbh.QueryRowContext(ctx, "SELECT COUNT(*) FROM t_send_record").Scan(&stats.TotalAll); err != nil {
		a.fail(w, "统计记录指标失败: "+err.Error())
		return
	}
	now := time.Now()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	if err := a.dbh.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM t_send_record WHERE created_at >= ?", monthStart).Scan(&stats.Month); err != nil {
		a.fail(w, "统计记录指标失败: "+err.Error())
		return
	}
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if err := a.dbh.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM t_send_record WHERE created_at >= ?", todayStart).Scan(&stats.Today); err != nil {
		a.fail(w, "统计记录指标失败: "+err.Error())
		return
	}

	a.writeAdminJSON(w, CodeOK, "ok", map[string]any{
		"total": total, "page": page, "page_size": pageSize, "items": items, "stats": stats,
	})
}

// escapeLike 转义 LIKE 通配符（\ % _），配合 ESCAPE '\\' 使用，防止关键词注入通配符
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// RecordDetail GET /api/admin/records/detail?id=：单条记录全文（含完整正文与错误信息）
func (a *AdminHandler) RecordDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil || id <= 0 {
		a.fail(w, "参数 id 非法")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), adminQueryTimeout)
	defer cancel()

	var row recordRow
	var createdAt, updatedAt time.Time
	var sentAt sql.NullTime
	err = a.dbh.QueryRowContext(ctx, `
		SELECT id, subject, body, sender_name, recipient_email, status, retry_count, error_msg, created_at, updated_at, sent_at
		FROM t_send_record WHERE id = ?`, id).
		Scan(&row.ID, &row.Subject, &row.Body, &row.SenderName, &row.RecipientEmail,
			&row.Status, &row.RetryCount, &row.ErrorMsg, &createdAt, &updatedAt, &sentAt)
	if errors.Is(err, sql.ErrNoRows) {
		a.fail(w, "记录不存在")
		return
	}
	if err != nil {
		a.fail(w, "查询记录详情失败: "+err.Error())
		return
	}
	row.CreatedAt = createdAt.Format("2006-01-02 15:04:05")
	row.UpdatedAt = updatedAt.Format("2006-01-02 15:04:05")
	if sentAt.Valid {
		s := sentAt.Time.Format("2006-01-02 15:04:05")
		row.SentAt = &s
	}
	a.writeAdminJSON(w, CodeOK, "ok", row)
}

// DeleteRecords DELETE /api/admin/records：批量删除（请求体 {"ids":[...]}，单条删除即传一个元素）。
func (a *AdminHandler) DeleteRecords(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, adminMaxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		a.fail(w, "请求体读取失败: "+err.Error())
		return
	}
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		a.fail(w, "JSON 解析失败: "+err.Error())
		return
	}
	if len(req.IDs) == 0 {
		a.fail(w, "ids 不能为空")
		return
	}
	if len(req.IDs) > recordsMaxBatchDel {
		a.fail(w, fmt.Sprintf("单次最多删除 %d 条", recordsMaxBatchDel))
		return
	}
	// 校验 id 均为正数，同时生成 IN 占位符
	ph := make([]string, len(req.IDs))
	args := make([]any, len(req.IDs))
	for i, id := range req.IDs {
		if id <= 0 {
			a.fail(w, "存在非法 id")
			return
		}
		ph[i] = "?"
		args[i] = id
	}

	ctx, cancel := context.WithTimeout(r.Context(), adminQueryTimeout)
	defer cancel()

	res, err := a.dbh.ExecContext(ctx,
		"DELETE FROM t_send_record WHERE id IN ("+strings.Join(ph, ",")+")", args...)
	if err != nil {
		a.fail(w, "删除记录失败: "+err.Error())
		return
	}
	n, _ := res.RowsAffected()
	a.logger.Warn("管理后台删除发信记录", "ids", req.IDs, "deleted", n)
	a.writeAdminJSON(w, CodeOK, "ok", map[string]any{"deleted": n})
}

// ---------------------------------------------------------------------------
// 实时日志流（SSE）
// ---------------------------------------------------------------------------

// LogStream GET /api/admin/logs/stream：SSE 实时推送运行日志。
// 连接建立先回放环形缓冲历史；断线重连时依据 Last-Event-ID 续传（不重复推送）。
func (a *AdminHandler) LogStream(w http.ResponseWriter, r *http.Request) {
	// SSE 响应头：禁缓存、禁代理缓冲、保持长连接
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	// retry：浏览器 EventSource 断线后的自动重连等待（毫秒）
	if _, err := io.WriteString(w, "retry: 3000\n\n"); err != nil {
		return
	}

	history, ch, cancel := a.hub.Subscribe()
	defer cancel() // 连接结束时注销订阅，回收 channel

	// 历史回放：仅推送序号大于 Last-Event-ID 的条目（重连去重）
	lastID := int64(0)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			lastID = n
		}
	}
	for _, e := range history {
		if e.Seq > lastID {
			if !writeSSE(w, e) {
				return
			}
		}
	}
	_ = rc.Flush()

	// 实时转发 + 心跳保活（防止代理/浏览器空闲断开）
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done(): // 客户端断开
			return
		case e := <-ch:
			if !writeSSE(w, e) {
				return
			}
			_ = rc.Flush()
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}

// writeSSE 写出一条 SSE 事件（id 供断线重连续传）。写失败（客户端已断开）返回 false。
func writeSSE(w io.Writer, e service.LogEntry) bool {
	b, err := json.Marshal(e)
	if err != nil {
		return true // 序列化固定结构不可能失败；即使失败也跳过该条继续流
	}
	if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.Seq, b); err != nil {
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// 平滑重启
// ---------------------------------------------------------------------------

// Restart POST /api/admin/restart：触发平滑重启。
// 响应先行送达客户端，随后异步触发主流程优雅退出（停任务→停 HTTP→关 DB）并拉起新进程。
func (a *AdminHandler) Restart(w http.ResponseWriter, r *http.Request) {
	a.writeAdminJSON(w, CodeOK, "重启请求已受理，服务正在优雅退出并拉起新进程", nil)
	go func() {
		// HTTP 200 已写出；保守等待响应可靠送达客户端后再触发退出
		time.Sleep(restartRespFlushWait)
		a.restart.Trigger()
	}()
}
