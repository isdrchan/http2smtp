# http2smtp — HTTP邮件转发助手

对外提供 HTTP 接口接收邮件信息（**仅入库即返回**），由后台定时任务异步通过 SMTP 转发到预置收信邮箱；**发送失败自动重试（最大次数可配置）**；SMTP 同时兼容 **SSL（隐式 TLS）/ STARTTLS / 明文** 三种连接方式。面向长期稳定运行设计，逐项排除了死锁、panic 崩溃、goroutine/连接泄漏等风险。

## 特性一览

- **异步解耦**：`POST /api/send` 仅写库（status=0）即返回，HTTP 侧零阻塞
- **失败重试**：`max_retry_count` 可配置、支持在线调整；条件更新抢占，多实例部署不重复发送
- **SMTP 三模式**：`ssl`（465）/ `starttls`（587、25）/ `none`（25），复用统一 TLS 配置
- **JSON 容错**：客户端提交含未转义换行/制表/回车符的 JSON 也能正确解析
- **崩溃自愈**：进程被杀残留的"发送中"记录自动超时回收重投
- **优雅退出**：SIGINT/SIGTERM → 停扫描 → 等进行中发送收尾 → 停 HTTP → 关 DB
- **全链路超时**：HTTP Server 四项超时、DB 操作 ctx 超时、SMTP 会话 deadline，无任何可无限阻塞点

## 目录结构

```text
http2smtp/
├── cmd/server/main.go           # 主程序入口：启动装配、优雅退出与平滑重启
├── internal/
│   ├── config/config.go         # YAML 配置加载（仅 MySQL 信息，含范围校验与默认回退）
│   ├── db/db.go                 # MySQL 连接（指数退避重试）、自动建表、预置数据
│   ├── handler/handler.go       # POST /api/send、GET /healthz
│   ├── handler/admin.go         # 管理后台 API：配置/记录/日志流/平滑重启
│   ├── middleware/middleware.go # panic 恢复中间件
│   ├── model/model.go           # 数据模型与状态常量
│   ├── service/
│   │   ├── safe.go              # SafeGo 安全 goroutine 封装、Truncate 工具
│   │   ├── sanitize.go          # JSON 控制字符容错清洗（重点）
│   │   ├── configcache.go       # t_config 内存缓存（RWMutex + 热读取 + 校验回退）
│   │   ├── sender.go            # SMTP 三模式统一发送封装（重点）
│   │   ├── task.go              # 定时任务：抢占、重试、脏状态回收
│   │   ├── loghub.go            # 日志枢纽：内存环形缓冲 + SSE 订阅广播
│   │   └── restart.go           # 平滑重启信号 + 自拉起新进程
│   ├── version/version.go       # 版本号（运行日志体现，ldflags 可覆盖）
│   └── web/                     # go:embed 内嵌前端产物（dist/ 为 Vite 构建输出）
├── web/                         # 前端源码（Vite + React + TS + shadcn/ui）
├── config.example.yaml          # 配置模板（复制为 config.yaml 使用）
├── go.mod / go.sum
└── README.md
```

## 快速开始

### 1. 环境要求

- Go >= 1.22
- MySQL >= 5.7（需预先创建库）

```sql
-- 创建数据库（只需执行一次）
CREATE DATABASE http2smtp DEFAULT CHARSET utf8mb4;
```

### 2. 配置

```bash
# Linux / macOS
cp config.example.yaml config.yaml
# Windows (PowerShell)
copy config.example.yaml config.yaml
```

编辑 `config.yaml`，填入 MySQL 连接信息（字段说明见文件内注释）：

```yaml
mysql:
  host: "127.0.0.1"
  port: 3306
  username: "root"
  password: "your_password"
  database: "http2smtp"
  max_open_conns: 20
  max_idle_conns: 10
  conn_max_lifetime: "30m"
  conn_max_idle_time: "10m"
```

> `config.yaml` 含数据库密码，请勿提交到代码仓库。

