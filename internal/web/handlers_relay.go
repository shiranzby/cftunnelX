package web

import (
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/shiranzby/cftunnelX/internal/audit"
	"github.com/shiranzby/cftunnelX/internal/authproxy"
	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/daemon"
	"github.com/shiranzby/cftunnelX/internal/relay"
	"github.com/shiranzby/cftunnelX/internal/service"
	"github.com/shiranzby/cftunnelX/internal/sshutil"
	"golang.org/x/crypto/ssh"
)

// ========== Relay 配置 ==========

func sanitizeRelayConfig(r config.RelayConfig) config.RelayConfig {
	cp := r
	cp.AdminToken = ""
	if len(r.Profiles) > 0 {
		cp.Profiles = make([]config.RelayProfile, len(r.Profiles))
		for i, p := range r.Profiles {
			pc := p
			pc.Token = ""
			cp.Profiles[i] = pc
		}
	}
	if len(r.Rules) > 0 {
		cp.Rules = make([]config.RelayRule, len(r.Rules))
		for i, rr := range r.Rules {
			rc := rr
			rc.SecretKey = ""
			if rr.Auth != nil {
				ac := *rr.Auth
				ac.Password = ""
				ac.SigningKey = ""
				rc.Auth = &ac
			}
			cp.Rules[i] = rc
		}
	}
	return cp
}

func (s *Server) handleRelay(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, sanitizeRelayConfig(cfg.Relay))
		return
	}

	if r.Method == http.MethodPost {
		var body struct {
			Server string `json:"server"`
			Token  string `json:"token"`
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
		cfg.Relay.Server = strings.TrimSpace(body.Server)
		cfg.Relay.Token = strings.TrimSpace(body.Token)
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		s.setCfg(cfg)
		writeOK(w, map[string]string{"status": "ok"})
		return
	}
	writeError(w, 405, "method not allowed")
}

