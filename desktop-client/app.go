package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

type App struct {
	ctx    context.Context
	mu     sync.Mutex
	webCmd *exec.Cmd
}

func NewApp() *App {
	return &App{}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	go a.ensureWebUI()
}

// shutdown 在窗口关闭时终止由本客户端拉起的 Web 服务子进程，
// 避免桌面端退出后残留一个后台 cftunnelX-cli web 进程。
func (a *App) shutdown(ctx context.Context) {
	a.mu.Lock()
	cmd := a.webCmd
	a.webCmd = nil
	a.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func (a *App) OpenWebUI() string {
	if err := a.ensureWebUI(); err != nil {
		return err.Error()
	}
	return a.WebURL()
}

// RestartWebUI 强制重启由桌面端拉起的内置 Web 服务并返回地址。
func (a *App) RestartWebUI() string {
	a.mu.Lock()
	cmd := a.webCmd
	a.webCmd = nil
	a.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		time.Sleep(300 * time.Millisecond)
	}
	if err := a.ensureWebUI(); err != nil {
		return err.Error()
	}
	return a.WebURL()
}

// OpenInBrowser 在系统默认浏览器中打开当前 Web 控制台。
func (a *App) OpenInBrowser() {
	if a.ctx != nil {
		runtime.BrowserOpenURL(a.ctx, a.WebURL())
	}
}

// TunnelAction 通过本机 Web API 执行快捷隧道启停（action: "up" | "down"）。
func (a *App) TunnelAction(action string) string {
	if action != "up" && action != "down" {
		return "unsupported action"
	}
	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest(http.MethodPost, a.WebURL()+"/api/tunnel/"+action, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return "ok"
}

// ToggleAutoStartup 切换开机自启动状态，返回当前是否启用。
func (a *App) ToggleAutoStartup() bool {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(a.WebURL() + "/api/app/startup")
	if err != nil {
		return false
	}
	var cur struct {
		Enabled bool `json:"enabled"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&cur)
	resp.Body.Close()

	next := !cur.Enabled
	payload, _ := json.Marshal(map[string]bool{"enabled": next})
	req, err := http.NewRequest(http.MethodPost, a.WebURL()+"/api/app/startup", bytes.NewReader(payload))
	if err != nil {
		return cur.Enabled
	}
	req.Header.Set("Content-Type", "application/json")
	r2, err := client.Do(req)
	if err != nil {
		return cur.Enabled
	}
	r2.Body.Close()
	return next
}

// WebURL 返回 Web 服务地址。
// 端口必须与 CLI 实际使用的端口一致：CLI 在未显式传 --port 时会优先采用
// config.yml 里的 web_ui.port，因此这里读取同一份配置，而不是硬编码 7860。
func (a *App) WebURL() string {
	return "http://127.0.0.1:" + a.webPort()
}

// webPort 读取 CLI 配置文件中的 web_ui.port，读取失败时回退到 7860。
func (a *App) webPort() string {
	exe, err := os.Executable()
	if err != nil {
		return defaultWebPort
	}
	configPath := filepath.Join(filepath.Dir(exe), "config", "config.yml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return defaultWebPort
	}
	return parseWebUIPort(string(data))
}

const defaultWebPort = "7860"

// parseWebUIPort 在不引入 YAML 依赖的前提下，从配置文本中取出 web_ui.port。
// 只做极小的缩进感知扫描，够用且不会因 YAML 特性产生歧义。
func parseWebUIPort(cfg string) string {
	inWebUI := false
	for _, raw := range strings.Split(cfg, "\n") {
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			// 顶层键
			inWebUI = trimmed == "web_ui:"
			continue
		}
		if !inWebUI {
			continue
		}
		if strings.HasPrefix(trimmed, "port:") {
			value := strings.TrimSpace(strings.TrimPrefix(trimmed, "port:"))
			if idx := strings.IndexByte(value, '#'); idx >= 0 {
				value = strings.TrimSpace(value[:idx])
			}
			value = strings.Trim(value, `"'`)
			if p, err := strconv.Atoi(value); err == nil && p >= 1 && p <= 65535 {
				return strconv.Itoa(p)
			}
		}
	}
	return defaultWebPort
}

func (a *App) CLIStatus() string {
	name := a.cliPath()
	out, err := exec.Command(name, "version").CombinedOutput()
	if err != nil {
		return fmt.Sprintf("%s not ready: %v", name, err)
	}
	return string(out)
}

func (a *App) ensureWebUI() error {
	if webReady(a.WebURL()) {
		return nil
	}
	a.mu.Lock()
	if a.webCmd != nil && a.webCmd.Process != nil {
		a.mu.Unlock()
		return waitForWeb(a.WebURL(), 5*time.Second)
	}
	cli := a.cliPath()
	cmd := exec.Command(cli, "web", "--open=false")
	cmd.Dir = filepath.Dir(cli)
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		a.mu.Unlock()
		return err
	}
	a.webCmd = cmd
	a.mu.Unlock()

	go func(c *exec.Cmd) {
		_ = c.Wait()
		a.mu.Lock()
		if a.webCmd == c {
			a.webCmd = nil
		}
		a.mu.Unlock()
	}(cmd)
	return waitForWeb(a.WebURL(), 10*time.Second)
}

func (a *App) cliPath() string {
	exe, _ := os.Executable()
	exeDir := filepath.Dir(exe)
	candidates := []string{}
	if isWindows() {
		candidates = append(candidates,
			filepath.Join(exeDir, "cftunnelX-cli.exe"),
			filepath.Join(exeDir, "cftunnelX.exe"),
			"cftunnelX-cli.exe",
			"cftunnelX.exe",
		)
	} else {
		candidates = append(candidates,
			filepath.Join(exeDir, "cftunnelX-cli"),
			filepath.Join(exeDir, "cftunnelX"),
			"cftunnelX-cli",
			"cftunnelX",
		)
	}
	for _, candidate := range candidates {
		if resolved, err := exec.LookPath(candidate); err == nil {
			return resolved
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return candidates[len(candidates)-1]
}

func webReady(url string) bool {
	client := http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Get(strings.TrimRight(url, "/") + "/api/version")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitForWeb(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if webReady(url) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("Web service startup timed out; keep cftunnelX-cli beside cftunnelX-desktop")
}
