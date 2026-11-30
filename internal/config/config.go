// Package config 负责加载并校验 YAML 配置文件（仅 MySQL 连接信息）。
// 业务配置（SMTP、端口、重试等）存于数据库表 t_config，见 internal/service.ConfigCache。
package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// 连接池参数默认值（YAML 缺失或非法时回退，并产生告警）
const (
	defaultMySQLHost       = "127.0.0.1"
	defaultMySQLPort       = 3306
	defaultMaxOpenConns    = 20
	defaultMaxIdleConns    = 10
	defaultConnMaxLifetime = 30 * time.Minute
	defaultConnMaxIdleTime = 10 * time.Minute
)

// DBConfig MySQL 连接与连接池配置
type DBConfig struct {
	Host            string `yaml:"host"`               // MySQL 地址
	Port            int    `yaml:"port"`               // MySQL 端口
	Username        string `yaml:"username"`           // 用户名
	Password        string `yaml:"password"`           // 密码
	Database        string `yaml:"database"`           // 数据库名
	MaxOpenConns    int    `yaml:"max_open_conns"`     // 连接池：最大打开连接数
	MaxIdleConns    int    `yaml:"max_idle_conns"`     // 连接池：最大空闲连接数
	ConnMaxLifetime string `yaml:"conn_max_lifetime"`  // 连接最大存活时间（"30m" 形式）
	ConnMaxIdleTime string `yaml:"conn_max_idle_time"` // 空闲连接最大存活时间（"10m" 形式）

	// 以下为 Load 时解析 duration 字符串后的结果，不参与 YAML 反序列化
	Lifetime time.Duration `yaml:"-"`
	IdleTime time.Duration `yaml:"-"`
}

// Config 服务配置根结构
type Config struct {
	MySQL DBConfig `yaml:"mysql"`
}

// Load 从指定路径读取 YAML 配置。
// 返回：配置对象、告警列表（非法项已回退默认值，不中断启动）、致命错误（文件不存在/解析失败）。
func Load(path string) (*Config, []string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
	}
	var c Config
	if err := yaml.Unmarshal(raw, &c); err != nil {
		return nil, nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}
	warnings := c.sanitize()
	return &c, warnings, nil
}

// sanitize 对配置项做类型与范围校验：非法项回退默认值并返回告警列表（降级策略，不返回错误）
func (c *Config) sanitize() []string {
	var warns []string
	m := &c.MySQL

	// 地址：空回退默认
	if m.Host == "" {
		m.Host = defaultMySQLHost
		warns = append(warns, fmt.Sprintf("mysql.host 为空，回退默认值 %s", defaultMySQLHost))
	}
	// 端口：1-65535
	if m.Port <= 0 || m.Port > 65535 {
		warns = append(warns, fmt.Sprintf("mysql.port=%d 非法（应为 1-65535），回退默认值 %d", m.Port, defaultMySQLPort))
		m.Port = defaultMySQLPort
	}
	// 数据库名：必填，空则无法降级，交由上层报错退出
	if m.Database == "" {
		warns = append(warns, "mysql.database 为空，将在连接阶段失败退出")
	}
	// 连接池参数：非法回退默认
	if m.MaxOpenConns <= 0 {
		warns = append(warns, fmt.Sprintf("mysql.max_open_conns=%d 非法（应 >0），回退默认值 %d", m.MaxOpenConns, defaultMaxOpenConns))
		m.MaxOpenConns = defaultMaxOpenConns
	}
	if m.MaxIdleConns <= 0 {
		warns = append(warns, fmt.Sprintf("mysql.max_idle_conns=%d 非法（应 >0），回退默认值 %d", m.MaxIdleConns, defaultMaxIdleConns))
		m.MaxIdleConns = defaultMaxIdleConns
	}
	// 空闲连接数不能大于最大连接数（database/sql 会自动放大 MaxIdle 到 MaxOpen，这里显式修正并告警）
	if m.MaxIdleConns > m.MaxOpenConns {
		warns = append(warns, fmt.Sprintf("mysql.max_idle_conns(%d) > max_open_conns(%d)，已调整为相等", m.MaxIdleConns, m.MaxOpenConns))
		m.MaxIdleConns = m.MaxOpenConns
	}
	// duration 字符串解析（非法或 <=0 回退默认）
	m.Lifetime = parseDuration(m.ConnMaxLifetime, "mysql.conn_max_lifetime", defaultConnMaxLifetime, &warns)
	m.IdleTime = parseDuration(m.ConnMaxIdleTime, "mysql.conn_max_idle_time", defaultConnMaxIdleTime, &warns)
	return warns
}

// parseDuration 解析 Go duration 格式字符串，空值/非法/非正值回退默认值并记录告警
func parseDuration(s, field string, def time.Duration, warns *[]string) time.Duration {
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		*warns = append(*warns, fmt.Sprintf("%s=%q 非法（应为如 \"30m\" 的正 duration），回退默认值 %s", field, s, def))
		return def
	}
	return d
}