### 3. 启动

```bash
go run ./cmd/server
# 或编译后运行
go build -o http2smtp ./cmd/server && ./http2smtp
```

启动日志（JSON 结构化）依次输出：配置加载 → MySQL 连接成功 → 建表就绪 → 配置缓存初始化 → 定时任务启动 → `HTTP 服务已启动 {"addr":":8080"}` → **各网卡 IP 的接口调用示例 curl**（初始化完成后自动枚举本机非回环 IPv4 地址生成，方便直接复制调用）。

表 `t_config`、`t_send_record` 不存在时**自动创建**，并写入预置配置数据（幂等，重复启动不覆盖已修改的值）。

### 4. 修改业务配置

启动后修改数据库中的 SMTP 等业务配置（默认值仅作示例，**必须改成真实值**）：

```sql
UPDATE t_config SET config_value='smtp.qq.com'            WHERE config_key='smtp_host';
UPDATE t_config SET config_value='465'                    WHERE config_key='smtp_port';
UPDATE t_config SET config_value='notify@qq.com'          WHERE config_key='smtp_username';
UPDATE t_config SET config_value='授权码或密码'            WHERE config_key='smtp_password';
UPDATE t_config SET config_value='ssl'                    WHERE config_key='smtp_encryption';
UPDATE t_config SET config_value='boss@example.com'       WHERE config_key='recipient_email';
```

业务配置**每轮任务自动热读取**（默认 5 秒），修改后无需重启（`http_listen_port` 除外）。

### 5. 验证

```bash
curl -X POST http://127.0.0.1:8080/api/send \
  -H "Content-Type: application/json" \
  -d '{"subject":"测试邮件","body":"Hello http2smtp","sender_name":"监控系统"}'
# 响应：{"code":0,"msg":"ok"}

curl http://127.0.0.1:8080/healthz
# 响应：{"status":"ok"}
```

## 数据库设计（DDL 与示例数据）

服务启动时自动执行以下 DDL（幂等），此处同时列出供 review：

```sql
-- 配置表：key/value 行式存储，便于扩展
CREATE TABLE IF NOT EXISTS t_config (
  id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '主键',
  config_key   VARCHAR(64)  NOT NULL COMMENT '配置键（唯一）',
  config_value VARCHAR(512) NOT NULL DEFAULT '' COMMENT '配置值',
  remark       VARCHAR(255) NOT NULL DEFAULT '' COMMENT '配置说明',
  created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '创建时间',
  updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT '更新时间',
  PRIMARY KEY (id),
  UNIQUE KEY uk_config_key (config_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='系统配置表（key/value 行式存储）';

-- 发送记录表：status+created_at 联合索引供定时任务扫描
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
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='邮件发送记录表';

-- 预置示例数据（INSERT IGNORE，已存在的 key 不会覆盖）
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
('smtp_timeout_seconds', '30', 'SMTP 连接+握手+认证+发送总超时（秒，>0）');
```

### t_config 配置项明细

| config_key | 默认值 | 说明 | 热读取 |
|---|---|---|---|
| smtp_host | smtp.example.com | SMTP 服务器地址 | 是 |
| smtp_port | 465 | SMTP 端口；未配置/非法时按加密方式回退（ssl→465、starttls→587、none→25） | 是 |
| smtp_username | user@example.com | 认证用户名（通常即发件人地址） | 是 |
| smtp_password | change_me | 认证密码 | 是 |
| smtp_encryption | ssl | 加密方式枚举 `ssl` / `starttls` / `none`，非法回退 ssl 并告警 | 是 |
| smtp_ssl_skip_verify | false | 跳过 TLS 证书校验（自签场景临时开启，开启时输出告警日志） | 是 |
| smtp_from_name | 邮件通知 | 默认发信人显示名 | 是 |
| recipient_email | notify@example.com | 预置收信邮箱（请求方不可指定，防投递滥用） | 是 |
| http_listen_port | 8080 | HTTP 监听端口（1-65535） | **否，需重启** |
| send_task_interval_seconds | 5 | 定时扫描与重试间隔（秒） | 是 |
| max_retry_count | 3 | 发送失败最大重试次数 | 是 |
| smtp_timeout_seconds | 30 | SMTP 会话总超时（秒） | 是 |

