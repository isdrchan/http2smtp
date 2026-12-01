package service

import (
	"log/slog"
	"os"
	"os/exec"
	"sync"
)

// 平滑重启机制：
//
//	HTTP 接口触发 RestartSignal → 主流程监听到信号 → 优雅退出全部资源
//	（停任务 → 停 HTTP → 关 DB，端口完全释放）→ SpawnSelf 拉起新进程替换自身。
//
//	先释放后拉起，新旧进程不共存监听端口，天然无端口抢占竞争；
//	进行中的邮件发送自然完成后状态完整回写，不产生丢信/重复发送。

// RestartSignal 平滑重启信号（close channel 广播语义；sync.Once 保证多次触发安全幂等）。
type RestartSignal struct {
	ch   chan struct{}
	once sync.Once
}

// NewRestartSignal 创建重启信号
func NewRestartSignal() *RestartSignal {
	return &RestartSignal{ch: make(chan struct{})}
}

// Trigger 触发重启信号（幂等：重复调用无副作用）
func (s *RestartSignal) Trigger() {
	s.once.Do(func() { close(s.ch) })
}

// Ch 返回信号 channel（close 后所有监听方都会被唤醒）
func (s *RestartSignal) Ch() <-chan struct{} {
	return s.ch
}

// SpawnSelf 以当前可执行文件拉起新进程（继承工作目录与标准输入输出）。
// 必须在旧进程完成全部资源释放之后调用；失败仅返回错误，由调用方记录日志并决定后续动作。
func SpawnSelf(logger *slog.Logger, args []string) *exec.Cmd {
	// os.Executable 相比 os.Args[0] 更可靠：正确解析 go run 场景与符号链接
	exe, err := os.Executable()
	if err != nil {
		logger.Error("获取当前可执行文件路径失败", "error", err.Error())
		return nil
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = ""      // 空值表示继承父进程工作目录（config.yaml 为相对路径，必须继承）
	cmd.Stdin = os.Stdin   // 继承终端：新进程日志在原控制台直接可见
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		logger.Error("拉起新进程失败（旧进程将退出，请手工启动服务）", "exe", exe, "error", err.Error())
		return nil
	}
	logger.Info("已拉起新进程，旧进程即将退出", "exe", exe, "new_pid", cmd.Process.Pid)
	return cmd
}
