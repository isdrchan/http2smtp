package service

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 业务配置默认值（t_config 中缺失/非法时回退，并输出告警日志）
const (
	DefaultSMTPEncryption   = "ssl" // SMTP 加密方式默认：隐式 TLS
	DefaultSMTPPortSSL      = 465   // ssl 模式默认端口
	DefaultSMTPPortSTARTTLS = 587   // starttls 模式默认端口
	DefaultSMTPPortNone     = 25    // none 模式默认端口
	DefaultSMTPTimeoutSec   = 30    // SMTP 会话总超时（秒）
	DefaultSendIntervalSec  = 5     // 定时任务间隔（秒）
	DefaultMaxRetry         = 3     // 发送失败最大重试次数
	DefaultListenPort       = 8080  // HTTP 监听端口
)

// SMTPConfig 一次发送所需的完整 SMTP 配置快照（发送过程中不变化，避免读到半更新状态）
type SMTPConfig struct {
	Host       string        // SMTP 服务器地址
	Port       int           // SMTP 端口
	Username   string        // 认证用户名（通常即发件人地址）
	Password   string        // 认证密码
	Encryption string        // 加密方式：ssl | starttls | none
	SkipVerify bool          // 是否跳过 TLS 证书校验（仅内网自签场景）
	FromName   string        // 默认发信人显示名
	Recipient  string        // 预置收信邮箱
	Timeout    time.Duration // 连接+握手+认证+发送总超时
}

// ConfigCache 是 t_config 表的内存缓存。
// 并发安全设计：RWMutex 保护，读走 RLock 且锁内仅查 map（无 IO，最小持锁），
// Refresh 走写锁整表替换 map 引用；任何配置读取都做类型/范围/枚举校验并降级回退。
type ConfigCache struct {
	mu     sync.RWMutex
	values map[string]string
	logger *slog.Logger
}

// NewConfigCache 创建配置缓存（初始为空，需调用 Refresh 从数据库加载）
func NewConfigCache(logger *slog.Logger) *ConfigCache {
	return &ConfigCache{logger: logger}
}

// Refresh 全量重读 t_config 并原子替换缓存；DB 异常时保留旧值继续服务（降级）。
// 同时输出配置变更日志，便于排障（密码类配置只显示 ***）。
func (c *ConfigCache) Refresh(ctx context.Context, dbh *sql.DB) error {
	rows, err := dbh.QueryContext(ctx, `SELECT config_key, config_value FROM t_config`)
	if err != nil {
		return fmt.Errorf("查询 t_config 失败: %w", err)
	}
	defer rows.Close() // rows 必须关闭，防止连接泄漏

	fresh := make(map[string]string, 32)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return fmt.Errorf("扫描 t_config 行失败: %w", err)
		}
		fresh[k] = v
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("遍历 t_config 结果集失败: %w", err)
	}

	// 写锁内仅替换 map 引用，不做任何 IO（最小持锁原则）
	c.mu.Lock()
	old := c.values
	c.values = fresh
	c.mu.Unlock()

	if old == nil {
		c.logger.Info("配置缓存已初始化", "count", len(fresh))
		return nil
	}
	// 输出变更 diff（首次加载后才有对比意义）
	for k, nv := range fresh {
		ov, existed := old[k]
		if !existed || ov != nv {
			if strings.Contains(k, "password") {
				c.logger.Info("配置项已变更", "key", k, "value", "***")
			} else {
				c.logger.Info("配置项已变更", "key", k, "value", nv)
			}
		}
	}
	// 跳过证书校验属于危险配置，值变为 true 时输出醒目告警
	if fresh["smtp_ssl_skip_verify"] == "true" && old["smtp_ssl_skip_verify"] != "true" {
		c.logger.Warn("smtp_ssl_skip_verify 已开启：将跳过 SMTP TLS 证书校验，仅建议内网自签证书场景临时使用，生产环境请改回 false")
	}
	return nil
}

