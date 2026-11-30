// Package db 负责 MySQL 连接管理（指数退避重试）、连接池配置、自动建表与预置数据。
package db

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-sql-driver/mysql"

	"http2smtp/internal/config"
)

// 连接重试策略：最多尝试 6 次，退避 1s/2s/4s/8s/16s
const (
	connectMaxAttempts = 6
	pingTimeout        = 10 * time.Second // 单次 Ping 超时
)

// ddlConfig 配置表 DDL（key/value 行式存储，便于扩展）
const ddlConfig = `
CREATE TABLE IF NOT EXISTS t_config (
  id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '主键',
  config_key   VARCHAR(64)  NOT NULL COMMENT '配置键（唯一）',
  config_value VARCHAR(512) NOT NULL DEFAULT '' COMMENT '配置值',
  remark       VARCHAR(255) NOT NULL DEFAULT '' COMMENT '配置说明',
  created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '创建时间',
  updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT '更新时间',
  PRIMARY KEY (id),
  UNIQUE KEY uk_config_key (config_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='系统配置表（key/value 行式存储）';`

// ddlSendRecord 发送记录表 DDL（status+created_at 联合索引，供定时任务扫描）
const ddlSendRecord = `
CREATE TABLE IF NOT EXISTS t_send_record (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '主键',
  subject         VARCHAR(998)  NOT NULL DEFAULT '' COMMENT '邮件主题（超长自动截断，对齐 RFC 5322 单行上限）',
  body            MEDIUMTEXT    NOT NULL COMMENT '邮件正文',
  sender_name     VARCHAR(128)  NOT NULL DEFAULT '' COMMENT '发件人显示名（请求方携带）',
  recipient_email VARCHAR(128)  NOT NULL DEFAULT '' COMMENT '收信邮箱',
  status          TINYINT       NOT NULL DEFAULT 0 COMMENT '状态：0待发送 1发送中 2发送成功 3发送失败(终态)',
  retry_count     INT           NOT NULL DEFAULT 0 COMMENT '已重试次数',
  error_msg       VARCHAR(1024) NOT NULL DEFAULT '' COMMENT '最近一次失败错误信息',
  created_at      DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '创建时间',
  updated_at      DATETIME      NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT '更新时间',
  sent_at         DATETIME      NULL DEFAULT NULL COMMENT '发送成功时间',
  PRIMARY KEY (id),
  KEY idx_status_created (status, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='邮件发送记录表';`

// seedConfig 预置配置数据（INSERT IGNORE 幂等：已存在的 key 不会被覆盖，保护用户手工修改过的值）
const seedConfig = `
INSERT IGNORE INTO t_config (config_key, config_value, remark) VALUES
('smtp_host', 'smtp.example.com', 'SMTP 服务器地址'),
('smtp_port', '465', 'SMTP 端口：常用组合 465+ssl / 587+starttls / 25+none 或 25+starttls'),
('smtp_username', 'user@example.com', 'SMTP 认证用户名（通常为邮箱地址，同时用作发件人地址）'),
('smtp_password', 'change_me', 'SMTP 认证密码'),
('smtp_encryption', 'ssl', 'SMTP 加密方式：ssl(隐式TLS,465) / starttls(显式TLS,587或25) / none(明文,25)，非法值回退 ssl'),
('smtp_ssl_skip_verify', 'false', '是否跳过 TLS 证书校验（仅内网自签证书场景临时开启，生产保持 false）'),
('smtp_from_name', '邮件通知', '默认发信人显示名（请求未携带 sender_name 时使用）'),
('recipient_email', 'notify@example.com', '预置收信邮箱'),
('http_listen_port', '8080', 'HTTP 监听端口（1-65535，修改后需重启生效）'),
('send_task_interval_seconds', '5', '定时任务扫描间隔/重试间隔（秒，>0，支持热读取）'),
('max_retry_count', '3', '发送失败最大重试次数（>=0，支持在线调整）'),
('smtp_timeout_seconds', '30', 'SMTP 连接+握手+认证+发送总超时（秒，>0）');`

