package service

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"

	"http2smtp/internal/model"
)

// fetchBatchSize 每轮定时任务最多处理的记录条数（控制单轮耗时与内存占用）
const fetchBatchSize = 50

// SendTask 定时发送任务：周期扫描待发送记录 → 条件更新抢占 → SMTP 发送 → 状态回写。
//
// 并发模型（防死锁/防泄漏设计）：
//   - 单实例内任务串行执行（atomic 防重入），全程无后台 goroutine 按记录扩张，
//     从源头避免无界 goroutine；
//   - 多实例/多进程部署时依靠数据库条件更新（claim）抢占，天然防重复发送；
//   - 全部 DB 操作带超时 ctx；SMTP 发送受会话 deadline 约束，无任何可无限阻塞的点。
type SendTask struct {
	dbh     *sql.DB
	cache   *ConfigCache
	logger  *slog.Logger
	running atomic.Bool // 防重入标志：上一轮未结束时跳过本轮触发
}

// NewSendTask 创建定时发送任务
func NewSendTask(dbh *sql.DB, cache *ConfigCache, logger *slog.Logger) *SendTask {
	return &SendTask{dbh: dbh, cache: cache, logger: logger}
}

// Run 任务主循环（必须经由 SafeGo 在独立 goroutine 中运行）。
// Ticker 全程只创建一次并 defer Stop()（禁止循环内反复创建造成泄漏）；
// 扫描间隔热读取配置，变更后从下一轮生效。
func (t *SendTask) Run(ctx context.Context) {
	t.logger.Info("定时发送任务已启动",
		"interval", t.cache.SendInterval().String(),
		"batch_size", fetchBatchSize)

	// 启动立即执行一轮（含脏状态回收，尽快消化积压与上次崩溃残留）
	t.processOnce(ctx)

	interval := t.cache.SendInterval()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// 收到退出信号：停止扫描；进行中的单条发送不受影响（内部用独立 ctx），自然完成后回写状态
			t.logger.Info("定时发送任务已停止")
			return
		case <-ticker.C:
			t.processOnce(ctx)
			// 间隔热读取：配置变更后下一轮生效
			if ni := t.cache.SendInterval(); ni != interval {
				interval = ni
				ticker.Reset(interval)
				t.logger.Info("定时任务间隔已调整", "interval", interval.String())
			}
		}
	}
}

// processOnce 单轮处理：防重入 → 刷新配置 → 回收脏状态 → 拉取待发送 → 逐条抢占发送。
// 整轮 recover 包裹：轮内任何 panic 仅记日志，不影响进程与后续轮次。
func (t *SendTask) processOnce(taskCtx context.Context) {
	defer func() {
		if rec := recover(); rec != nil {
			t.logger.Error("定时任务单轮处理 panic 已恢复", "panic", rec, "stack", string(debug.Stack()))
		}
	}()

	// 防重入：上一轮尚未结束时直接跳过（当前为单 goroutine 串行模型，属双保险）
	if !t.running.CompareAndSwap(false, true) {
		return
	}
	defer t.running.Store(false)

	// 本轮"扫描阶段"（刷新配置/回收脏状态/查询待发送）使用独立短超时 ctx，
	// 不继承退出信号：保证优雅退出时本轮扫描可自然完成，不产生半状态脏数据。
	// 每条记录的发送阶段另有独立超时（见 sendOne），不受此全局超时约束。
	scanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 每轮热读取最新配置（失败沿用旧缓存，降级不中断）
	if err := t.cache.Refresh(scanCtx, t.dbh); err != nil {
		t.logger.Error("刷新配置缓存失败，沿用旧配置继续", "error", err.Error())
	}

	// 回收"发送中"脏状态（进程崩溃/被杀残留的 status=1 记录）
	t.recoverStuck(scanCtx)

	// 拉取一批待发送记录
	records := t.fetchPending(scanCtx)
	if len(records) == 0 {
		return
	}
	t.logger.Info("本轮扫描到待发送记录", "count", len(records))

	// 批内共用一份 SMTP 配置快照（一轮数秒内配置变化影响可忽略）
	smtpCfg := t.cache.SMTPConfig()
	for _, r := range records {
		// 优雅退出检查：收到退出信号后不再发起新的发送，剩余记录留待下次
		select {
		case <-taskCtx.Done():
			t.logger.Info("收到退出信号，本轮剩余记录留待下次处理", "skipped", len(records))
			return
		default:
		}
		t.sendOne(r, &smtpCfg)
	}
}

