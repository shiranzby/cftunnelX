package daemon

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shiranzby/cftunnelX/internal/authproxy"
	"github.com/shiranzby/cftunnelX/internal/config"
)

// quickConfigPath 返回 quick 模式专用的空配置文件路径
// 防止 cloudflared 读取用户已有的 ~/.cloudflared/config.yml 导致 UUID 解析失败
func quickConfigPath() string {
	p := filepath.Join(config.Dir(), "quick-config.yml")
	if _, err := os.Stat(p); os.IsNotExist(err) {
		os.MkdirAll(config.Dir(), 0700)
		os.WriteFile(p, []byte("# cftunnel quick mode - empty config\n"), 0600)
	}
	return p
}

// quickState 免域名模式运行状态（进程内）
var (
	quickState struct {
		sync.Mutex
		cmd     *exec.Cmd
		url     string
		running bool
		port    string        // 保活用：记住端口
		stopCh  chan struct{} // 关闭以终止当前会话的 watchdog
		doneCh  chan struct{} // 当前子进程 Wait 完成时关闭
	}
)

// QuickURL 返回免域名模式的临时公网地址（未启动返回空）
func QuickURL() string {
	quickState.Lock()
	defer quickState.Unlock()
	return quickState.url
}

// QuickRunning 免域名模式是否在运行
func QuickRunning() bool {
	quickState.Lock()
	defer quickState.Unlock()
	return quickState.running && quickState.cmd != nil
}

// QuickPID 免域名模式进程 PID
func QuickPID() int {
	quickState.Lock()
	defer quickState.Unlock()
	if quickState.running && quickState.cmd != nil && quickState.cmd.Process != nil {
		return quickState.cmd.Process.Pid
	}
	return 0
}

// StartQuickBackground 后台启动免域名模式，返回 URL 通道
// 零配置生成 *.trycloudflare.com 临时公网地址，后台持续运行直到手动停止
// 内置 watchdog：进程异常退出后 5 秒自动重启，软件关闭则连接断开
func StartQuickBackground(port string) (<-chan string, error) {
	binPath, err := EnsureCloudflared()
	if err != nil {
		return nil, err
	}
	if QuickRunning() {
		return nil, fmt.Errorf("免域名模式已在运行")
	}
	if Running() {
		return nil, fmt.Errorf("cloudflared 隧道已在运行，请先停止")
	}

	stopCh := make(chan struct{})
	quickState.Lock()
	quickState.port = port
	quickState.stopCh = stopCh
	quickState.Unlock()

	rawCh := make(chan string, 1)
	urlCh := make(chan string, 1)
	doneCh := startQuickProcess(binPath, port, rawCh)

	// 单一转发协程 + 30 秒超时兜底：避免超时协程与调用方争抢同一个 urlCh 导致死锁
	go func() {
		select {
		case u := <-rawCh:
			urlCh <- u
		case <-stopCh:
			urlCh <- ""
		case <-time.After(30 * time.Second):
			urlCh <- ""
		}
	}()

	// 启动 watchdog：监听进程退出事件后自动重启（最多重试 5 次，间隔 5 秒）
	go func(curDone <-chan struct{}) {
		retries := 0
		for {
			if curDone != nil {
				select {
				case <-stopCh:
					return
				case <-curDone:
				}
			}
			select {
			case <-stopCh:
				return
			default:
			}

			retries++
			if retries > 5 {
				logf("[watchdog] 免域名模式重启次数超限(5次)，停止保活")
				return
			}
			quickState.Lock()
			p := quickState.port
			quickState.Unlock()
			if p == "" {
				return
			}
			logf("[watchdog] 免域名模式进程退出，5秒后重启(第%d次)...", retries)
			select {
			case <-stopCh:
				return
			case <-time.After(5 * time.Second):
			}

			ch := make(chan string, 1)
			curDone = startQuickProcess(binPath, p, ch)
			// 同步等待新 URL 或退出，避免并发写 retries 引发数据竞争
			select {
			case newURL := <-ch:
				if newURL != "" {
					quickState.Lock()
					quickState.url = newURL
					quickState.Unlock()
					retries = 0
					logf("[watchdog] 免域名模式已重启: %s", newURL)
				}
			case <-stopCh:
				return
			case <-curDone:
			case <-time.After(30 * time.Second):
			}
		}
	}(doneCh)

	return urlCh, nil
}

