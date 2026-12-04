package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/shiranzby/cftunnelX/internal/audit"
	"github.com/shiranzby/cftunnelX/internal/cfapi"
	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/daemon"
	"github.com/shiranzby/cftunnelX/internal/ingress"
)

// ========== 配置管理 ==========

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]interface{}{
			"auth": map[string]string{
				"api_token":  cfg.Auth.APIToken,
				"account_id": cfg.Auth.AccountID,
			},
			"tunnel": cfg.Tunnel,
			"routes": sanitizeRoutes(cfg),
			"relay":  sanitizeRelayConfig(cfg.Relay),
			"web_ui": map[string]interface{}{
				"port":             cfg.WebUI.Port,
				"username":         cfg.WebUI.Username,
				"theme":            cfg.WebUI.Theme,
				"remote_enabled":   cfg.WebUI.RemoteEnabled,
				"remote_domain":    cfg.WebUI.RemoteDomain,
				"terminal_enabled": cfg.WebUI.IsRemoteTerminalEnabled(),
			},
		})

	case http.MethodPost:
		var body struct {
			Auth struct {
				APIToken  string `json:"api_token"`
				AccountID string `json:"account_id"`
			} `json:"auth"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, 400, "请求格式错误")
			return
		}
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if body.Auth.APIToken != "" {
			cfg.Auth.APIToken = strings.TrimSpace(body.Auth.APIToken)
		}
		if body.Auth.AccountID != "" {
			cfg.Auth.AccountID = strings.TrimSpace(body.Auth.AccountID)
		}
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		s.setCfg(cfg)
		writeOK(w, map[string]string{"status": "ok"})

	default:
		writeError(w, 405, "method not allowed")
	}
}

// ========== API 测试（仅测 Cloudflare API） ==========

func (s *Server) handleConfigTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if cfg.Auth.APIToken == "" {
		writeError(w, 400, "API Token 未配置")
		return
	}

	client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	zones, err := client.ListZones(ctx)
	latency := time.Since(start).Milliseconds()

	if err != nil {
		writeOK(w, map[string]interface{}{
			"ok":      false,
			"error":   err.Error(),
			"latency": latency,
		})
		return
	}

	zoneNames := make([]string, 0, len(zones))
	for _, z := range zones {
		zoneNames = append(zoneNames, z.Name)
	}

	writeOK(w, map[string]interface{}{
		"ok":         true,
		"latency":    latency,
		"zones":      zoneNames,
		"zone_count": len(zones),
	})
}

// ========== cloudflared 诊断（独立检测，只读不下载） ==========

func (s *Server) handleConfigDiagnose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	// 只检测已安装的 cloudflared，不触发下载
	cf := checkCloudflaredReadOnly()
	writeOK(w, cf)
}

// ========== Web 面板配置 ==========

func (s *Server) handleWebPanel(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]interface{}{
			"username":         cfg.WebUI.Username,
			"password":         "", // 不再回传明文密码，前端凭 has_password 识别
			"has_password":     strings.TrimSpace(cfg.WebUI.Password) != "",
			"has_username":     strings.TrimSpace(cfg.WebUI.Username) != "",
			"port":             cfg.WebUI.Port,
			"theme":            cfg.WebUI.Theme,
			"remote_enabled":   cfg.WebUI.RemoteEnabled,
			"remote_domain":    cfg.WebUI.RemoteDomain,
			"tunnel_name":      cfg.WebUI.TunnelName,
			"service_name":     cfg.WebUI.ServiceName,
			"terminal_enabled": cfg.WebUI.IsRemoteTerminalEnabled(),
		})

	case http.MethodPost:
		var body struct {
			Username        *string `json:"username"`         // 指针：区分未传(nil)和传空字符串(关闭认证)
			Password        *string `json:"password"`         // 指针：同上
			Theme           *string `json:"theme"`            // 指针：支持局部更新，防止切换主题误清空其他字段
			RemoteEnabled   *bool   `json:"remote_enabled"`   // 指针：未传时不改变远程访问状态
			RemoteDomain    *string `json:"remote_domain"`    // 指针：未传时不清空远程域名
			TunnelName      *string `json:"tunnel_name"`
			ServiceName     *string `json:"service_name"`
			Port            *string `json:"port"`
			TerminalEnabled *bool   `json:"terminal_enabled"` // 是否允许远程访问内置终端
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16384)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, 400, "请求格式错误")
			return
		}

		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		wasRemoteEnabled := cfg.WebUI.RemoteEnabled
		oldTunnelName := strings.TrimSpace(cfg.WebUI.TunnelName)
		oldServiceName := strings.TrimSpace(cfg.WebUI.ServiceName)
		oldRemoteDomain := strings.TrimSpace(cfg.WebUI.RemoteDomain)
		// 记录改前的凭据：改了密码必须让已登录的浏览器重新认证，
		// 否则旧 Cookie 在有效期内仍能免登录进入，等于密码形同虚设。
		oldUsername := cfg.WebUI.Username
		oldPassword := cfg.WebUI.Password
		// 指针判断：明确传值(含空字符串)才更新，支持留空关闭认证；
		// 当用户名非空且已配置过密码时，表单留空密码表示保持原密码不变。
		if body.Username != nil {
			cfg.WebUI.Username = strings.TrimSpace(*body.Username)
		}
		if body.Password != nil {
			pw := *body.Password
			if pw == "" && cfg.WebUI.Username != "" && oldPassword != "" {
				// 保持原密码不变（前端不再回填明文密码）
			} else if pw == "" {
				cfg.WebUI.Password = ""
			} else {
				hashed, hashErr := config.HashPassword(pw)
				if hashErr != nil {
					writeError(w, 400, hashErr.Error())
					return
				}
				cfg.WebUI.Password = hashed
			}
		}
		if cfg.WebUI.Username == "" && body.Username != nil && body.Password == nil {
			cfg.WebUI.Password = ""
		}
		// 用户名与密码必须同时设置、或同时留空。
		if (strings.TrimSpace(cfg.WebUI.Username) == "") != (strings.TrimSpace(cfg.WebUI.Password) == "") {
			writeError(w, 400,
				"管理用户名与密码必须同时设置，或同时留空以关闭认证；只设置其中一项不会生效")
			return
		}
		if body.TerminalEnabled != nil {
			v := *body.TerminalEnabled
			cfg.WebUI.TerminalEnabled = &v
		}
		if body.Theme != nil && strings.TrimSpace(*body.Theme) != "" {
			if !isValidTheme(*body.Theme) {
				writeError(w, 400, "不支持的主题名称")
				return
			}
			cfg.WebUI.Theme = strings.TrimSpace(*body.Theme)
		}
		if body.Port != nil && strings.TrimSpace(*body.Port) != "" {
			port := strings.TrimSpace(*body.Port)
			if pNum, err := strconv.Atoi(port); err != nil || pNum <= 0 || pNum > 65535 {
				writeError(w, 400, "端口必须是 1-65535 之间的数字")
				return
			}
			cfg.WebUI.Port = port
		}
		if body.RemoteEnabled != nil {
			cfg.WebUI.RemoteEnabled = *body.RemoteEnabled
		}
		if body.RemoteDomain != nil {
			cfg.WebUI.RemoteDomain = strings.TrimSpace(*body.RemoteDomain)
		}
		if body.TunnelName != nil && strings.TrimSpace(*body.TunnelName) != "" {
			cfg.WebUI.TunnelName = strings.TrimSpace(*body.TunnelName)
		}
		if body.ServiceName != nil && strings.TrimSpace(*body.ServiceName) != "" {
			cfg.WebUI.ServiceName = strings.TrimSpace(*body.ServiceName)
		} else if cfg.WebUI.ServiceName == "" {
			cfg.WebUI.ServiceName = "cftunnelX-web"
		}

		// 仅在显式变更远程访问相关字段时才同步/清理远程隧道
		remoteTouched := body.RemoteEnabled != nil || body.RemoteDomain != nil || body.TunnelName != nil || body.ServiceName != nil || body.Port != nil
		if remoteTouched {
			if cfg.WebUI.RemoteEnabled {
				if err := ensureWebRemote(cfg); err != nil {
					writeError(w, 500, err.Error())
					return
				}
			} else if wasRemoteEnabled {
				if err := disableWebRemote(cfg, oldTunnelName, oldServiceName, oldRemoteDomain); err != nil {
					writeError(w, 500, err.Error())
					return
				}
			}
		}

		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		// 凭据变更后作废所有历史会话（不限旧用户名），避免旧持有者继续免登访问。
		if oldUsername != cfg.WebUI.Username || oldPassword != cfg.WebUI.Password {
			invalidateSessionsFor("")
			if hasWebCredentials(cfg) {
				// 当前浏览器重新签发，避免用户刚改完就被自己挡在门外
				setSessionCookie(w, r, createSession(cfg.WebUI.Username, cfg.WebUI.Password))
			} else {
				clearSessionCookie(w)
			}
		}
		s.setCfg(cfg)
		audit.Record(audit.Entry{
			IP:     webClientKey(r),
			User:   cfg.WebUI.Username,
			Action: "webpanel.update",
			Status: "ok",
		})
		writeOK(w, map[string]string{"status": "ok"})

	default:
		writeError(w, 405, "method not allowed")
	}
}

// ========== 主题 ==========

func (s *Server) handleWebRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	port := strings.TrimSpace(cfg.WebUI.Port)
	if port == "" {
		port = s.listenPort()
	}
	if port == "" {
		port = "7860"
	}
	exe := selfExePath()
	cmd := exec.Command(exe, "web", "--open=false", "--port", port)
	configureHiddenCommand(cmd)
	if err := cmd.Start(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	logLine("\u0057\u0065\u0062 \u670d\u52a1\u91cd\u542f\u8bf7\u6c42: port=%s", port)
	writeOK(w, map[string]string{"url": "http://127.0.0.1:" + port, "port": port})
	go func() {
		time.Sleep(500 * time.Millisecond)
		os.Exit(0)
	}()
}

func ensureWebRemote(cfg *config.Config) error {
	if cfg.Auth.APIToken == "" || cfg.Auth.AccountID == "" {
		return fmt.Errorf("\u8bf7\u5148\u914d\u7f6e Cloudflare API Token \u548c Account ID")
	}
	domain := strings.TrimSpace(cfg.WebUI.RemoteDomain)
	if domain == "" {
		return fmt.Errorf("\u8bf7\u586b\u5199 Web \u8fdc\u7a0b\u8bbf\u95ee\u57df\u540d")
	}
	tunnelName := strings.TrimSpace(cfg.WebUI.TunnelName)
	if tunnelName == "" {
		tunnelName = "cftunnelX-web"
		cfg.WebUI.TunnelName = tunnelName
	}
	serviceName := strings.TrimSpace(cfg.WebUI.ServiceName)
	if serviceName == "" {
		serviceName = "cftunnelX-web"
		cfg.WebUI.ServiceName = serviceName
	}
	port := strings.TrimSpace(cfg.WebUI.Port)
	if port == "" {
		port = "7860"
		cfg.WebUI.Port = port
	}

	client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
	ctx := context.Background()
	var tunnel *config.TunnelConfig
	for i := range cfg.Tunnels {
		if cfg.Tunnels[i].Name == tunnelName {
			tunnel = &cfg.Tunnels[i]
			break
		}
	}
	if tunnel == nil {
		cfTunnel, err := client.CreateTunnel(ctx, tunnelName)
		if err != nil {
			return err
		}
		token, err := client.GetTunnelToken(ctx, cfTunnel.ID)
		if err != nil {
			return err
		}
		cfg.Tunnels = append(cfg.Tunnels, config.TunnelConfig{ID: cfTunnel.ID, Name: cfTunnel.Name, Token: token})
		tunnel = &cfg.Tunnels[len(cfg.Tunnels)-1]
		logLine("\u0057\u0065\u0062 \u8fdc\u7a0b\u8bbf\u95ee\u81ea\u52a8\u521b\u5efa\u96a7\u9053: %s (%s)", tunnel.Name, tunnel.ID)
	}

	zone, err := findZoneForDomain(client, ctx, domain)
	if err != nil {
		return err
	}
	target := tunnel.ID + ".cfargotunnel.com"
	recordID, err := client.FindDNSRecord(ctx, zone.ID, domain)
	if err != nil {
		return err
	}
	if recordID != "" {
		if err := client.UpdateCNAME(ctx, zone.ID, recordID, domain, target); err != nil {
			return err
		}
	} else {
		recordID, err = client.CreateCNAME(ctx, zone.ID, domain, target)
		if err != nil {
			return err
		}
	}

	// 127.0.0.1 而非 localhost，原因同上（::1 回环导致 502）
	service := "http://127.0.0.1:" + port
	found := false
	for i := range tunnel.Routes {
		if tunnel.Routes[i].Name == serviceName {
			tunnel.Routes[i].Hostname = domain
			tunnel.Routes[i].Service = service
			tunnel.Routes[i].ZoneID = zone.ID
			tunnel.Routes[i].DNSRecordID = recordID
			found = true
			break
		}
	}
	if !found {
		tunnel.Routes = append(tunnel.Routes, config.RouteConfig{Name: serviceName, Hostname: domain, Service: service, ZoneID: zone.ID, DNSRecordID: recordID})
	}

	rules, rerr := ingress.BuildRules(tunnel)
	if rerr != nil {
		return rerr
	}
	if err := client.PushIngressConfig(ctx, tunnel.ID, rules); err != nil {
		return err
	}
	if !daemon.RunningTunnel(tunnel.ID) {
		if err := daemon.StartTunnel(tunnel.ID, tunnel.Token); err != nil {
			return err
		}
	}
	logLine("\u0057\u0065\u0062 \u8fdc\u7a0b\u8bbf\u95ee\u5df2\u540c\u6b65: %s -> %s", domain, service)
	return nil
}

func disableWebRemote(cfg *config.Config, tunnelName, serviceName, domain string) error {
	if tunnelName == "" {
		tunnelName = "cftunnelX-web"
	}
	if serviceName == "" {
		serviceName = "cftunnelX-web"
	}
	domain = strings.TrimSpace(domain)

	tunnelIndex := -1
	for i := range cfg.Tunnels {
		if cfg.Tunnels[i].Name == tunnelName {
			tunnelIndex = i
			break
		}
	}
	if tunnelIndex < 0 {
		return nil
	}
	tunnel := &cfg.Tunnels[tunnelIndex]
	routeIndex := -1
	for i := range tunnel.Routes {
		r := tunnel.Routes[i]
		if r.Name == serviceName || (domain != "" && r.Hostname == domain) {
			routeIndex = i
			break
		}
	}
	if routeIndex < 0 {
		return nil
	}
	if cfg.Auth.APIToken == "" || cfg.Auth.AccountID == "" {
		return fmt.Errorf("关闭 Web 远程访问需要 Cloudflare API Token 和 Account ID 以删除远端路由")
	}

	route := tunnel.Routes[routeIndex]
	wasRunning := daemon.RunningTunnel(tunnel.ID)
	if wasRunning {
		if err := daemon.StopTunnel(tunnel.ID); err != nil {
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}

	client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
	ctx := context.Background()
	if route.DNSRecordID != "" && route.ZoneID != "" {
		if err := client.DeleteDNSRecord(ctx, route.ZoneID, route.DNSRecordID); err != nil && !cfapi.IsDNSRecordNotFound(err) {
			return err
		}
	}
	tunnel.Routes = append(tunnel.Routes[:routeIndex], tunnel.Routes[routeIndex+1:]...)
	rules, rerr := ingress.BuildRules(tunnel)
	if rerr != nil {
		return rerr
	}
	if err := client.PushIngressConfig(ctx, tunnel.ID, rules); err != nil {
		return err
	}
	if wasRunning {
		if err := daemon.StartTunnel(tunnel.ID, tunnel.Token); err != nil {
			return err
		}
	}
	logLine("Web 远程访问已关闭并删除路由: %s (%s)", route.Name, route.Hostname)
	return nil
}

func isValidTheme(theme string) bool {
	switch strings.TrimSpace(theme) {
	case "light", "dark", "system", "monokai", "dracula", "nord":
		return true
	default:
		return false
	}
}

func (s *Server) handleTheme(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	var body struct {
		Theme string `json:"theme"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "请求格式错误")
		return
	}
	theme := strings.TrimSpace(body.Theme)
	if !isValidTheme(theme) {
		writeError(w, 400, "不支持的主题名称")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	cfg.WebUI.Theme = theme
	if err := cfg.Save(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	s.setCfg(cfg)
	writeOK(w, map[string]string{"theme": theme})
}

// ========== cftunnel 软件开机自启动 ==========

func (s *Server) handleAppStartup(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeOK(w, appStartupStatus())
	case http.MethodPost:
		if err := appStartupInstall(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]string{"status": "installed"})
	case http.MethodDelete:
		if err := appStartupUninstall(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]string{"status": "uninstalled"})
	default:
		writeError(w, 405, "method not allowed")
	}
}

// ========== 端口修改 ==========

func (s *Server) handlePort(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	var body struct {
		Port string `json:"port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "请求格式错误")
		return
	}
	port := strings.TrimSpace(body.Port)
	if port == "" {
		writeError(w, 400, "端口不能为空")
		return
	}
	if pNum, err := strconv.Atoi(port); err != nil || pNum <= 0 || pNum > 65535 {
		writeError(w, 400, "端口必须是 1-65535 之间的数字")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	cfg.WebUI.Port = port
	if err := cfg.Save(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeOK(w, map[string]interface{}{
		"status":  "ok",
		"port":    port,
		"message": "端口已保存，需要重启程序生效",
	})
}
