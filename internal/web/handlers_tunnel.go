package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/shiranzby/cftunnelX/internal/cfapi"
	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/daemon"
	"github.com/shiranzby/cftunnelX/internal/ingress"
	"github.com/shiranzby/cftunnelX/internal/relay"
	"github.com/shiranzby/cftunnelX/internal/service"
)

// ========== 隧道管理（多隧道） ==========

func (s *Server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, 400, "请求格式错误")
			return
		}
		name := strings.TrimSpace(body.Name)
		if name == "" {
			writeError(w, 400, "隧道名称不能为空")
			return
		}

		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		if cfg.Auth.APIToken == "" {
			writeError(w, 400, "请先配置 API Token 和 Account ID")
			return
		}

		client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
		ctx := context.Background()

		tunnel, err := client.CreateTunnel(ctx, name)
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		token, err := client.GetTunnelToken(ctx, tunnel.ID)
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}

		newTunnel := config.TunnelConfig{ID: tunnel.ID, Name: tunnel.Name, Token: token}
		cfg.Tunnels = append(cfg.Tunnels, newTunnel)
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		s.setCfg(cfg)
		logLine("Web 创建隧道: %s (%s)", tunnel.Name, tunnel.ID)
		writeOK(w, map[string]interface{}{
			"id":   tunnel.ID,
			"name": tunnel.Name,
		})

	case http.MethodDelete:
		// 删除指定隧道（通过 query 参数 id）
		tunnelID := r.URL.Query().Get("id")
		if tunnelID == "" {
			writeError(w, 400, "缺少隧道 ID")
			return
		}
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		tunnel := cfg.FindTunnel(tunnelID)
		if tunnel == nil {
			writeError(w, 404, "隧道不存在")
			return
		}

		// 停止本地隧道进程，随后尽力同步删除远端资源。
		if daemon.RunningTunnel(tunnelID) {
			if err := daemon.StopTunnel(tunnelID); err != nil {
				writeError(w, 500, err.Error())
				return
			}
		}
		time.Sleep(800 * time.Millisecond)

		client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
		ctx := context.Background()
		warnings := make([]string, 0)

		// 清理 DNS
		for _, r := range tunnel.Routes {
			if r.DNSRecordID != "" && r.ZoneID != "" {
				if err := client.DeleteDNSRecord(ctx, r.ZoneID, r.DNSRecordID); err != nil {
					if cfapi.IsDNSRecordNotFound(err) {
						warnings = append(warnings, fmt.Sprintf("DNS 记录已不存在: %s", r.Hostname))
					} else {
						writeError(w, 500, err.Error())
						return
					}
				}
			}
		}
		if err := client.DeleteTunnel(ctx, tunnelID); err != nil {
			switch {
			case cfapi.IsTunnelNotFound(err):
				warnings = append(warnings, "远端隧道已不存在，已清理本地记录")
			case cfapi.IsTunnelActiveConnections(err):
				warnings = append(warnings, "远端仍提示 active connections，本地记录已同步删除；Cloudflare 端会在连接释放后允许再次清理")
			default:
				writeError(w, 500, err.Error())
				return
			}
		}

		cfg.RemoveTunnel(tunnelID)
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		s.setCfg(cfg)
		logLine("隧道销毁: %s", tunnelID)
		writeOK(w, map[string]interface{}{"status": "destroyed", "warnings": warnings})

	default:
		writeError(w, 405, "method not allowed")
	}
}