// Connect 建立数据库连接：失败按指数退避有限重试，仍失败返回错误（由上层明确退出）。
// 成功后配置连接池参数，防止连接泄漏与失效连接堆积。
func Connect(cfg *config.DBConfig, logger *slog.Logger) (*sql.DB, error) {
	// 使用 mysql.Config 构造 DSN，自动处理密码中的特殊字符转义
	mc := mysql.Config{
		User:         cfg.Username,
		Passwd:       cfg.Password,
		Net:          "tcp",
		Addr:         fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		DBName:       cfg.Database,
		Params:       map[string]string{"charset": "utf8mb4"}, // 连接字符集
		ParseTime:    true,                                    // DATETIME 扫描为 time.Time 所必需
		Loc:          time.Local,                              // 时间解析时区
		Timeout:      10 * time.Second,                        // 拨号超时
		ReadTimeout:  10 * time.Second,                        // 读超时，防查询挂起
		WriteTimeout: 10 * time.Second,                        // 写超时，防写入挂起
		// 注意：mysql.Config 的 bool 零值为 false，FormatDSN 会把零值显式写进 DSN，
		// 导致使用 mysql_native_password 插件的账号（MySQL 5.7 默认/老账号）被拒绝，
		// 报错 "this user requires mysql native password authentication"，这里必须显式开启
		AllowNativePasswords: true,
	}
	// 会话时区对齐应用本地时区：t_send_record 的时间列（created_at/updated_at/sent_at）
	// 全部由 MySQL 端 NOW()/CURRENT_TIMESTAMP 生成，若不设置会话时区，
	// MySQL 服务器为 UTC 时入库时间会与本地时间偏移（如差 8 小时）。
	// 按本地偏移拼 ±HH:MM（如 +08:00，兼容半时区 +05:30）
	_, offsetSec := time.Now().Zone()
	sign := "+"
	if offsetSec < 0 {
		sign = "-"
		offsetSec = -offsetSec
	}
	mc.Params["time_zone"] = "'" + fmt.Sprintf("%s%02d:%02d", sign, offsetSec/3600, (offsetSec%3600)/60) + "'"

	dsn := mc.FormatDSN()

	var dbh *sql.DB
	var lastErr error
	for attempt := 1; attempt <= connectMaxAttempts; attempt++ {
		dbh, lastErr = tryOpen(dsn)
		if lastErr == nil {
			logger.Info("MySQL 连接成功", "host", cfg.Host, "port", cfg.Port, "database", cfg.Database, "attempt", attempt)
			break
		}
		if attempt == connectMaxAttempts {
			break
		}
		// 指数退避：1s, 2s, 4s, 8s, 16s
		wait := time.Duration(1<<uint(attempt-1)) * time.Second
		logger.Warn("MySQL 连接失败，退避后重试",
			"attempt", attempt, "next_wait", wait.String(), "error", lastErr.Error())
		time.Sleep(wait)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("连接 MySQL 失败（已尝试 %d 次）: %w", connectMaxAttempts, lastErr)
	}

	// 连接池参数：限制打开数、空闲数与连接寿命，兼顾性能与资源回收
	dbh.SetMaxOpenConns(cfg.MaxOpenConns)
	dbh.SetMaxIdleConns(cfg.MaxIdleConns)
	dbh.SetConnMaxLifetime(cfg.Lifetime)
	dbh.SetConnMaxIdleTime(cfg.IdleTime)
	logger.Info("连接池参数已配置",
		"max_open_conns", cfg.MaxOpenConns, "max_idle_conns", cfg.MaxIdleConns,
		"conn_max_lifetime", cfg.Lifetime.String(), "conn_max_idle_time", cfg.IdleTime.String())
	return dbh, nil
}

// tryOpen 打开连接并 Ping 验证（sql.Open 惰性连接，必须 Ping 才能确认可用）
func tryOpen(dsn string) (*sql.DB, error) {
	dbh, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	if err := dbh.PingContext(ctx); err != nil {
		_ = dbh.Close() // 打开失败的连接池也要释放，避免句柄泄漏
		return nil, err
	}
	return dbh, nil
}

// InitSchema 自动建表并写入预置配置数据（幂等，可重复执行）
func InitSchema(dbh *sql.DB, logger *slog.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, item := range []struct{ name, ddl string }{
		{"t_config", ddlConfig},
		{"t_send_record", ddlSendRecord},
	} {
		if _, err := dbh.ExecContext(ctx, item.ddl); err != nil {
			return fmt.Errorf("创建表 %s 失败: %w", item.name, err)
		}
		logger.Info("数据表已就绪", "table", item.name)
	}

	if _, err := dbh.ExecContext(ctx, seedConfig); err != nil {
		return fmt.Errorf("写入预置配置数据失败: %w", err)
	}
	logger.Info("预置配置数据已就绪（INSERT IGNORE 幂等）", "table", "t_config")
	return nil
}