所有配置读取均做**类型与范围校验**（端口 1–65535、间隔 >0、重试次数 >=0、超时 >0、枚举合法），非法值回退默认并输出告警日志，绝不 panic。

## HTTP 接口

### POST /api/send

- 请求体（JSON）：`subject`（**允许为空**，≤998 字符，超长自动截断不报错）、`body`（可选，≤100 万字符）、`sender_name`（可选，≤128 字符）、`cmd`（可选，设备指令，如 `"now"`，响应中原样回显）
- 请求体大小上限 **2MB**
- 行为：校验通过后**仅入库（status=0、retry_count=0）立即返回**，发送异步进行
- **只要请求到达服务端，一律返回 HTTP 200**，业务结果看响应体 `code`：

| code | 含义 |
|---|---|
| 0 | 成功（已入库，等待异步发送） |
| 1 | 参数校验失败（JSON 非法/字段缺失/超长/方法不对） |
| 2 | 服务内部错误（入库失败等） |
| 3 | 服务端未配置收信邮箱（t_config.recipient_email 为空） |

- 响应体统一附加**设备对时字段**（所有响应分支均返回）：
  - `cmd`：回显请求中的指令；请求未携带时默认 `"now"`
  - `p1`：服务器当前时间，14 位字符串，格式 `yyyyMMddHHmmss`
  - `p3`：服务器时区偏移，取值 -12~14（如北京时间 `8`；半时区带小数，如印度 `5.5`）
- **纯对时请求**：`{"cmd":"now"}`（无 subject/body）不入库、不产生空邮件，仅返回时间参数，供设备校准时钟

### 时区一致性说明

日志时间、数据库时间、对时接口三者**统一跟随操作系统本地时区**：

- **日志**：slog 使用 `time.Now()`（本地时区）输出；
- **数据库**：连接时自动将 MySQL 会话时区设置为应用本地时区（DSN 参数 `time_zone='+08:00'`），
  `created_at` / `updated_at` / `sent_at` 由 MySQL 端 `NOW()` / `CURRENT_TIMESTAMP` 生成，均为本地时间，
  与 MySQL 服务器自身时区配置无关；
- **对时接口**：`p1`/`p3` 同样取自本地时区。

因此**只需保证运行环境时区正确**：Linux/容器中设置 `TZ=Asia/Shanghai`（Windows 本机默认即为本地时区）。
验证：提交一条请求后对比日志时间与 `SELECT created_at FROM t_send_record ORDER BY id DESC LIMIT 1`，两者应一致。

```bash
# 基本调用
# 响应示例：{"code":0,"msg":"ok","cmd":"now","p1":"20261109143025","p3":8}
curl -X POST http://127.0.0.1:8080/api/send \
  -H "Content-Type: application/json" \
  -d '{"subject":"订单通知","body":"订单 12345 已发货","sender_name":"商城系统"}'

# 设备对时：只取服务器时间与时区，不产生邮件
curl -X POST http://127.0.0.1:8080/api/send \
  -H "Content-Type: application/json" \
  -d '{"cmd":"now"}'
```

### JSON 容错示例（含未转义换行/制表符）

客户端 JSON 中含**未转义**的换行、制表符、回车符时，标准 `json.Unmarshal` 会直接失败。本服务在解析前先做字符串清洗（见 `internal/service/sanitize.go`），以下请求可正常处理：

```bash
# 注意：body 的值里包含真实的换行符与制表符（未转义为 \n / \t）
curl -X POST http://127.0.0.1:8080/api/send \
  -H "Content-Type: application/json" \
  -d "{
    \"subject\": \"磁盘告警\",
    \"body\": \"主机 web-01 磁盘使用率 95%
第二行：请及时清理日志
	本行以制表符开头\",
    \"sender_name\": \"监控系统\"
  }"
# 响应：{"code":0,"msg":"ok"}，邮件正文保留原始换行与缩进
```