func (s *Server) handleTunnelOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	var body struct {
		IDs []string `json:"ids"`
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
	byID := make(map[string]config.TunnelConfig, len(cfg.Tunnels))
	for _, t := range cfg.Tunnels {
		byID[t.ID] = t
	}
	used := make(map[string]bool, len(cfg.Tunnels))
	ordered := make([]config.TunnelConfig, 0, len(cfg.Tunnels))
	for _, id := range body.IDs {
		id = strings.TrimSpace(id)
		if t, ok := byID[id]; ok && !used[id] {
			ordered = append(ordered, t)
			used[id] = true
		}
	}
	for _, t := range cfg.Tunnels {
		if !used[t.ID] {
			ordered = append(ordered, t)
		}
	}
	cfg.Tunnels = ordered
	if err := cfg.Save(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	s.setCfg(cfg)
	writeOK(w, map[string]string{"status": "ordered"})
}

func (s *Server) handleTunnelUp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	tunnelID := r.URL.Query().Get("id")
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}

	// 指定 id 时操作该隧道，未指定时操作当前生效隧道
	tunnel := cfg.ActiveTunnel()
	if tunnelID != "" {
		tunnel = cfg.FindTunnel(tunnelID)
	}
	if tunnel == nil {
		writeError(w, 400, "未配置隧道")
		return
	}
	tunnelID = tunnel.ID
	if daemon.RunningTunnel(tunnelID) {
		writeError(w, 400, "隧道已在运行")
		return
	}

	// 启动鉴权代理（独立常驻进程）。
	// 必须在推送 ingress 之前完成：ingress 里写的是代理端口，
	// 若代理没起就推送，用户会看到 502；若因此退回源站端口，认证就被绕过了。
	if _, aerr := daemon.StartAuthProxies(cfg); aerr != nil {
		writeError(w, 500, "鉴权代理未就绪: "+aerr.Error())
		return
	}
	if gaps := ingress.CheckAuthProxies(cfg); len(gaps) > 0 {
		msgs := make([]string, 0, len(gaps))
		for _, g := range gaps {
			msgs = append(msgs, g.String())
		}
		// 宁可拒绝启动，也不推送一份会绕过认证的 ingress
		writeError(w, 500,
			"以下路由启用了鉴权但鉴权代理未就绪，已中止以避免认证失效: "+strings.Join(msgs, "; "))
		return
	}

	// 同步 ingress。BuildRules 会先确认鉴权代理**真实就绪**（带身份校验），
	// 未就绪直接返回错误、不推送 —— 否则会把公网流量指向一个可能被
	// 其它本地服务占用的端口，而且不经认证。
	if len(tunnel.Routes) > 0 {
		rules, rerr := ingress.BuildRules(tunnel)
		if rerr != nil {
			writeError(w, 500, rerr.Error())
			return
		}
		client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
		if err := client.PushIngressConfig(context.Background(), tunnelID, rules); err != nil {
			writeError(w, 500, err.Error())
			return
		}
	}
	logLine("启动隧道: %s (%s)", tunnel.Name, tunnelID)
	if err := daemon.StartTunnel(tunnelID, tunnel.Token); err != nil {
		writeError(w, 500, err.Error())
		return
	}

	writeOK(w, map[string]string{"status": "starting"})
}

func (s *Server) handleTunnelDown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	tunnelID := r.URL.Query().Get("id")
	if tunnelID != "" {
		logLine("停止隧道: %s", tunnelID)
		if err := daemon.StopTunnel(tunnelID); err != nil {
			writeError(w, 500, err.Error())
			return
		}
	} else {
		if err := daemon.Stop(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
	}
	writeOK(w, map[string]string{"status": "stopped"})
}

// ========== 免域名模式 ==========

func (s *Server) handleQuick(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	writeOK(w, map[string]interface{}{
		"running": daemon.QuickRunning(),
		"url":     daemon.QuickURL(),
		"pid":     daemon.QuickPID(),
	})
}

func (s *Server) handleQuickUp(w http.ResponseWriter, r *http.Request) {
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
		writeError(w, 400, "本地端口不能为空")
		return
	}

	urlCh, err := daemon.StartQuickBackground(port)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	logLine("免域名模式启动: 端口 %s", port)

	// 等待 URL（最多 30 秒，由内部超时控制）
	select {
	case url := <-urlCh:
		if url == "" {
			writeError(w, 500, "30 秒内未获取到临时域名，请查看日志")
			return
		}
		logLine("免域名URL获取成功: %s", url)
		writeOK(w, map[string]interface{}{
			"status": "running",
			"url":    url,
			"pid":    daemon.QuickPID(),
		})
	case <-time.After(35 * time.Second):
		writeError(w, 500, "启动超时")
	}
}

func (s *Server) handleQuickDown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	logLine("免域名模式停止")
	if err := daemon.StopQuick(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeOK(w, map[string]string{"status": "stopped"})
}

// ========== 综合链路检测 ==========

