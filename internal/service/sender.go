package service

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"time"
)

// SendMail 模式无关的统一 SMTP 发送封装。
//
// 按 cfg.Encryption 选择建连方式，三种模式复用同一份 *tls.Config，避免逻辑分叉：
//   - ssl      （隐式 TLS，常用 465）  ：tls.DialWithDialer 先建立加密连接，再进入 SMTP 会话；
//   - starttls （显式 TLS，常用 587/25）：明文 TCP 连接后由 client.StartTLS 升级为加密会话；
//   - none     （明文，常用 25）        ：直接明文 TCP 连接。
//
// 稳定性保障：
//   - TCP 拨号超时：net.Dialer{Timeout}；
//   - TLS 握手超时：tls.DialWithDialer 的 Timeout 覆盖（隐式）；StartTLS 由会话 deadline 覆盖；
//   - 会话总超时：conn.SetDeadline 覆盖 连接+握手+认证+发送 全过程，杜绝永久挂起；
//   - 连接必关：defer conn.Close() 覆盖成功与失败路径，杜绝连接泄漏。
//
// 返回错误统一携带阶段前缀（[config]/[dial]/[dial-tls]/[deadline]/[smtp-client]/[starttls]/[auth]/[mail-from]/[rcpt-to]/[data]/[quit]），
// 便于日志排障。
func SendMail(cfg *SMTPConfig, subject, body, senderName string) error {
	// 前置配置检查：给出发明确指向，而不是让底层报难以理解的错误
	if cfg.Host == "" {
		return fmt.Errorf("[config] SMTP 主机未配置（t_config.smtp_host 为空）")
	}
	if cfg.Recipient == "" {
		return fmt.Errorf("[config] 收信邮箱未配置（t_config.recipient_email 为空）")
	}

	// 统一 TLS 配置：ssl 与 starttls 两种模式复用同一份，ServerName 必须填主机名，
	// 否则证书域名校验必然失败；最低版本 TLS 1.2。
	tlsCfg := &tls.Config{
		ServerName:         cfg.Host,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: cfg.SkipVerify, // 仅内网自签证书场景开启（开启时配置缓存会输出告警）
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	deadline := time.Now().Add(cfg.Timeout) // 本次会话的统一截止时间

	var conn net.Conn
	var err error
	switch cfg.Encryption {
	case "ssl":
		// 隐式 TLS：先完成 TCP 连接 + TLS 握手（均受 Dialer.Timeout 约束），再进入 SMTP 会话
		dialer := &net.Dialer{Timeout: cfg.Timeout}
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
		if err != nil {
			return fmt.Errorf("[dial-tls] 建立 TLS 连接 %s 失败（模式 ssl）: %w", addr, err)
		}
	case "starttls", "none":
		// 显式 TLS / 明文：先建立明文 TCP 连接；starttls 模式稍后经 StartTLS 升级
		dialer := &net.Dialer{Timeout: cfg.Timeout}
		conn, err = dialer.Dial("tcp", addr)
		if err != nil {
			return fmt.Errorf("[dial] 建立 TCP 连接 %s 失败（模式 %s）: %w", addr, cfg.Encryption, err)
		}
	default:
		// 理论不可达：SMTPConfig() 已做枚举校验，防御式兜底
		return fmt.Errorf("[config] 未知的 SMTP 加密方式 %q", cfg.Encryption)
	}
	// 三种模式统一兜底关闭：成功/失败/panic 路径均会执行，杜绝连接泄漏
	defer conn.Close()

	// 会话总超时：覆盖 NewClient（读 banner+EHLO）、StartTLS 握手、认证、发送全过程。
	// smtp.Client 无 context 支持，SetDeadline 是唯一可靠的防阻塞手段。
	if err := conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("[deadline] 设置会话超时失败: %w", err)
	}

	client, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		return fmt.Errorf("[smtp-client] 建立 SMTP 会话失败（主机 %s）: %w", cfg.Host, err)
	}

	if cfg.Encryption == "starttls" {
		// 显式 TLS：明文连接上升级为加密会话（握手耗时受会话 deadline 约束）
		if err := client.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("[starttls] 升级 TLS 失败（主机 %s）: %w", cfg.Host, err)
		}
	}

	// 认证：仅在配置了用户名或密码时执行
	if cfg.Username != "" || cfg.Password != "" {
		var auth smtp.Auth
		if cfg.Encryption == "none" {
			// 明文连接上 smtp.PlainAuth 会主动拒绝（防止凭据明文暴露），
			// 仅尝试 CRAM-MD5 挑战应答式认证；服务器不支持则返回明确错误提示
			auth = smtp.CRAMMD5Auth(cfg.Username, cfg.Password)
		} else {
			// ssl / starttls 连接已加密，可安全使用 PLAIN 认证
			auth = smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)
		}
		if err := client.Auth(auth); err != nil {
			if cfg.Encryption == "none" {
				return fmt.Errorf("[auth] 明文模式认证失败（用户 %s）：明文连接不允许 PLAIN 认证，且服务器不支持 CRAM-MD5；如需账号认证请改用 ssl 或 starttls 模式: %w", cfg.Username, err)
			}
			return fmt.Errorf("[auth] 认证失败（用户 %s，模式 %s）: %w", cfg.Username, cfg.Encryption, err)
		}
	}

	// 发件人地址：绝大多数 SMTP 服务器要求 MAIL FROM 与认证账号一致
	from := cfg.Username
	// 显示名优先级：请求携带的 sender_name > 配置的默认 smtp_from_name
	fromName := senderName
	if fromName == "" {
		fromName = cfg.FromName
	}

	if err := client.Mail(from); err != nil {
		return fmt.Errorf("[mail-from] MAIL FROM 失败（地址 %s）: %w", from, err)
	}
	if err := client.Rcpt(cfg.Recipient); err != nil {
		return fmt.Errorf("[rcpt-to] RCPT TO 失败（收件人 %s）: %w", cfg.Recipient, err)
	}

	// DATA 阶段：写入 MIME 内容后必须 Close 以发送结束符
	writer, err := client.Data()
	if err != nil {
		return fmt.Errorf("[data] DATA 命令失败: %w", err)
	}
	msg := buildMIME(from, fromName, cfg.Recipient, subject, body)
	if _, err := writer.Write(msg); err != nil {
		// 写入失败也要关闭 writer 释放资源，避免连接悬挂
		if cerr := writer.Close(); cerr != nil {
			return fmt.Errorf("[data] 写入失败: %v（关闭 DATA 失败: %v）", err, cerr)
		}
		return fmt.Errorf("[data] 写入邮件内容失败: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("[data] 结束 DATA 阶段失败: %w", err)
	}

	// QUIT：礼貌结束会话（让服务器正常处理已接收的邮件）
	if err := client.Quit(); err != nil {
		return fmt.Errorf("[quit] QUIT 命令失败（邮件可能已发出）: %w", err)
	}

	// 发送结束、连接 Close 前清理 deadline（保持连接干净状态；
	// 清理失败可安全忽略：连接即将关闭，无实际影响）
	_ = conn.SetDeadline(time.Time{})
	return nil
}