清洗规则边界（详见 `SanitizeJSON` 函数注释）：

1. **不破坏合法转义序列**：`\n`、`\t`、`\"`、`\\`、`\uXXXX` 等原样保留——区分"文本两个字符 `\`+`n`"与"裸换行字节 0x0A"；
2. 仅处理**字符串字面量内部**的裸控制字符（0x00-0x1F），字符串外部的换行是 JSON 合法空白；
3. 非法转义（如 `\x`）改写为 `\\x`，使整体 JSON 合法且语义不变；
4. 多字节 UTF-8 原样透传。

### GET /healthz

健康检查，含 DB Ping（3 秒超时）。正常 `200 {"status":"ok"}`；数据库异常返回 `503 {"status":"down"}`。

## Web 管理后台

浏览器打开 `http://<host>:<port>/` 即进入内置管理台（前端产物经 `go:embed` 内嵌进单一二进制，**完全离线可用**，无任何 CDN/外部资源依赖；与发信接口共用同一端口，由路由规则区分 `/api/*` 与静态资源）。

### 功能模块

| 模块 | 路由 | 功能 |
|---|---|---|
| 配置管理 | `/config` | t_config 全量可视化编辑（枚举下拉/密码掩码）、格式校验、变更确认、保存后热配置即时生效；修改 `http_listen_port` 自动引导平滑重启；亦可随时手动平滑重启（页面轮询新进程就绪状态） |
| 发信记录 | `/records` | 分页列表（每页 10/20/50/100 可选、上一页/下一页/跳页）、状态筛选、关键词搜索、单条删除与批量删除、全文详情查看 |
| 发信测试 | `/test` | 可视化表单触发 `/api/send`，展示响应（code/耗时/入库 ID）与按记录 ID 过滤的实时调试日志 |
| 实时日志 | `/logs` | SSE 流式实时日志（断线自动重连续传）、自动滚动、暂停/继续、级别筛选、关键词搜索、导出 .log 文件 |

界面基于 React + shadcn/ui（Radix + Tailwind）构建，响应式适配桌面/移动端。

### 管理接口（/api/admin/*，响应约定与 /api/send 一致）

| 方法与路径 | 说明 |
|---|---|
| `GET /api/admin/meta` | 服务元信息（版本号、监听端口） |
| `GET /api/admin/config` | 配置项列表 |
| `PUT /api/admin/config` | 批量保存配置（逐项校验 → 事务写入 → 立即刷新缓存） |
| `POST /api/admin/restart` | 平滑重启（响应先送达，再优雅退出并拉起新进程） |
| `GET /api/admin/records` | 发信记录分页查询（page/page_size/status/keyword），响应含全量统计指标 stats（total_all/today/month） |
| `GET /api/admin/records/detail?id=` | 记录详情（完整正文） |
| `DELETE /api/admin/records` | 批量删除（请求体 `{"ids":[...]}`） |
| `GET /api/admin/logs/stream` | 实时日志 SSE 流（`Last-Event-ID` 续传） |

> 注意：管理接口暂未内置鉴权，请勿暴露到公网；`/api/send` 与 `/healthz` 保持不变，设备侧无需任何改动。

### 平滑重启机制

`POST /api/admin/restart` → 响应送达客户端 → 优雅退出（停任务扫描 → 等进行中发送自然完成 → 停 HTTP → 关 DB，**端口完全释放**）→ 以当前可执行文件拉起新进程（继承工作目录与终端输出）。新旧进程不同时监听端口，无抢占竞争；进行中的邮件状态完整回写，不丢信、不重复发送。

### 前端构建（改动 web/ 源码后）

```bash
cd web
npm install        # 需 Node >= 16
npm run build      # 产物输出到 internal/web/dist（随 go build 内嵌进二进制）
```

