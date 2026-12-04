//go:build !windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// processRunning 检查进程是否存活（Unix: syscall.Kill(pid, 0)，避免每 3s fork 外部 kill 命令）
func processRunning(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// processKill 终止进程（Unix: SIGINT）
func processKill(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid: %d", pid)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Signal(os.Interrupt)
}

// processTerminateGraceful 平滑终止：先 SIGTERM，宽限期内未退出再 SIGKILL。
//
// 自愈重启必须走这条路，不能直接 SIGKILL：
// 隧道重启会瞬断所有在途连接（含 SSH 路由），SIGTERM 能让 cloudflared
// 有机会注销连接、刷完日志，减少对使用方的冲击。
func processTerminateGraceful(pid int, grace time.Duration) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid: %d", pid)
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !processRunning(pid) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	// 宽限期到仍未退出，强制结束并短暂等待内核回收
	if err := proc.Signal(syscall.SIGKILL); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	for i := 0; i < 10; i++ {
		if !processRunning(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// configureCommand 让子进程脱离当前会话。
//
// Setsid 使 cloudflared 成为新会话的首进程、且不持有控制终端，
// 因此父进程（CLI / 终端）退出或 SSH 断开时不会再收到 SIGHUP，
// 与 install 生成的 start-tunnel.sh 中显式使用 setsid 的做法保持一致。
func configureCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
