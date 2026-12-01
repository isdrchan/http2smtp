// http2smtp 主程序：HTTP → MySQL 队列 → SMTP 异步邮件转发服务。
//
// 启动流程：加载 YAML 配置 → 连接 MySQL（指数退避）→ 自动建表/预置数据
// → 初始化配置缓存 → 启动 HTTP 服务与定时发送任务 → 监听退出信号优雅退出。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"http2smtp/internal/config"
	"http2smtp/internal/db"
	"http2smtp/internal/handler"
	"http2smtp/internal/middleware"
	"http2smtp/internal/service"
	"http2smtp/internal/version"
	"http2smtp/internal/web"
)

// 优雅退出参数
const (
	taskDrainTimeout = 30 * time.Second // 等待进行中发送收尾的最长时间
	httpShutdownWait = 15 * time.Second // HTTP Shutdown 的最长时间
	srvErrBuffer     = 1
)

func main() {
	// 结构化 JSON 日志：长期运行便于采集与检索。
	// FanoutHandler 同时把日志推送到内存 LogHub（管理后台"实时日志"页经 SSE 消费），
	// 控制台 JSON 输出完全不变。
	logHub := service.NewLogHub()
	logger := slog.New(service.NewFanoutHandler(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}), logHub))
	slog.SetDefault(logger)

	// 进程启动即打印版本号，便于在日志中定位发布批次
	logger.Info("服务启动", "version", version.Version)

	// ---- 1. 加载 YAML 配置（仅 MySQL 连接信息，业务配置在 t_config 表）----
	const configPath = "config.yaml"
	cfg, warnings, err := config.Load(configPath)
	if err != nil {
		logger.Error("加载配置失败，进程退出", "path", configPath, "error", err.Error())
		os.Exit(1)
	}
	for _, w := range warnings {
		logger.Warn("配置项告警（已回退默认值）", "detail", w)
	}
	logger.Info("配置文件加载完成",
		"path", configPath,
		"mysql_host", cfg.MySQL.Host, "mysql_port", cfg.MySQL.Port,
		"mysql_database", cfg.MySQL.Database,
		"max_open_conns", cfg.MySQL.MaxOpenConns, "max_idle_conns", cfg.MySQL.MaxIdleConns,
		"conn_max_lifetime", cfg.MySQL.Lifetime.String(), "conn_max_idle_time", cfg.MySQL.IdleTime.String())

	// ---- 2. 连接 MySQL（有限次数指数退避重试，仍失败明确退出）----
	dbh, err := db.Connect(&cfg.MySQL, logger)
	if err != nil {
		logger.Error("MySQL 连接失败，进程退出", "error", err.Error())
		os.Exit(1)
	}
	defer func() {
		if err := dbh.Close(); err != nil {
			logger.Warn("关闭数据库连接池出错", "error", err.Error())
		}
	}()

	// ---- 3. 自动建表 + 写入预置配置数据（幂等，可重复启动）----
	if err := db.InitSchema(dbh, logger); err != nil {
		logger.Error("初始化数据库表结构失败，进程退出", "error", err.Error())
		os.Exit(1)
	}

	// ---- 4. 初始化业务配置缓存（从 t_config 加载）----
	cache := service.NewConfigCache(logger)
	if err := cache.Refresh(context.Background(), dbh); err != nil {
		logger.Error("初始化配置缓存失败，进程退出", "error", err.Error())
		os.Exit(1)
	}

	// ---- 5. HTTP 服务（监听端口读配置表，启动时读取一次；修改需重启生效）----
	listenPort := cache.ListenPort()
	h := handler.New(dbh, cache, logger)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/send", h.Send)
	mux.HandleFunc("/healthz", h.Healthz)

	// ---- 管理后台 API（响应约定与 /api/send 一致：HTTP 200 + 业务 code）----
	// 平滑重启信号：管理接口触发 → 主流程监听 → 优雅退出后拉起新进程替换自身
	restart := service.NewRestartSignal()
	adm := handler.NewAdmin(dbh, cache, logger, logHub, restart)
	mux.HandleFunc("GET /api/admin/meta", adm.Meta)              // 服务元信息（版本/端口）
	mux.HandleFunc("GET /api/admin/config", adm.GetConfig)       // 配置项列表
	mux.HandleFunc("PUT /api/admin/config", adm.PutConfig)       // 保存配置（校验+事务+热刷新）
	mux.HandleFunc("POST /api/admin/restart", adm.Restart)       // 平滑重启
	mux.HandleFunc("GET /api/admin/records", adm.Records)        // 发信记录分页查询
	mux.HandleFunc("GET /api/admin/records/detail", adm.RecordDetail) // 记录详情（全文）
	mux.HandleFunc("DELETE /api/admin/records", adm.DeleteRecords)    // 记录删除（单个/批量）
	mux.HandleFunc("GET /api/admin/logs/stream", adm.LogStream)  // 实时日志 SSE 流
	// 未注册的 /api/* 路径返回 JSON 404（避免落入前端 SPA 回退返回 HTML）
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":404,"msg":"api not found"}` + "\n"))
	})

	// ---- 前端静态资源（go:embed 内嵌 Vite 构建产物，SPA 未命中路径回退 index.html）----
	mux.Handle("/", web.Handler())

	srv := &http.Server{
		Addr:    fmt.Sprintf(":%d", listenPort),
		Handler: middleware.Recover(logger)(mux), // panic 恢复中间件：单请求异常不影响进程
		// 全套超时：防慢客户端拖垮服务
		ReadTimeout:       10 * time.Second, // 读取请求（含 body）超时
		WriteTimeout:      15 * time.Second, // 写响应超时
		IdleTimeout:       60 * time.Second, // keep-alive 空闲连接超时
		ReadHeaderTimeout: 5 * time.Second,  // 读取请求头超时（slowloris 攻击防护）
	}

	// ---- 6. 定时发送任务（SafeGo 统一封装，panic 隔离；ctx 控制退出）----
	taskCtx, taskCancel := context.WithCancel(context.Background())
	var taskWg sync.WaitGroup
	task := service.NewSendTask(dbh, cache, logger)
	service.SafeGo(logger, "send-task", &taskWg, func() { task.Run(taskCtx) })

	// ---- 7. HTTP 服务启动（独立 goroutine，致命错误经 channel 回传主流程）----
	srvErr := make(chan error, srvErrBuffer)
	service.SafeGo(logger, "http-server", nil, func() {
		logger.Info("HTTP 服务已启动", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
	})

	// ---- 初始化完成：枚举网卡 IPv4，输出各地址的接口调用示例与前端管理页面地址 ----
	ips := localIPv4s()
	if len(ips) == 0 {
		ips = []string{"127.0.0.1"} // 枚举失败兜底：至少给出回环地址示例
	}
	for _, ip := range ips {
		logger.Info("服务初始化完成，接口调用示例",
			"version", version.Version,
			"curl", fmt.Sprintf(`curl -X POST http://%s:%d/api/send -H "Content-Type: application/json" -d '{"subject":"测试邮件","body":"Hello http2smtp","sender_name":"demo"}'`, ip, listenPort))
		// 前端管理页面访问地址：与发信接口共用同一端口，浏览器直接打开即可
		logger.Info("前端管理页面访问地址",
			"url", fmt.Sprintf("http://%s:%d/", ip, listenPort))
	}

	// ---- 8. 监听退出信号 / HTTP 服务致命错误 / 平滑重启请求 ----
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	// 优雅退出统一收尾（三条退出路径复用）：
	// 停任务扫描 → 等进行中发送收尾（带超时）→ 停 HTTP → 关 DB
	gracefulShutdown := func() {
		// 8.1 停止定时任务（Ticker 停止；进行中的单条发送不受中断，自然完成后回写状态）
		taskCancel()
		// 8.2 等待任务收尾（绝不无限阻塞；超时则由脏状态回收机制在下次启动时兜底）
		waitTaskDone(logger, &taskWg, taskDrainTimeout)
		// 8.3 停止 HTTP 服务（处理完已接收连接后退出，带超时）
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), httpShutdownWait)
		defer cancelShutdown()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("HTTP 服务关闭超时或出错", "error", err.Error())
		}
		// 8.4 关闭数据库连接池（defer 兜底会再 Close 一次，重复 Close 无害）
		if err := dbh.Close(); err != nil {
			logger.Warn("关闭数据库连接池出错", "error", err.Error())
		}
	}

	select {
	case err := <-srvErr:
		// HTTP 服务异常（如端口被占用）：停止后台任务并退出。
		// 注意 os.Exit 不执行 defer，需显式完成全部收尾
		logger.Error("HTTP 服务异常退出", "error", err.Error())
		gracefulShutdown()
		os.Exit(1)
	case s := <-sigCh:
		logger.Info("收到退出信号，开始优雅退出", "signal", s.String())
		gracefulShutdown()
		logger.Info("服务已完全退出", "version", version.Version)
	case <-restart.Ch():
		// 平滑重启：先优雅退出释放全部资源（含监听端口），再拉起新进程，
		// 新旧进程不同时监听端口，无抢占竞争；进行中的发送自然完成后状态完整回写。
		logger.Info("收到平滑重启请求，开始优雅退出", "version", version.Version)
		gracefulShutdown()
		service.SpawnSelf(logger, os.Args[1:])
		logger.Info("服务平滑重启完成", "version", version.Version)
	}
}

// waitTaskDone 等待后台任务全部结束，带超时兜底（select + timeout，绝不无限阻塞）。
// 内部辅助 goroutine 仅执行 wg.Wait 与 close（无业务逻辑、无 panic 风险），故无需 recover 包装。
func waitTaskDone(logger *slog.Logger, wg *sync.WaitGroup, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		logger.Info("后台任务已全部结束")
	case <-time.After(timeout):
		logger.Warn("等待后台任务收尾超时，强制继续退出（残留的发送中状态将由脏状态回收机制在下次启动时兜底）",
			"timeout", timeout.String())
	}
}

// localIPv4s 枚举本机所有可用网卡的 IPv4 地址，用于生成接口调用示例。
// 跳过未启用（FlagDown）与回环（Loopback）网卡；任一网卡枚举失败只跳过该网卡，不返回错误。
func localIPv4s() []string {
	var ips []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			// 仅取 IPv4 地址（To4() 非 nil 即为 IPv4 或 IPv4 映射地址）
			if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.To4() != nil && !ipnet.IP.IsLoopback() {
				ips = append(ips, ipnet.IP.String())
			}
		}
	}
	return ips
}