`internal/web/dist` 已提交构建产物，直接 `go build` 即含管理台；二次开发前端时按上述命令重新构建即可。



## 重试策略与验证

### 策略说明

- 失败后 `retry_count + 1` 并回写 `error_msg`（带阶段前缀，如 `[dial-tls]`、`[auth]`）；
- `retry_count < max_retry_count` → 状态回置 `0`，等待下一轮；`retry_count >= max_retry_count` → 状态置 `3`（终态）；
- **语义**：`max_retry_count=3` 表示该邮件**最多尝试发送 3 次**（首次 + 2 次重试），终态时 `retry_count=3`；如需"首次 + N 次重试"，将配置设为 `N+1`；
- **重试间隔**：沿用定时任务周期 `send_task_interval_seconds`（默认 5 秒，可调），不做指数退避——简单可靠，且间隔本身支持热读取；
- 成功 → 状态 `2`，回写 `sent_at`。

### 验证方法

```bash
# 1. 把 SMTP 主机指向一个不可达地址，制造必然失败
mysql> UPDATE t_config SET config_value='127.0.0.1' WHERE config_key='smtp_host';
mysql> UPDATE t_config SET config_value='25'   WHERE config_key='smtp_port';
mysql> UPDATE t_config SET config_value='none' WHERE config_key='smtp_encryption';

# 2. 提交一封邮件
curl -X POST http://127.0.0.1:8080/api/send \
  -H "Content-Type: application/json" \
  -d '{"subject":"重试验证","body":"test"}'

# 3. 观察日志：每轮输出 "发送失败，等待下一轮重试"，retry_count 递增；
#    达到上限后输出 "发送失败且已达最大重试次数，置为终态"

# 4. 数据库核对状态流转与错误信息
mysql> SELECT id, status, retry_count, LEFT(error_msg, 120) AS err, updated_at
       FROM t_send_record ORDER BY id DESC LIMIT 5;
```

在线调整重试次数立即生效（无需重启）：

```sql
UPDATE t_config SET config_value='5' WHERE config_key='max_retry_count';
-- 日志将出现：配置项已变更 {"key":"max_retry_count","value":"5"}
```

## SMTP 三种加密模式与验证

### 模式与端口约定

| smtp_encryption | 连接方式 | 常用端口 | 建议组合 |
|---|---|---|---|
| `ssl`（默认） | `tls.DialWithDialer` 先建立 TLS 连接，再 `smtp.NewClient` | 465 | 465 + ssl（QQ/163 企业邮箱等） |
| `starttls` | 明文 TCP 连接后 `client.StartTLS` 升级 | 587 或 25 | 587 + starttls（Gmail 等） |
| `none` | 直接明文 TCP 连接 | 25 | 25 + none（内网 relay 免认证场景） |

端口与模式**独立配置、以配置为准**；`smtp_port` 未配置或非法时按模式回退默认端口（465/587/25）；`smtp_encryption` 非法时**回退 `ssl` 并输出告警日志**，不会 panic。

三种模式复用同一份 `*tls.Config`（`ServerName=smtp_host`、`MinVersion=TLS12`、`InsecureSkipVerify` 读配置），避免逻辑分叉。

### 验证方法（三选一）

```sql
-- 方式一：465 + ssl（隐式 TLS）
UPDATE t_config SET config_value='ssl'      WHERE config_key='smtp_encryption';
UPDATE t_config SET config_value='465'      WHERE config_key='smtp_port';

-- 方式二：587 + starttls（显式 TLS）
UPDATE t_config SET config_value='starttls' WHERE config_key='smtp_encryption';
UPDATE t_config SET config_value='587'      WHERE config_key='smtp_port';

-- 方式三：25 + none（明文）
UPDATE t_config SET config_value='none'     WHERE config_key='smtp_encryption';
UPDATE t_config SET config_value='25'       WHERE config_key='smtp_port';
```