// get 读缓存（读锁内仅查 map，无 IO）
func (c *ConfigCache) get(key string) (string, bool) {
	c.mu.RLock()
	v, ok := c.values[key]
	c.mu.RUnlock()
	return v, ok
}

// getTrimmed 读取并去除首尾空白（密码之外的配置均适用）
func (c *ConfigCache) getTrimmed(key string) string {
	v, _ := c.get(key)
	return strings.TrimSpace(v)
}

// getRaw 读取原始值不去噪（密码可能合法地包含首尾空格）
func (c *ConfigCache) getRaw(key string) string {
	v, _ := c.get(key)
	return v
}

// getInt 读取整型配置并做范围校验：缺失/空/解析失败/越界 → 回退默认值并告警
func (c *ConfigCache) getInt(key string, def, min, max int) int {
	v, ok := c.get(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < min || n > max {
		c.logger.Warn("配置项非法，已回退默认值",
			"key", key, "value", v, "default", def, "allowed_range", fmt.Sprintf("[%d,%d]", min, max))
		return def
	}
	return n
}

// getBool 读取布尔配置：true/1/yes → true；false/0/no → false；其余回退默认值
func (c *ConfigCache) getBool(key string, def bool) bool {
	v, ok := c.get(key)
	if !ok {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes":
		return true
	case "false", "0", "no":
		return false
	}
	return def
}

// SMTPConfig 组装一份 SMTP 配置快照（含枚举/范围校验与默认值回退）。
// 每次发送前从缓存读取，支持在线调整。
func (c *ConfigCache) SMTPConfig() SMTPConfig {
	cfg := SMTPConfig{
		Host:      c.getTrimmed("smtp_host"),
		Username:  c.getTrimmed("smtp_username"),
		Password:  c.getRaw("smtp_password"), // 密码不去噪
		FromName:  c.getTrimmed("smtp_from_name"),
		Recipient: c.getTrimmed("recipient_email"),
	}

	// 加密方式：合法枚举 ssl/starttls/none，非法回退 ssl 并告警（不得 panic）
	enc := strings.ToLower(c.getTrimmed("smtp_encryption"))
	switch enc {
	case "ssl", "starttls", "none":
	default:
		c.logger.Warn("smtp_encryption 配置非法，回退默认值",
			"value", c.getTrimmed("smtp_encryption"), "default", DefaultSMTPEncryption,
			"allowed", "ssl|starttls|none")
		enc = DefaultSMTPEncryption
	}
	cfg.Encryption = enc

	// 端口：未配置或非法时按加密方式回退默认端口（465/587/25）
	defPort := DefaultSMTPPortSSL
	switch enc {
	case "starttls":
		defPort = DefaultSMTPPortSTARTTLS
	case "none":
		defPort = DefaultSMTPPortNone
	}
	cfg.Port = c.getInt("smtp_port", defPort, 1, 65535)

	cfg.SkipVerify = c.getBool("smtp_ssl_skip_verify", false)
	cfg.Timeout = c.SMTPTimeout()
	return cfg
}

// SMTPTimeout SMTP 会话总超时（秒级配置 → duration，范围 1-600）
func (c *ConfigCache) SMTPTimeout() time.Duration {
	return time.Duration(c.getInt("smtp_timeout_seconds", DefaultSMTPTimeoutSec, 1, 600)) * time.Second
}

// SendInterval 定时任务扫描间隔（秒级配置 → duration，范围 1-86400）
func (c *ConfigCache) SendInterval() time.Duration {
	return time.Duration(c.getInt("send_task_interval_seconds", DefaultSendIntervalSec, 1, 86400)) * time.Second
}

// MaxRetry 发送失败最大重试次数（范围 0-100，0 表示失败即终态）
func (c *ConfigCache) MaxRetry() int {
	return c.getInt("max_retry_count", DefaultMaxRetry, 0, 100)
}

// ListenPort HTTP 监听端口（范围 1-65535；仅启动时读取，修改需重启）
func (c *ConfigCache) ListenPort() int {
	return c.getInt("http_listen_port", DefaultListenPort, 1, 65535)
}