func (s *Server) handleRelayRules(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, sanitizeRelayConfig(cfg.Relay).Rules)

	case http.MethodPost:
		var body struct {
			Name       string `json:"name"`
			Proto      string `json:"proto"`
			LocalIP    string `json:"local_ip"`
			LocalPort  int    `json:"local_port"`
			RemotePort int    `json:"remote_port"`
			Domain     string `json:"domain"`
			SecretKey  string `json:"secret_key"`
			Visitor    bool   `json:"visitor"`
			ServerName string `json:"server_name"`
			BindAddr   string `json:"bind_addr"`
			BindPort   int    `json:"bind_port"`
			AuthUser   string `json:"auth_user"`
			AuthPass   string `json:"auth_pass"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, 400, "请求格式错误")
			return
		}
		proto := strings.ToLower(strings.TrimSpace(body.Proto))
		if proto == "" {
			proto = "tcp"
		}
		if body.Name == "" || (!body.Visitor && (body.LocalPort <= 0 || body.LocalPort > 65535)) {
			writeError(w, 400, "名称和本地端口不能为空")
			return
		}
		if body.Visitor && body.BindPort <= 0 && body.LocalPort <= 0 {
			writeError(w, 400, "STCP 访问端需指定本地监听端口")
			return
		}
		if (strings.TrimSpace(body.AuthUser) == "") != (body.AuthPass == "") {
			writeError(w, 400, "认证用户名和密码必须同时填写，或同时留空")
			return
		}

		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if cfg.FindRelayRule(body.Name) != nil {
			writeError(w, 400, "规则已存在")
			return
		}

		rule := config.RelayRule{
			Name:       strings.TrimSpace(body.Name),
			Proto:      proto,
			LocalIP:    strings.TrimSpace(body.LocalIP),
			LocalPort:  body.LocalPort,
			RemotePort: body.RemotePort,
			Domain:     strings.TrimSpace(body.Domain),
			SecretKey:  strings.TrimSpace(body.SecretKey),
			Visitor:    body.Visitor,
			ServerName: strings.TrimSpace(body.ServerName),
			BindAddr:   strings.TrimSpace(body.BindAddr),
			BindPort:   body.BindPort,
		}
		if strings.TrimSpace(body.AuthUser) != "" && body.AuthPass != "" {
			if proto != "http" && proto != "https" {
				writeError(w, 400, "仅 HTTP/HTTPS 中继规则支持密码保护")
				return
			}
			hashed, herr := config.HashPassword(body.AuthPass)
			if herr != nil {
				writeError(w, 400, herr.Error())
				return
			}
			rule.Auth = &config.AuthProxy{
				Username:   strings.TrimSpace(body.AuthUser),
				Password:   hashed,
				SigningKey: hex.EncodeToString(authproxy.RandomKey()),
			}
		}
		cfg.Relay.Rules = append(cfg.Relay.Rules, rule)
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if rule.AuthEnabled() {
			if _, serr := daemon.StartAuthProxies(cfg); serr != nil {
				writeError(w, 500, "启动鉴权代理失败: "+serr.Error())
				return
			}
			if pp := rule.AuthProxyPort(); pp > 0 {
				_ = authproxy.WaitReady([]int{pp}, 5*time.Second)
			}
		}
		if relay.Running() {
			_ = relay.Reload()
		}
		s.setCfg(cfg)
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "relay.rule_create", Target: rule.Name, Status: "ok"})
		writeOK(w, rule)

	case http.MethodDelete:
		name := strings.TrimPrefix(r.URL.Path, "/api/relay/rules/")
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if !cfg.RemoveRelayRule(name) {
			writeError(w, 404, "规则不存在")
			return
		}
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		s.setCfg(cfg)
		writeOK(w, map[string]string{"status": "deleted"})

	default:
		writeError(w, 405, "method not allowed")
	}
}

func (s *Server) handleRelayRulesOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	var body struct {
		Names []string `json:"names"`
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
	byName := make(map[string]config.RelayRule, len(cfg.Relay.Rules))
	for _, rule := range cfg.Relay.Rules {
		byName[rule.Name] = rule
	}
	used := make(map[string]bool, len(cfg.Relay.Rules))
	ordered := make([]config.RelayRule, 0, len(cfg.Relay.Rules))
	for _, name := range body.Names {
		name = strings.TrimSpace(name)
		if rule, ok := byName[name]; ok && !used[name] {
			ordered = append(ordered, rule)
			used[name] = true
		}
	}
	for _, rule := range cfg.Relay.Rules {
		if !used[rule.Name] {
			ordered = append(ordered, rule)
		}
	}
	cfg.Relay.Rules = ordered
	if err := cfg.Save(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	s.setCfg(cfg)
	writeOK(w, map[string]string{"status": "ordered"})
}

func (s *Server) handleRelayUp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if cfg.Relay.Server == "" {
		writeError(w, 400, "未配置中继服务器")
		return
	}
	if relay.Running() {
		writeError(w, 400, "中继已在运行")
		return
	}
	if err := relay.Start(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeOK(w, map[string]string{"status": "starting"})
}

func (s *Server) handleRelayDown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	if err := relay.Stop(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeOK(w, map[string]string{"status": "stopped"})
}

// ========== Relay 链路检测 ==========

// handleRelayReload 热重载运行中的 frpc（优先不中断现有 TCP 连接）。
func (s *Server) handleRelayReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	// 若有带鉴权的 HTTP/HTTPS 中继规则，先确保鉴权代理就绪
	for _, rr := range cfg.Relay.Rules {
		if rr.AuthEnabled() {
			if _, serr := daemon.StartAuthProxies(cfg); serr != nil {
				writeError(w, 500, "启动中继鉴权代理失败: "+serr.Error())
				return
			}
			break
		}
	}
	if err := relay.Reload(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	audit.Record(audit.Entry{IP: webClientKey(r), Action: "relay.reload", Status: "ok"})
	writeOK(w, map[string]interface{}{"status": "reloaded", "pid": relay.PID()})
}

// handleRelayProfiles 管理多个中继服务器节点配置（主备切换/容灾）。
func (s *Server) handleRelayProfiles(w http.ResponseWriter, r *http.Request) {
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	switch r.Method {
	case http.MethodGet:
		profiles := make([]map[string]interface{}, 0, len(cfg.Relay.Profiles))
		for _, p := range cfg.Relay.Profiles {
			profiles = append(profiles, map[string]interface{}{
				"name":      p.Name,
				"server":    p.Server,
				"has_token": p.Token != "",
				"active":    p.Name == cfg.Relay.ActiveProfile,
			})
		}
		writeOK(w, map[string]interface{}{
			"active_profile": cfg.Relay.ActiveProfile,
			"profiles":       profiles,
		})

	case http.MethodPost:
		var body struct {
			Name   string `json:"name"`
			Server string `json:"server"`
			Token  string `json:"token"`
			Switch bool   `json:"switch"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, 400, "请求格式错误")
			return
		}
		name := strings.TrimSpace(body.Name)
		server := strings.TrimSpace(body.Server)
		if name == "" || server == "" {
			writeError(w, 400, "节点名称与服务器地址不能为空")
			return
		}
		if _, _, err := net.SplitHostPort(server); err != nil {
			writeError(w, 400, "服务器地址格式应为 IP:端口")
			return
		}
		updated := false
		for i := range cfg.Relay.Profiles {
			if cfg.Relay.Profiles[i].Name == name {
				cfg.Relay.Profiles[i].Server = server
				if body.Token != "" {
					cfg.Relay.Profiles[i].Token = strings.TrimSpace(body.Token)
				}
				updated = true
				break
			}
		}
		if !updated {
			cfg.Relay.Profiles = append(cfg.Relay.Profiles, config.RelayProfile{
				Name:   name,
				Server: server,
				Token:  strings.TrimSpace(body.Token),
			})
		}
		if body.Switch || cfg.Relay.ActiveProfile == "" {
			cfg.Relay.ActiveProfile = name
			cfg.Relay.Server = server
			if body.Token != "" {
				cfg.Relay.Token = strings.TrimSpace(body.Token)
			}
		}
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		s.setCfg(cfg)
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "relay.profile_save", Target: name, Status: "ok"})
		writeOK(w, map[string]string{"status": "ok", "active_profile": cfg.Relay.ActiveProfile})

	case http.MethodPut:
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, 400, "请求格式错误")
			return
		}
		name := strings.TrimSpace(body.Name)
		var chosen *config.RelayProfile
		for i := range cfg.Relay.Profiles {
			if cfg.Relay.Profiles[i].Name == name {
				chosen = &cfg.Relay.Profiles[i]
				break
			}
		}
		if chosen == nil {
			writeError(w, 404, "未找到中继节点配置")
			return
		}
		cfg.Relay.ActiveProfile = chosen.Name
		cfg.Relay.Server = chosen.Server
		cfg.Relay.Token = chosen.Token
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if relay.Running() {
			_ = relay.Reload()
		}
		s.setCfg(cfg)
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "relay.profile_switch", Target: chosen.Name, Status: "ok"})
		writeOK(w, map[string]string{"status": "switched", "active_profile": chosen.Name, "server": chosen.Server})

	case http.MethodDelete:
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			writeError(w, 400, "缺少节点名称")
			return
		}
		found := false
		kept := cfg.Relay.Profiles[:0]
		for _, p := range cfg.Relay.Profiles {
			if p.Name == name {
				found = true
				continue
			}
			kept = append(kept, p)
		}
		if !found {
			writeError(w, 404, "未找到中继节点配置")
			return
		}
		cfg.Relay.Profiles = kept
		if cfg.Relay.ActiveProfile == name {
			cfg.Relay.ActiveProfile = ""
		}
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		s.setCfg(cfg)
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "relay.profile_delete", Target: name, Status: "ok"})
		writeOK(w, map[string]string{"status": "deleted"})

	default:
		writeError(w, 405, "method not allowed")
	}
}