修改后等待下一轮任务（默认 5 秒）生效，随后提交邮件并观察日志：

```json
{"level":"INFO","msg":"开始发送邮件","id":1,"recipient":"boss@example.com","encryption":"ssl","smtp_addr":"smtp.qq.com:465","attempt":1}
{"level":"INFO","msg":"发送成功","id":1,"cost_ms":823}
```

> 认证说明：`ssl`/`starttls` 模式使用 `PLAIN` 认证（连接已加密，安全）；`none` 明文模式下 `PLAIN` 认证会被标准库主动拒绝（防凭据明文暴露），仅尝试 `CRAM-MD5`，若服务器不支持则返回明确错误并提示改用加密模式。内网免认证 relay 请将 `smtp_username`/`smtp_password` 置空。

### 自签证书场景（临时开启跳过校验）

```sql
-- 临时开启（日志会输出醒目告警）
UPDATE t_config SET config_value='true' WHERE config_key='smtp_ssl_skip_verify';
-- 验证完成后务必改回
UPDATE t_config SET config_value='false' WHERE config_key='smtp_ssl_skip_verify';
```

## 长期稳定运行设计（逐条说明）

### 1. panic 防护与崩溃隔离

- HTTP handler 外层 `Recover` 中间件：单请求 panic 记日志 + 堆栈，进程不退出；
- 定时任务整轮 `defer recover`、**每条记录发送**独立 `defer recover`：单条异常不扩散；
- 全工程统一 `SafeGo(logger, name, wg, fn)` 启动后台 goroutine（`internal/service/safe.go`），**禁止裸起 goroutine**。

### 2. 死锁与并发安全

- 配置缓存 `sync.RWMutex` 保护，**读锁内仅查 map（无 IO），写锁内仅替换 map 引用**，最小持锁；
- 全工程不存在多锁嵌套，无锁顺序问题；
- 退出等待用 `select + time.After` 超时兜底，channel 操作无无限阻塞；
- 定时任务 `atomic.Bool` 防重入 + 单 goroutine 串行消费，**无按请求数扩张的无界 goroutine**。

### 3. 资源与泄漏防护

- `rows` 全部 `defer Close`；SMTP 连接（含 TLS）`defer conn.Close()` 覆盖成功/失败/panic 路径；
- DB 连接池四参数齐配（MaxOpen/MaxIdle/ConnMaxLifetime/ConnMaxIdleTime），DSN 层附拨号与读写超时；
- HTTP 请求体 `http.MaxBytesReader` 限 2MB；Server 设置 `ReadTimeout`/`WriteTimeout`/`IdleTimeout`/`ReadHeaderTimeout`；
- 所有 DB 操作走 `context.WithTimeout`；SMTP 会话用 `conn.SetDeadline` 覆盖**连接+握手+认证+发送**全程，发送结束、Close 前清理 deadline。

### 4. 优雅退出与信号处理

`SIGINT`/`SIGTERM` → 停止定时扫描（`ctx` cancel，Ticker `defer Stop`）→ 等待进行中发送收尾（WaitGroup + 30 秒超时兜底）→ `server.Shutdown`（15 秒超时）→ 关闭 DB → 退出。进行中的发送使用独立 ctx 不受退出信号中断，**不产生半状态脏数据**；万一等待超时强退，残留 `status=1` 由脏状态回收机制在下次启动时兜底。

### 5. 启动与容错

- DB 连接失败**指数退避重试 6 次**（1s/2s/4s/8s/16s/32s），仍失败明确报错退出；
- YAML 配置项与 t_config 业务配置**全部做类型/范围/枚举校验**，非法回退默认值并告警（端口、间隔、重试次数、加密方式、超时等）；
- 配置缓存每轮任务全量刷新，DB 异常时沿用旧缓存降级运行。

### 6. 日志与可观测

结构化 JSON 日志覆盖：启动、建表、收请求入库、抢占、SMTP 建连（含加密模式与地址）、发送结果（含耗时）、重试、终态、panic 堆栈、配置变更 diff（密码脱敏为 `***`）。`GET /healthz` 含 DB Ping（3 秒超时）。

