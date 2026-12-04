package relay

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shiranzby/cftunnelX/internal/config"
)

var frpcMu sync.Mutex

// pidFilePath 返回 frpc PID 文件路径
func pidFilePath() string {
	return filepath.Join(config.RunDir(), "frpc.pid")
}

// LogFilePath 返回中继模式日志路径
func LogFilePath() string {
	return filepath.Join(config.LogDir(), "cftunnelX-relay.log")
}

// Start 启动 frpc（后台模式）
func Start() error {
	frpcMu.Lock()
	defer frpcMu.Unlock()

	binPath, err := EnsureFrpc()
	if err != nil {
		return err
	}
	if Running() {
		return fmt.Errorf("frpc 已在运行")
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}
	// 自动为 frpc 启用本地 admin 端口与随机口令，以支持免断连热重载（frpc reload）
	if cfg.Relay.AdminPort <= 0 {
		cfg.Relay.AdminPort = 7400
	}
	if cfg.Relay.AdminToken == "" {
		buf := make([]byte, 16)
		if _, rerr := rand.Read(buf); rerr == nil {
			cfg.Relay.AdminToken = hex.EncodeToString(buf)
			_ = cfg.Save()
		}
	}
	if err := GenerateFrpcConfig(&cfg.Relay); err != nil {
		return err
	}

	// 日志重定向到文件
	logPath := LogFilePath()
	if err := os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		return fmt.Errorf("创建日志目录失败: %w", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return fmt.Errorf("打开日志文件失败: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(pidFilePath()), 0700); err != nil {
		logFile.Close()
		return fmt.Errorf("创建运行目录失败: %w", err)
	}

	cmd := exec.Command(binPath, "-c", FrpcConfigPath())
	configureCommand(cmd)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("启动 frpc 失败: %w", err)
	}
	if err := os.WriteFile(pidFilePath(), []byte(strconv.Itoa(cmd.Process.Pid)), 0600); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = logFile.Close()
		return fmt.Errorf("写入 frpc PID 文件失败: %w", err)
	}
	// 后台回收子进程，避免僵尸进程；同时关闭日志句柄，避免反复启停时泄漏 fd
	go func() {
		_ = cmd.Wait()
		_ = logFile.Close()
	}()
	fmt.Printf("frpc 已启动 (PID: %d)\n", cmd.Process.Pid)
	return nil
}

// Stop 停止 frpc
func Stop() error {
	frpcMu.Lock()
	defer frpcMu.Unlock()

	pid, err := readPID()
	if err != nil || pid <= 0 {
		_ = os.Remove(pidFilePath())
		return fmt.Errorf("未找到运行中的 frpc")
	}
	if !processRunning(pid) {
		_ = os.Remove(pidFilePath())
		return nil
	}
	if err := processKill(pid); err != nil {
		return fmt.Errorf("停止 frpc 失败: %w", err)
	}
	os.Remove(pidFilePath())
	fmt.Println("frpc 已停止")
	return nil
}

// Reload 热重载运行中的 frpc 规则（优先通过 frpc reload 免断连更新，失败时回退为平滑重启）。
func Reload() error {
	if !Running() {
		return Start()
	}
	binPath, err := EnsureFrpc()
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}
	if err := GenerateFrpcConfig(&cfg.Relay); err != nil {
		return err
	}
	if cfg.Relay.AdminPort > 0 {
		cmd := exec.Command(binPath, "reload", "-c", FrpcConfigPath())
		configureCommand(cmd)
		if err := cmd.Run(); err == nil {
			return nil
		}
	}
	// 回退为平滑重启
	_ = Stop()
	return Start()
}

// Running 检查 frpc 是否在运行
func Running() bool {
	pid, err := readPID()
	if err != nil || pid <= 0 {
		return false
	}
	return processRunning(pid)
}

// PID 返回当前运行的 PID（未运行时返回 0）
func PID() int {
	pid, err := readPID()
	if err != nil || pid <= 0 || !processRunning(pid) {
		return 0
	}
	return pid
}

func readPID() (int, error) {
	data, err := os.ReadFile(pidFilePath())
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid pid")
	}
	return pid, nil
}

// StartQuick 前台运行 frpc（quick --relay 模式，使用临时配置文件避免覆盖持久 frpc.toml）
func StartQuick(port, proto string) error {
	binPath, err := EnsureFrpc()
	if err != nil {
		return err
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}
	server, token := cfg.Relay.ActiveRelayEndpoint()
	if server == "" {
		return fmt.Errorf("未配置中继服务器，请先执行 cftunnel relay init")
	}

	// 创建临时规则
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return fmt.Errorf("端口格式错误: %q", port)
	}
	tmpRelay := config.RelayConfig{
		Server: server,
		Token:  token,
		Rules: []config.RelayRule{{
			Name:       "quick",
			Proto:      proto,
			LocalPort:  portNum,
			RemotePort: portNum,
		}},
	}
	content, err := renderFrpcConfig(&tmpRelay)
	if err != nil {
		return err
	}
	tmpCfg, err := os.CreateTemp("", "cftunnel-frpc-quick-*.toml")
	if err != nil {
		return fmt.Errorf("创建临时 frpc 配置失败: %w", err)
	}
	tmpCfgPath := tmpCfg.Name()
	defer os.Remove(tmpCfgPath)
	if err := tmpCfg.Chmod(0600); err != nil {
		_ = tmpCfg.Close()
		return err
	}
	if _, err := tmpCfg.WriteString(content); err != nil {
		_ = tmpCfg.Close()
		return err
	}
	if err := tmpCfg.Close(); err != nil {
		return err
	}

	fmt.Printf("中继穿透: %s://127.0.0.1:%s → 远程端口 %s (%s)\n", proto, port, port, cfg.Relay.Server)

	cmd := exec.Command(binPath, "-c", tmpCfgPath)
	configureCommand(cmd)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 frpc 失败: %w", err)
	}

	// Ctrl+C 优雅退出
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case <-sig:
		_ = processKill(cmd.Process.Pid)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	case err := <-done:
		if err != nil {
			return fmt.Errorf("frpc 异常退出: %w", err)
		}
	}
	return nil
}