func (s *Server) handleRelayCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if cfg.Relay.Server == "" {
		writeError(w, 400, "未配置中继服务器")
		return
	}
	result := relay.Check(&cfg.Relay, "")
	writeOK(w, result)
}

// ========== Relay 系统服务（install/uninstall） ==========

func (s *Server) handleRelayService(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// 检查服务状态
		status := checkRelayServiceStatus()
		writeOK(w, status)

	case http.MethodPost:
		// 注册中继客户端为系统服务
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if cfg.Relay.Server == "" {
			writeError(w, 400, "未配置中继服务器")
			return
		}
		if len(cfg.Relay.Rules) == 0 {
			writeError(w, 400, "暂无中继规则")
			return
		}
		binPath, err := relay.EnsureFrpc()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if err := relay.GenerateFrpcConfig(&cfg.Relay); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if err := installRelayService(binPath); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]string{"status": "installed"})

	case http.MethodDelete:
		if err := uninstallRelayService(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]string{"status": "uninstalled"})

	default:
		writeError(w, 405, "method not allowed")
	}
}

// checkRelayServiceStatus 检查中继客户端系统服务状态。
// 平台差异由 internal/service 处理（Linux systemd/OpenWrt procd、macOS LaunchDaemon、Windows 服务）。
func checkRelayServiceStatus() map[string]interface{} {
	installed, running := service.ProgramStatus(service.RelayServiceName)
	return map[string]interface{}{"installed": installed, "running": running}
}