func (s *Server) handleDiagnose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}

	// 1. cloudflared 检测（只读）
	cfCheck := checkCloudflaredReadOnly()
	// 增加详细提示
	cfCheck["hint"] = getCloudflaredHint(cfCheck)

	// 2. Cloudflare API 检测（分层：Token 有效性 → Account ID → Zone 读取权限）
	apiCheck := map[string]interface{}{"reachable": false}
	if cfg.Auth.APIToken != "" {
		client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		d := client.DiagnoseCredentials(ctx)
		cancel()

		apiCheck["reachable"] = d.Reachable()
		apiCheck["latency_ms"] = d.LatencyMS
		apiCheck["token_valid"] = d.TokenValid
		apiCheck["token_status"] = d.TokenStatus
		apiCheck["account_checked"] = d.AccountChecked
		apiCheck["account_ok"] = d.AccountOK
		apiCheck["account_message"] = d.AccountMessage
		apiCheck["zones_checked"] = d.ZonesChecked
		apiCheck["zones_ok"] = d.ZonesOK
		apiCheck["zone_count"] = d.ZoneCount
		apiCheck["hint"] = d.Hint
		if !d.Reachable() {
			apiCheck["err"] = d.TokenMessage
		}
	} else {
		apiCheck["err"] = "API Token 未配置"
		apiCheck["hint"] = "请先在「基本配置」中填写 API Token 与 Account ID 并保存"
	}

	// 3. 收集所有路由（多隧道）—— 仅收集索引，统一单次并行探测，避免串行+并行重复探测两次
	type routeTask struct {
		tunnelIdx int // -1 表示顶层旧 routes
		route     daemon.RouteInput
	}
	var tasks []routeTask
	tunnelGroups := make([]map[string]interface{}, 0, len(cfg.Tunnels))
	for i, t := range cfg.Tunnels {
		group := map[string]interface{}{
			"id":      t.ID,
			"name":    t.Name,
			"running": daemon.RunningTunnel(t.ID),
			"routes":  []map[string]interface{}{},
		}
		for _, r := range t.Routes {
			tasks = append(tasks, routeTask{
				tunnelIdx: i,
				route:     daemon.RouteInput{Name: r.Name, Hostname: r.Hostname, Service: r.Service},
			})
		}
		tunnelGroups = append(tunnelGroups, group)
	}
	for _, r := range cfg.Routes {
		tasks = append(tasks, routeTask{
			tunnelIdx: -1,
			route:     daemon.RouteInput{Name: r.Name, Hostname: r.Hostname, Service: r.Service},
		})
	}

	// 4. 路由诊断（单次并行：本地端口 + DNS + 域名可达性）
	type routeResult struct {
		idx int
		r   map[string]interface{}
	}
	ch := make(chan routeResult, len(tasks))
	for i, tk := range tasks {
		go func(idx int, route daemon.RouteInput) {
			ch <- routeResult{idx, diagnoseRouteReadOnly(route)}
		}(i, tk.route)
	}
	routeResults := make([]map[string]interface{}, len(tasks))
	for i := 0; i < len(tasks); i++ {
		rr := <-ch
		routeResults[rr.idx] = rr.r
	}
	for i, tk := range tasks {
		if tk.tunnelIdx >= 0 {
			tunnelGroups[tk.tunnelIdx]["routes"] = append(
				tunnelGroups[tk.tunnelIdx]["routes"].([]map[string]interface{}),
				routeResults[i],
			)
		}
	}

	passed := 0
	failed := 0
	for _, r := range routeResults {
		localOK, _ := r["local_ok"].(bool)
		dnsOK, _ := r["dns_ok"].(bool)
		httpOK, _ := r["http_ok"].(bool)
		host, _ := r["hostname"].(string)
		// 与界面展示保持一致：本地服务 + DNS + 域名可达 三者都通过才算通（无 hostname 时仅校验本地服务）
		if localOK && (host == "" || (dnsOK && httpOK)) {
			passed++
		} else {
			failed++
		}
	}
	relayCheck := relay.Check(&cfg.Relay, "")
	relayStatus := "未配置中继服务器"
	if cfg.Relay.Server == "" {
		relayStatus = "中继服务器未配置"
	} else if !relay.Running() {
		relayStatus = "中继服务未启动"
	} else if relayCheck.ServerOK {
		relayStatus = fmt.Sprintf("中继服务器可达 / %dms", relayCheck.ServerLatency)
	} else {
		relayStatus = "中继服务器不可达"
	}

	envCheck := daemon.CheckEnvironmentForAPI()

	writeOK(w, map[string]interface{}{
		"environment": envCheck,
		"cloudflared": cfCheck,
		"api":         apiCheck,
		"routes":      routeResults,
		"tunnels":     tunnelGroups,
		"relay": map[string]interface{}{
			"status":       relayStatus,
			"server":       relayCheck.Server,
			"server_ok":    relayCheck.ServerOK,
			"frpc_running": relayCheck.FrpcRunning,
			"rules":        relayCheck.Rules,
			"total":        relayCheck.Total,
			"passed":       relayCheck.Passed,
			"failed":       relayCheck.Failed,
		},
		"total":  len(routeResults),
		"passed": passed,
		"failed": failed,
	})
}