### 7. 代码规范

关键逻辑全注释；错误全部处理（错误信息带记录 ID 与阶段前缀，便于按单号排障）；无全局可变状态裸访问；时间统一 `time.Now()`（并发安全）。

## 稳定性验证方法

### 1. 压力请求

```bash
# Linux/macOS：100 个并发请求
for i in $(seq 1 100); do
  curl -s -X POST http://127.0.0.1:8080/api/send \
    -H "Content-Type: application/json" \
    -d "{\"subject\":\"压测-$i\",\"body\":\"load test $i\"}" &
done; wait
```

```powershell
# Windows PowerShell：100 个并发请求
1..100 | ForEach-Object -Parallel {
  Invoke-RestMethod -Method Post -Uri http://127.0.0.1:8080/api/send `
    -ContentType 'application/json' `
    -Body ('{"subject":"压测-' + $_ + '","body":"load test"}') | Out-Null
} -ThrottleLimit 100
```

预期：全部返回 `code:0`；服务内存稳定（无 per-request goroutine 堆积，goroutine 数恒定为个位数）；记录按批次（每轮 50 条）逐步从 `0` 转为 `2`。吞吐不足时调小 `send_task_interval_seconds` 或多实例部署。

### 2. 发送中杀进程，验证脏状态回收

```bash
# 1. 调大超时便于观察（可选）
mysql> UPDATE t_config SET config_value='30' WHERE config_key='smtp_timeout_seconds';
# 2. 提交邮件，在日志出现"开始发送邮件"后立即强杀进程（模拟崩溃）
kill -9 <pid>        # Linux
taskkill /F /PID <pid>   # Windows
# 3. 此时该记录停留在 status=1
mysql> SELECT id,status FROM t_send_record ORDER BY id DESC LIMIT 1;
# 4. 重启服务，等待超过阈值（2×SMTP 超时，下限 60 秒）后：
#    日志输出 "已回收发送中超时记录（重置为待发送）"，记录被重新投递，不会永久卡死
```

### 3. 并发抢占防重（多实例）

将 `http_listen_port` 改为 8081 后复制一份配置启动第二个实例（同一数据库），随后提交大量邮件。两实例同时扫描同一批记录，靠 `UPDATE ... WHERE id=? AND status=0` 条件抢占：

- 抢占失败的实例日志输出 `"抢占记录失败（已被其他实例/轮次处理，跳过）"`；
- 每条记录最终**只被发送一次**（可在收件箱与 `t_send_record.sent_at` 核对）。

## 日志关键字速查（排障）

| 场景 | 日志 msg |
|---|---|
| 请求入库 | `收到发送请求并已入库，等待异步发送` |
| 开始发送 | `开始发送邮件`（含 encryption/smtp_addr/attempt） |
| 发送成功 | `发送成功`（含 cost_ms） |
| 失败重试 | `发送失败，等待下一轮重试`（含 retry_count/error） |
| 达到终态 | `发送失败且已达最大重试次数，置为终态` |
| 脏状态回收 | `已回收发送中超时记录（重置为待发送）` |
| 抢占冲突 | `抢占记录失败（已被其他实例/轮次处理，跳过）` |
| 配置变更 | `配置项已变更`（密码显示 ***） |
| panic 隔离 | `panic 已恢复`（含堆栈） |

## 更新日志

### v0.5（2026-12-02）

- 修复：发信记录主题列悬浮窗移入时随机消失的问题——浮层与主题之间的间隙由外边距改为浮层容器内边距桥接，"主题 → 间隙 → 浮层"全程处于同一鼠标作用域，仅完全移出后才关闭
- 优化：发信记录列表列宽自适应——主题列占满表格剩余宽度（超长单行截断省略号），其余列按内容最大长度自适应、不折行
- 修复：点击主题列悬浮窗内容时事件冒泡透传到主题列点击逻辑的问题——浮层点击事件 stopPropagation 阻断，点击浮层不再误触详情弹窗
- 修复：状态列徽标文字被挤压折行（单字换行）的问题——状态列表头/单元格及 Badge 组件增加 whitespace-nowrap，宽度自适应文字内容
- 优化：统计模块移除括号说明文字，改为单卡四列（移动端两列）单行布局，label 左对齐、数值右对齐基线整齐
- 版本号升级至 0.5

