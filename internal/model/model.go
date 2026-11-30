// Package model 定义数据模型与状态常量，供各层共用
package model

import (
	"database/sql"
	"time"
)

// 发送记录状态常量（对应 t_send_record.status 列）
const (
	StatusPending = 0 // 待发送：已入库，等待定时任务扫描
	StatusSending = 1 // 发送中：已被某个 worker 抢占，正在发送
	StatusSuccess = 2 // 发送成功（终态）
	StatusFailed  = 3 // 发送失败（终态）：达到最大重试次数后不再重试
)

// SendRecord 对应表 t_send_record 的一行记录
type SendRecord struct {
	ID             int64        // 主键
	Subject        string       // 邮件主题
	Body           string       // 邮件正文
	SenderName     string       // 发件人显示名（请求方携带，可为空）
	RecipientEmail string       // 收信邮箱（入库时从配置读取固化）
	Status         int          // 状态：见 Status* 常量
	RetryCount     int          // 已重试次数（发送失败一次 +1）
	ErrorMsg       string       // 最近一次失败的错误信息（含阶段前缀，便于排障）
	CreatedAt      time.Time    // 创建时间
	UpdatedAt      time.Time    // 更新时间（抢占/回写状态时刷新，兼作发送中超时判断依据）
	SentAt         sql.NullTime // 发送成功时间
}