// diagnoseRouteReadOnly 只读路由诊断。
// HTTPS 探测复用 daemon.ProbeHTTPS，从而把"不可达"细化为
// 隧道未连接(530) / 源站不可达(502) / 路由缺失(404) / 证书缺失 / 超时 等具体原因。
func diagnoseRouteReadOnly(route daemon.RouteInput) map[string]interface{} {
	r := map[string]interface{}{
		"name":     route.Name,
		"hostname": route.Hostname,
		"service":  route.Service,
		"local_ok": false,
		"dns_ok":   false,
		"http_ok":  false,
	}
	// 本地端口检测
	port := extractPortFromService(route.Service)
	if port != "" {
		conn, err := netDialTimeout("tcp", "127.0.0.1:"+port, 5*time.Second)
		if err == nil {
			conn.Close()
			r["local_ok"] = true
			r["local_hint"] = fmt.Sprintf("本地服务 127.0.0.1:%s 正常监听", port)
		} else {
			r["local_err"] = "未监听"
			r["local_hint"] = fmt.Sprintf("本地端口 %s 未监听，请确认目标服务已启动并监听该端口", port)
		}
	} else {
		r["local_err"] = "无法解析端口"
		r["local_hint"] = "Service 格式错误，应为 http://localhost:端口"
	}
	// DNS 检测
	if route.Hostname != "" {
		ips, err := netLookupHost(route.Hostname)
		if err == nil {
			r["dns_ok"] = true
			if len(ips) > 0 {
				r["dns_hint"] = fmt.Sprintf("DNS 解析正常，IP: %s", ips[0])
			}
		} else {
			r["dns_err"] = "解析失败"
			r["dns_hint"] = "DNS 解析失败，请确认 CNAME 已创建且为「已代理」状态，并等待 DNS 传播（可能需几分钟）"
		}
	}
	// 域名可达性（含失败原因翻译）
	if route.Hostname != "" && r["dns_ok"].(bool) {
		p := daemon.ProbeHTTPS(route.Hostname, 8*time.Second)
		r["http_ok"] = p.OK
		if p.Status != 0 {
			r["http_status"] = p.Status
		}
		if !p.OK && p.Err != "" {
			r["http_err"] = p.Err
		}
		if p.Hint != "" {
			r["http_hint"] = p.Hint
		}
	}
	return r
}

// getCloudflaredHint 根据 cloudflared 状态返回提示
func getCloudflaredHint(cf map[string]interface{}) string {
	installed, _ := cf["installed"].(bool)
	running, _ := cf["running"].(bool)
	if !installed {
		return "cloudflared 未安装或自动下载失败。请执行 'cftunnelX up' 触发下载（会走多个镜像源）"
	}
	if running {
		return "cloudflared 进程运行中。若域名仍不可达，请查看日志中是否出现 Registered tunnel connection"
	}
	return "cloudflared 已安装但未运行。仅填写 API/账号不会启动隧道：" +
		"请在界面点击「启动隧道」，或执行 'cftunnelX up'；" +
		"服务器长期运行可执行 'cftunnelX install' 注册开机自启"
}

// ========== Cloud 系统服务（install/uninstall） ==========

func (s *Server) handleService(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		svc := service.New()
		running := svc.Running()
		writeOK(w, map[string]interface{}{
			"installed": svc.Installed(),
			"running":   running,
		})

	case http.MethodPost:
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		tunnel := cfg.ActiveTunnel()
		if tunnel == nil || tunnel.Token == "" {
			writeError(w, 400, "未配置隧道，请先创建隧道")
			return
		}
		binPath, err := daemon.EnsureCloudflared()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		svc := service.New()
		if err := svc.Install(binPath, tunnel.Token); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]string{"status": "installed"})

	case http.MethodDelete:
		svc := service.New()
		if err := svc.Uninstall(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]string{"status": "uninstalled"})

	default:
		writeError(w, 405, "method not allowed")
	}
}