func installRelayService(binPath string) error {
	return service.InstallProgram(service.Program{
		Name:   service.RelayServiceName,
		Path:   binPath,
		Args:   []string{"-c", relay.FrpcConfigPath()},
		LogDir: config.LogDir(),
	})
}

func uninstallRelayService() error {
	return service.UninstallProgram(service.RelayServiceName)
}

// ========== Relay 服务端（frps） ==========

func (s *Server) handleRelayServer(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// 查询 frps 服务状态
		supported := true
		installed := false
		running := false
		status := ""
		version := ""
		latestKnown := "0.66.0"

		if ok, run := service.ProgramStatus(service.FrpsServiceName); ok {
			installed = true
			running = run
			status = "installed"
		}
		if out, err := hiddenCommand(relay.FrpsPath(), "--version").CombinedOutput(); err == nil {
			version = strings.TrimSpace(string(out))
		} else if out, err := hiddenCommand("frps", "--version").CombinedOutput(); err == nil {
			version = strings.TrimSpace(string(out))
		}
		writeOK(w, map[string]interface{}{
			"supported":    supported,
			"installed":    installed,
			"running":      running,
			"status":       status,
			"version":      version,
			"latest_known": latestKnown,
		})

	case http.MethodPost:
		// 安装 frps 服务端
		var body struct {
			Port int `json:"port"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, 400, "请求格式错误")
			return
		}
		if body.Port == 0 {
			body.Port = 7000
		}
		token, err := installFrpsServer(body.Port)
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]interface{}{
			"status": "installed",
			"port":   body.Port,
			"token":  token,
		})

	case http.MethodDelete:
		// 卸载 frps（服务注册由 internal/service 统一处理平台差异）
		if err := service.UninstallProgram(service.FrpsServiceName); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		os.Remove(relay.FrpsPath())
		os.Remove(relay.FrpsConfigPath())
		// 清理由 install-relay.sh 创建的历史布局
		os.Remove("/etc/systemd/system/frps.service")
		os.Remove("/usr/local/bin/frps")
		os.RemoveAll("/etc/frps")
		writeOK(w, map[string]string{"status": "uninstalled"})

	default:
		writeError(w, 405, "method not allowed")
	}
}

// installFrpsServer 生成 frps 配置并注册为中继服务端。
// 服务注册统一走 internal/service，避免在 Windows / Linux / OpenWrt 上各写一套模板。
func installFrpsServer(port int) (string, error) {
	binPath, err := relay.EnsureFrps()
	if err != nil {
		return "", err
	}

	b := make([]byte, 16)
	if _, err := crand.Read(b); err != nil {
		return "", fmt.Errorf("生成 token 失败: %w", err)
	}
	token := hex.EncodeToString(b)

	configPath := relay.FrpsConfigPath()
	configContent := fmt.Sprintf(`bindPort = %d
auth.token = %q
`, port, token)
	if err := os.WriteFile(configPath, []byte(configContent), 0600); err != nil {
		return "", fmt.Errorf("写入 frps 配置失败: %w", err)
	}

	if err := service.InstallProgram(service.Program{
		Name:   service.FrpsServiceName,
		Path:   binPath,
		Args:   []string{"-c", configPath},
		LogDir: config.LogDir(),
	}); err != nil {
		return "", err
	}
	return token, nil
}

func (s *Server) handleRelayServerSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	var body struct {
		Host     string `json:"host"`
		Port     int    `json:"port"`
		User     string `json:"user"`
		Auth     string `json:"auth"`
		Password string `json:"password"`
		KeyPath  string `json:"key_path"`
		FrpsPort int    `json:"frps_port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "请求格式错误")
		return
	}
	body.Host = strings.TrimSpace(body.Host)
	body.User = strings.TrimSpace(body.User)
	body.KeyPath = strings.TrimSpace(body.KeyPath)
	if body.Host == "" {
		writeError(w, 400, "服务器地址不能为空")
		return
	}
	if body.Port == 0 {
		body.Port = 22
	}
	if body.User == "" {
		body.User = "root"
	}
	if body.FrpsPort == 0 {
		body.FrpsPort = 7000
	}
	sshCfg := &sshutil.ConnectConfig{
		Host: body.Host,
		Port: body.Port,
		User: body.User,
	}
	if body.Auth == "password" {
		sshCfg.Password = body.Password
	} else {
		sshCfg.KeyPath = body.KeyPath
	}
	client, err := sshutil.Connect(sshCfg)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	defer client.Close()
	if err := preflightRemoteFrps(client); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if err := runRemoteScript(client, buildRemoteFrpsInstallScript(body.FrpsPort)); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	token, err := sshutil.RunCommandOutput(client, `grep 'auth.token' /etc/frps/frps.toml | sed 's/.*"\(.*\)"/\1/'`)
	if err != nil || token == "" {
		writeError(w, 500, "frps 已安装，但无法读取远程 Token，请手动查看 /etc/frps/frps.toml")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	cfg.Relay.Server = net.JoinHostPort(strings.TrimSpace(body.Host), strconv.Itoa(body.FrpsPort))
	cfg.Relay.Token = token
	if err := cfg.Save(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	s.setCfg(cfg)
	writeOK(w, map[string]interface{}{
		"status": "installed",
		"server": cfg.Relay.Server,
		"token":  token,
	})
}

func preflightRemoteFrps(client *ssh.Client) error {
	osName, err := sshutil.RunCommandOutput(client, "uname -s")
	if err != nil || osName != "Linux" {
		return fmt.Errorf("远程服务器不是 Linux (检测到: %s)", osName)
	}
	uid, err := sshutil.RunCommandOutput(client, "id -u")
	if err != nil || uid != "0" {
		return fmt.Errorf("需要 root 权限 (当前 uid: %s)", uid)
	}
	arch, err := sshutil.RunCommandOutput(client, "uname -m")
	if err != nil {
		return fmt.Errorf("无法检测架构: %w", err)
	}
	switch arch {
	case "x86_64", "aarch64", "armv7l":
	default:
		return fmt.Errorf("不支持的架构: %s", arch)
	}
	return nil
}

func runRemoteScript(client *ssh.Client, script string) error {
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("创建 SSH session 失败: %w", err)
	}
	defer session.Close()
	return session.Run(script)
}

func buildRemoteFrpsInstallScript(bindPort int) string {
	return fmt.Sprintf(`set -eu
FRP_VERSION="0.66.0"
BIND_PORT=%d
INSTALL_DIR="/usr/local/bin"
CONFIG_DIR="/etc/frps"
ARCH=$(uname -m)
case "$ARCH" in
  x86_64) FRP_ARCH="amd64" ;;
  aarch64) FRP_ARCH="arm64" ;;
  armv7l) FRP_ARCH="arm_hf" ;;
  *) echo "[ERROR] 不支持的架构: $ARCH"; exit 1 ;;
esac
FILENAME="frp_${FRP_VERSION}_linux_${FRP_ARCH}.tar.gz"
DOWNLOAD_URL="https://github.com/fatedier/frp/releases/download/v${FRP_VERSION}/${FILENAME}"
TMP_DIR=$(mktemp -d)
trap 'rm -rf "$TMP_DIR"' EXIT
download_ok=false
for mirror in "" "https://ghfast.top/" "https://gh-proxy.com/" "https://ghproxy.cn/"; do
  url="${mirror}${DOWNLOAD_URL}"
  if curl -fsSL --connect-timeout 10 -o "$TMP_DIR/$FILENAME" "$url"; then
    download_ok=true; break
  fi
done
[ "$download_ok" = false ] && echo "[ERROR] 所有下载源均失败" && exit 1
tar -xzf "$TMP_DIR/$FILENAME" -C "$TMP_DIR"
install -m 755 "$TMP_DIR/frp_${FRP_VERSION}_linux_${FRP_ARCH}/frps" "$INSTALL_DIR/frps.tmp"
mv -f "$INSTALL_DIR/frps.tmp" "$INSTALL_DIR/frps"
TOKEN=$(dd if=/dev/urandom bs=16 count=1 2>/dev/null | od -An -tx1 | tr -d ' \n')
mkdir -p "$CONFIG_DIR"
umask 077
cat > "$CONFIG_DIR/frps.toml" <<TOML
bindPort = ${BIND_PORT}
auth.token = "${TOKEN}"
TOML
chmod 600 "$CONFIG_DIR/frps.toml"
cat > /etc/systemd/system/frps.service <<UNIT
[Unit]
Description=frps relay server (cftunnel)
After=network.target
[Service]
ExecStart=${INSTALL_DIR}/frps -c ${CONFIG_DIR}/frps.toml
Restart=always
RestartSec=5
[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now frps
`, bindPort)
}