// fetchPending 查询一批待发送记录（ORDER BY created_at 走 idx_status_created 索引）
func (t *SendTask) fetchPending(ctx context.Context) []*model.SendRecord {
	// LIMIT 使用常量拼接（fetchBatchSize 为编译期常量，无注入风险）
	query := fmt.Sprintf(`
		SELECT id, subject, body, sender_name, recipient_email, retry_count
		FROM t_send_record
		WHERE status = %d
		ORDER BY created_at ASC, id ASC
		LIMIT %d`, model.StatusPending, fetchBatchSize)

	rows, err := t.dbh.QueryContext(ctx, query)
	if err != nil {
		t.logger.Error("查询待发送记录失败", "error", err.Error())
		return nil
	}
	defer rows.Close() // rows 必须关闭，防止连接无法归还池

	var list []*model.SendRecord
	for rows.Next() {
		r := &model.SendRecord{}
		if err := rows.Scan(&r.ID, &r.Subject, &r.Body, &r.SenderName, &r.RecipientEmail, &r.RetryCount); err != nil {
			t.logger.Error("扫描待发送记录行失败", "error", err.Error())
			return list // 已扫描部分继续处理，不因单行异常丢弃整批
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		t.logger.Error("遍历待发送记录结果集失败", "error", err.Error())
	}
	return list
}

// claim 条件更新抢占：仅当记录仍为"待发送"时才置为"发送中"，
// 影响行数为 0 说明已被其他实例/轮次处理，直接跳过——多实例部署下防重复发送的核心。
func (t *SendTask) claim(ctx context.Context, id int64) bool {
	res, err := t.dbh.ExecContext(ctx, `
		UPDATE t_send_record
		SET status = ?, updated_at = NOW()
		WHERE id = ? AND status = ?`,
		model.StatusSending, id, model.StatusPending)
	if err != nil {
		t.logger.Error("抢占记录失败（数据库异常，本轮跳过该记录）", "id", id, "error", err.Error())
		return false
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.logger.Error("获取抢占影响行数失败", "id", id, "error", err.Error())
		return false
	}
	if n == 0 {
		t.logger.Warn("抢占记录失败（已被其他实例/轮次处理，跳过）", "id", id)
		return false
	}
	return true
}

// sendOne 发送单条记录并回写状态；每条独立 recover，单条 panic 不影响整轮。
//
// 状态流转：
//
//	成功        → status=2，回写 sent_at；
//	失败且未达上限 → retry_count+1、error_msg 回写、status 回置 0 等待下一轮重试；
//	失败且已达上限 → retry_count+1、status=3（终态），不再重试。
func (t *SendTask) sendOne(r *model.SendRecord, smtpCfg *SMTPConfig) {
	defer func() {
		if rec := recover(); rec != nil {
			// panic 后状态停留在"发送中"：交由脏状态回收机制超时重置，此处只记日志
			t.logger.Error("单条发送 panic 已恢复（记录将由脏状态回收机制兜底）",
				"id", r.ID, "panic", rec, "stack", string(debug.Stack()))
		}
	}()

	// 单条记录独立超时：SMTP 会话超时 + 30 秒余量（覆盖前后两次 DB 状态回写），
	// 不继承任务退出信号：优雅退出时进行中的发送可自然完成、状态完整回写
	ctx, cancel := context.WithTimeout(context.Background(), smtpCfg.Timeout+30*time.Second)
	defer cancel()

	// 条件更新抢占，防并发重复发送
	if !t.claim(ctx, r.ID) {
		return
	}

	// 收件人优先使用入库时固化的值（请求入库瞬间从配置读取），
	// 配置后续变更不影响已入库记录的投递目标；缺失时回退当前配置（历史数据兜底）
	recipient := r.RecipientEmail
	if recipient == "" {
		recipient = smtpCfg.Recipient
	}
	// 复制配置快照并覆盖收件人，保证"实际发送对象 = 入库固化值"
	cfg := *smtpCfg
	cfg.Recipient = recipient

	t.logger.Info("开始发送邮件",
		"id", r.ID,
		"subject", Truncate(r.Subject, 64),
		"recipient", recipient,
		"encryption", cfg.Encryption,
		"smtp_addr", fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		"attempt", r.RetryCount+1)

	start := time.Now()
	err := SendMail(&cfg, r.Subject, r.Body, r.SenderName)
	cost := time.Since(start)

	if err == nil {
		// 成功：置 2 并回写 sent_at（保持 retry_count 不变）
		if uerr := t.updateStatus(ctx, r.ID, model.StatusSuccess, r.RetryCount, "发送成功", true); uerr != nil {
			t.logger.Error("回写成功状态失败（记录停留在发送中，将由脏状态回收机制兜底）",
				"id", r.ID, "error", uerr.Error())
			return
		}
		t.logger.Info("发送成功", "id", r.ID, "cost_ms", cost.Milliseconds(), "recipient", recipient)
		return
	}

	// 失败：重试计数 +1，回写错误信息（截断保护列宽）
	newRetry := r.RetryCount + 1
	maxRetry := t.cache.MaxRetry() // 每条实时读取，支持在线调整
	errMsg := Truncate(err.Error(), 1000)

	if newRetry >= maxRetry {
		// 达到最大重试次数：置终态 3，不再重试
		if uerr := t.updateStatus(ctx, r.ID, model.StatusFailed, newRetry, errMsg, false); uerr != nil {
			t.logger.Error("回写终态失败状态出错（记录停留在发送中，将由脏状态回收机制兜底）",
				"id", r.ID, "error", uerr.Error())
			return
		}
		t.logger.Error("发送失败且已达最大重试次数，置为终态",
			"id", r.ID, "retry_count", newRetry, "max_retry", maxRetry,
			"cost_ms", cost.Milliseconds(), "error", errMsg)
		return
	}

	// 未达上限：回置待发送 0，等待下一轮重试（重试间隔沿用定时任务周期）
	if uerr := t.updateStatus(ctx, r.ID, model.StatusPending, newRetry, errMsg, false); uerr != nil {
		t.logger.Error("回写重试状态出错（记录停留在发送中，将由脏状态回收机制兜底）",
			"id", r.ID, "error", uerr.Error())
		return
	}
	t.logger.Warn("发送失败，等待下一轮重试",
		"id", r.ID, "retry_count", newRetry, "max_retry", maxRetry,
		"next_attempt_in", t.cache.SendInterval().String(),
		"cost_ms", cost.Milliseconds(), "error", errMsg)
}

// updateStatus 条件回写状态（仅当记录当前仍为"发送中"时生效）：
// 防止覆盖脏状态回收进程已重置为"待发送"且被其他实例重新处理后的结果。
func (t *SendTask) updateStatus(ctx context.Context, id int64, status, retryCount int, errMsg string, setSentAt bool) error {
	var query string
	if setSentAt {
		query = `
			UPDATE t_send_record
			SET status = ?, retry_count = ?, error_msg = ?, sent_at = NOW(), updated_at = NOW()
			WHERE id = ? AND status = ?`
	} else {
		query = `
			UPDATE t_send_record
			SET status = ?, retry_count = ?, error_msg = ?, updated_at = NOW()
			WHERE id = ? AND status = ?`
	}
	_, err := t.dbh.ExecContext(ctx, query, status, retryCount, errMsg, id, model.StatusSending)
	return err
}

// recoverStuck 回收"发送中"脏状态：
// 进程崩溃/被 kill -9 后会残留 status=1 的记录，若不处理将永久卡死。
// 超过阈值（2×SMTP 超时，下限 60 秒）仍未完成的记录重置为"待发送"重新投递。
// 每轮任务开头执行一次，覆盖"启动时回收"与"运行期持续回收"两种场景。
func (t *SendTask) recoverStuck(ctx context.Context) {
	// 阈值 = 2 × SMTP 会话超时；设 60 秒下限，规避 DB 时间精度（秒级）与时钟抖动导致的误回收
	thresholdSec := int((2 * t.cache.SMTPTimeout()).Seconds())
	if thresholdSec < 60 {
		thresholdSec = 60
	}

	res, err := t.dbh.ExecContext(ctx, `
		UPDATE t_send_record
		SET status = ?,
		    error_msg = LEFT(CONCAT_WS(' | ', NULLIF(error_msg, ''), '发送中超时，重置为待发送重投'), 1000),
		    updated_at = NOW()
		WHERE status = ?
		  AND updated_at < DATE_SUB(NOW(), INTERVAL ? SECOND)`,
		model.StatusPending, model.StatusSending, thresholdSec)
	if err != nil {
		t.logger.Error("回收发送中脏状态失败", "error", err.Error())
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.logger.Error("获取脏状态回收影响行数失败", "error", err.Error())
		return
	}
	if n > 0 {
		t.logger.Warn("已回收发送中超时记录（重置为待发送）",
			"count", n, "threshold_seconds", thresholdSec)
	}
}