// startQuickProcess 启动单个 cloudflared 进程，返回进程退出后关闭的 doneCh。
func startQuickProcess(binPath, port string, urlCh chan<- string) <-chan struct{} {
	doneCh := make(chan struct{})
	cfgPath := quickConfigPath()
	// 127.0.0.1 而非 localhost + --protocol http2（兼容 WSL1）
	cmd := exec.Command(binPath, "tunnel", "--protocol", "http2", "--config", cfgPath, "--url", "http://127.0.0.1:"+port)
	configureCommand(cmd)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		select {
		case urlCh <- "":
		default:
		}
		close(doneCh)
		return doneCh
	}
	_ = os.MkdirAll(filepath.Dir(quickLogPath()), 0700)
	logFile, err := os.OpenFile(quickLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		select {
		case urlCh <- "":
		default:
		}
		close(doneCh)
		return doneCh
	}
	cmd.Stdout = logFile

	if err := cmd.Start(); err != nil {
		logFile.Close()
		select {
		case urlCh <- "":
		default:
		}
		close(doneCh)
		return doneCh
	}

	quickState.Lock()
	quickState.cmd = cmd
	quickState.running = true
	quickState.url = ""
	quickState.doneCh = doneCh
	quickState.Unlock()

	_ = writePIDFileAtomic(quickPIDPath(), cmd.Process.Pid)

	// 后台扫描 stderr 提取 URL，并在 EOF 后 Wait 回收子进程（防止僵尸进程与 ProcessState 永为 nil）
	go func() {
		defer close(doneCh)
		defer logFile.Close()
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.Contains(line, "trycloudflare.com") {
				u := extractURL(line)
				if u != "" {
					quickState.Lock()
					quickState.url = u
					quickState.Unlock()
					select {
					case urlCh <- u:
					default:
					}
				}
			}
			fmt.Fprintln(logFile, line)
		}
		_ = cmd.Wait()
		quickState.Lock()
		if quickState.cmd == cmd {
			quickState.running = false
			quickState.cmd = nil
		}
		quickState.Unlock()
	}()

	return doneCh
}

// StopQuick 停止免域名模式
func StopQuick() error {
	quickState.Lock()
	if quickState.stopCh != nil {
		close(quickState.stopCh)
		quickState.stopCh = nil
	}
	cmd := quickState.cmd
	doneCh := quickState.doneCh
	quickState.Unlock()

	if cmd != nil && cmd.Process != nil {
		stopChildProcess(cmd)
		_ = cmd.Process.Kill()
		if doneCh != nil {
			select {
			case <-doneCh:
			case <-time.After(3 * time.Second):
			}
		}
	}

	quickState.Lock()
	quickState.cmd = nil
	quickState.running = false
	quickState.url = ""
	quickState.port = ""
	quickState.doneCh = nil
	quickState.Unlock()
	os.Remove(quickPIDPath())
	return nil
}

func quickPIDPath() string {
	return filepath.Join(config.Dir(), "quick.pid")
}

func quickLogPath() string {
	return filepath.Join(config.Dir(), "quick.log")
}

// StartQuick 启动免域名模式（前台运行，Ctrl+C 退出）
func StartQuick(port string) error {
	binPath, err := EnsureCloudflared()
	if err != nil {
		return err
	}
	if Running() {
		return fmt.Errorf("cloudflared 已在运行，请先执行 cftunnel down")
	}

	cfgPath := quickConfigPath()
	// 127.0.0.1 而非 localhost + --protocol http2（兼容 WSL1）
	cmd := exec.Command(binPath, "tunnel", "--protocol", "http2", "--config", cfgPath, "--url", "http://127.0.0.1:"+port)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stdout

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 cloudflared 失败: %w", err)
	}

	go scanForURL(stderr)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case <-sig:
		stopChildProcess(cmd)
		<-done
	case err := <-done:
		if err != nil {
			return fmt.Errorf("cloudflared 异常退出: %w", err)
		}
	}
	return nil
}

func scanForURL(r io.Reader) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "trycloudflare.com") {
			url := extractURL(line)
			if url != "" {
				fmt.Printf("\n✔ 隧道已启动: %s\n\n", url)
			}
		}
		fmt.Fprintln(os.Stderr, line)
	}
}

func extractURL(line string) string {
	for _, part := range strings.Fields(line) {
		if strings.Contains(part, "trycloudflare.com") && strings.HasPrefix(part, "http") {
			return part
		}
	}
	return ""
}

// StartQuickWithAuth 启动带鉴权代理的免域名模式
func StartQuickWithAuth(port, username, password string) error {
	binPath, err := EnsureCloudflared()
	if err != nil {
		return err
	}
	if Running() {
		return fmt.Errorf("cloudflared 已在运行，请先执行 cftunnel down")
	}

	proxy, err := authproxy.New(authproxy.Config{
		Username:   username,
		Password:   password,
		TargetPort: port,
		SigningKey:  authproxy.RandomKey(),
		CookieTTL:  24 * time.Hour,
	})
	if err != nil {
		return fmt.Errorf("启动鉴权代理失败: %w", err)
	}
	if err := proxy.Start(); err != nil {
		return fmt.Errorf("启动鉴权代理失败: %w", err)
	}
	defer proxy.Stop()

	proxyPort := fmt.Sprintf("%d", proxy.ListenPort())
	fmt.Printf("鉴权代理已启动 127.0.0.1:%s → 127.0.0.1:%s\n", proxyPort, port)

	cfgPath := quickConfigPath()
	// 127.0.0.1 而非 localhost + --protocol http2（兼容 WSL1）
	cmd := exec.Command(binPath, "tunnel", "--protocol", "http2", "--config", cfgPath, "--url", "http://127.0.0.1:"+proxyPort)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	cmd.Stdout = os.Stdout

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 cloudflared 失败: %w", err)
	}

	go scanForURL(stderr)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case <-sig:
		stopChildProcess(cmd)
		<-done
	case err := <-done:
		if err != nil {
			return fmt.Errorf("cloudflared 异常退出: %w", err)
		}
	}
	return nil
}
