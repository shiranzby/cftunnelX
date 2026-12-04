package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shiranzby/cftunnelX/internal/audit"
	"github.com/shiranzby/cftunnelX/internal/config"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// ========== 终端执行 ==========

func (s *Server) handleTerminalExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	clientIP := webClientKey(r)
	cfg, _ := config.Load()
	if !isLocalRequest(r) && (cfg == nil || !cfg.WebUI.IsRemoteTerminalEnabled()) {
		audit.Record(audit.Entry{
			IP:     clientIP,
			Action: "terminal.exec",
			Status: "denied",
			Detail: "remote terminal disabled by default",
		})
		writeError(w, http.StatusForbidden, "远程终端默认已关闭，请在本机面板开启或使用 --enable-terminal / CFTUNNEL_ENABLE_TERMINAL=1")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	var body struct {
		Cmd string `json:"cmd"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "请求格式错误")
		return
	}
	cmd := strings.TrimSpace(body.Cmd)
	if cmd == "" {
		writeError(w, 400, "命令不能为空")
		return
	}

	// 安全限制：禁止危险命令
	dangerous := []string{"rm -rf /", "mkfs", "dd if=", ":(){ :|:&", "format c:"}
	for _, d := range dangerous {
		if strings.Contains(cmd, d) {
			audit.Record(audit.Entry{
				IP:     clientIP,
				Action: "terminal.exec",
				Target: audit.SanitizeCommand(cmd),
				Status: "denied",
				Detail: "blocked dangerous pattern",
			})
			writeError(w, 400, "禁止执行危险命令")
			return
		}
	}

	// 使用 cftunnel 自身执行子命令
	var exe string
	var args []string
	if strings.HasPrefix(cmd, "cftunnelX ") || strings.HasPrefix(cmd, "cftunnelx ") || strings.HasPrefix(cmd, "cftunnel ") {
		exe = selfExePath()
		raw := cmd
		for _, prefix := range []string{"cftunnelX ", "cftunnelx ", "cftunnel "} {
			if strings.HasPrefix(raw, prefix) {
				raw = strings.TrimPrefix(raw, prefix)
				break
			}
		}
		args = strings.Fields(raw)
	} else {
		// 普通 shell 命令
		exe = "sh"
		if runtime.GOOS == "windows" {
			exe = "cmd"
			args = []string{"/c", cmd}
		} else {
			args = []string{"-c", cmd}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	execCmd := exec.CommandContext(ctx, exe, args...)
	configureHiddenCommand(execCmd)
	out, err := execCmd.CombinedOutput()
	output := terminalOutputString(out)
	status := "ok"
	detail := ""
	if err != nil {
		status = "error"
		detail = err.Error()
		output += fmt.Sprintf("\n[退出错误: %v]", err)
	}
	audit.Record(audit.Entry{
		IP:     clientIP,
		Action: "terminal.exec",
		Target: audit.SanitizeCommand(cmd),
		Status: status,
		Detail: detail,
	})
	writeOK(w, map[string]interface{}{
		"output": output,
		"cmd":    cmd,
	})
}

func terminalOutputString(out []byte) string {
	if utf8.Valid(out) {
		return string(out)
	}
	if runtime.GOOS == "windows" {
		if s, err := simplifiedchinese.GBK.NewDecoder().String(string(out)); err == nil {
			return s
		}
	}
	return string(out)
}

// selfExePath 返回当前可执行文件路径
func selfExePath() string {
	exe, _ := os.Executable()
	return exe
}

// ========== 快捷命令列表 ==========

func (s *Server) handleCommands(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	commands := []map[string]string{
		{"cmd": "cftunnelX init", "desc": "初始配置 API Token 和 Account ID"},
		{"cmd": "cftunnelX status", "desc": "查看隧道状态"},
		{"cmd": "cftunnelX create <名称>", "desc": "创建隧道"},
		{"cmd": "cftunnelX add <服务名> <端口> -domain <域名>", "desc": "添加路由"},
		{"cmd": "cftunnelX up", "desc": "启动隧道"},
		{"cmd": "cftunnelX down", "desc": "停止隧道"},
		{"cmd": "cftunnelX list", "desc": "列出所有路由"},
		{"cmd": "cftunnelX diagnose", "desc": "诊断链路"},
		{"cmd": "cftunnelX quick <端口>", "desc": "免域名快速启动"},
		{"cmd": "cftunnelX relay init", "desc": "配置中继服务器"},
		{"cmd": "cftunnelX relay add <名称> <本地端口> <远程端口>", "desc": "添加中继规则"},
		{"cmd": "cftunnelX relay up", "desc": "启动中继"},
		{"cmd": "cftunnelX relay check", "desc": "检测中继链路"},
		{"cmd": "cftunnelX relay install", "desc": "注册中继系统服务"},
		{"cmd": "cftunnelX relay server install", "desc": "安装 frps 服务端（仅Linux）"},
		{"cmd": "cftunnelX install", "desc": "注册 Cloud 隧道系统服务"},
		{"cmd": "cftunnelX logs", "desc": "查看日志"},
		{"cmd": "cftunnelX version", "desc": "查看版本"},
	}
	writeOK(w, commands)
}