// buildMIME 构造符合 RFC 5322 的邮件内容：
// 主题与显示名按 RFC 2047 编码（支持中文），正文 base64 传输编码且每行不超过 76 字符。
func buildMIME(from, fromName, to, subject, body string) []byte {
	var sb bytes.Buffer
	writeHeader := func(key, value string) {
		if value != "" {
			sb.WriteString(key)
			sb.WriteString(": ")
			sb.WriteString(value)
			sb.WriteString("\r\n")
		}
	}
	writeHeader("From", formatAddress(from, fromName))
	writeHeader("To", to)
	writeHeader("Subject", mime.QEncoding.Encode("UTF-8", subject)) // 中文主题编码
	writeHeader("Date", time.Now().Format(time.RFC1123Z))           // 时间并发安全（time.Now 可多 goroutine 调用）
	writeHeader("MIME-Version", "1.0")
	writeHeader("Content-Type", `text/plain; charset="UTF-8"`)
	writeHeader("Content-Transfer-Encoding", "base64")
	sb.WriteString("\r\n") // 头部与正文分隔空行

	// 正文 base64 编码后按 76 字符折行（MIME 规范建议，兼容老网关）
	encoded := base64.StdEncoding.EncodeToString([]byte(body))
	for len(encoded) > 0 {
		n := len(encoded)
		if n > 76 {
			n = 76
		}
		sb.WriteString(encoded[:n])
		sb.WriteString("\r\n")
		encoded = encoded[n:]
	}
	return sb.Bytes()
}

// formatAddress 组装 "显示名 <地址>" 格式；显示名按 RFC 2047 编码
func formatAddress(addr, name string) string {
	if name == "" {
		return addr
	}
	return mime.QEncoding.Encode("UTF-8", name) + " <" + addr + ">"
}