### v0.4（2026-12-01）

- 发信记录页新增统计指标模块：匹配记录（当前搜索条件）/ 全部记录 / 今日新增 / 本月新增，四项指标随搜索条件切换自动联动更新
- 发信记录页搜索栏新增"刷新"按钮：保留当前全部筛选条件，重新拉取最新列表与统计指标
- 发信记录页搜索框新增"清空"按钮：一键清空输入框与已应用的搜索条件并回到第一页（输入框有内容时显示）
- 记录查询接口（GET /api/admin/records）响应新增 stats 统计字段（全量总数/今日新增/本月新增，按 created_at 本地时区统计）
- 左侧导航"发信记录"调整至首位（与默认首页路由一致）
- 版本号升级至 0.4

### v0.3（2026-12-01）

- 前端：左侧导航栏固定定位（sticky），主内容区滚动时保持可视位置不偏移
- 前端：默认首页路由调整为"发信记录"页，打开管理台直达列表
- 前端：发信记录主题列新增悬浮浮层，完整展示该条记录邮件正文（懒加载详情 + 客户端缓存，移出立即消失，不遮挡操作区）
- 前端：主题文本点击可直接打开记录详情弹窗（原有"详情"按钮保留）
- 后端：启动日志新增"前端管理页面访问地址"提示，各网卡 IP 均输出完整 URL
- 版本号升级至 0.3

### v0.2（2026-12-01）

- 新增 Web 管理后台（React + shadcn/ui + Tailwind，`go:embed` 内嵌进单一二进制，完全离线无 CDN 依赖，与发信服务共用端口、按路由区分静态资源与 API）
- 配置管理模块：t_config 可视化编辑（枚举下拉/密码掩码）、前后端双重校验、变更确认、事务保存 + 缓存热刷新；修改监听端口自动引导平滑重启，页面轮询新进程就绪状态
- 发信记录模块：分页查询（每页 10/20/50/100、上一页/下一页/跳页）、状态筛选、关键词搜索、单条与批量删除、全文详情查看
- 发信测试模块：可视化表单触发发信、响应结果展示（code/耗时/入库 ID）、按记录 ID 过滤的实时调试日志
- 实时日志模块：slog 风扇输出至内存 LogHub（环形缓冲 2000 条），SSE 流式推送（断线按 Last-Event-ID 续传去重）、自动滚动、暂停/继续、级别筛选、关键词搜索、导出 .log 文件
- 管理接口 `/api/admin/*`（meta / config / restart / records / logs/stream）；`/api/send` 响应新增入库 `id` 字段（设备侧可忽略）
- 平滑重启机制：响应送达后优雅退出（进行中发送自然收尾、端口完全释放）再拉起新进程，无端口抢占竞争
- 工程配套：`.gitignore` 增加 `config.yaml` 与 `web/node_modules`；README 增补管理后台章节

### v0.1（2026-11-30）

- 初始版本：HTTP 收口仅入库即返回，定时任务异步经 SMTP 转发到预置邮箱；ssl（隐式 TLS）/ starttls / none 三种加密模式；发送失败自动重试（次数可配置、在线调整）；条件更新抢占防多实例重发；JSON 控制字符容错清洗；发送中脏状态超时回收；优雅退出；panic 全链路隔离（中间件 / SafeGo / 单条 recover）
- 新增 `.gitignore`（排除点号开头目录与 Go 编译产物）
- 引入版本号机制（启动/初始化/退出日志体现，构建时 `-ldflags` 可覆盖）
