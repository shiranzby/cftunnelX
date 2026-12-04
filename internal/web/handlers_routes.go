package web

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shiranzby/cftunnelX/internal/audit"
	"github.com/shiranzby/cftunnelX/internal/authproxy"
	"github.com/shiranzby/cftunnelX/internal/cfapi"
	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/daemon"
	"github.com/shiranzby/cftunnelX/internal/ingress"
)

// ========== 路由管理 ==========

// routeView 对外暴露的路由信息。
//
// 🔴 刻意不包含 auth.password：面板在未配置管理账号时是默认无认证的，
// 明文回显密码等于把它交给任何能访问该接口的人。调用方需要判断
// "是否已设置密码"时看 HasPassword 即可。
type routeView struct {
	Name          string                      `json:"name"`
	Hostname      string                      `json:"hostname"`
	Service       string                      `json:"service"`
	ZoneID        string                      `json:"zone_id,omitempty"`
	DNSRecordID   string                      `json:"dns_record_id,omitempty"`
	Auth          *authView                   `json:"auth,omitempty"`
	OriginRequest *config.OriginRequestConfig `json:"origin_request,omitempty"`
}

type authView struct {
	Username    string `json:"username"`
	HasPassword bool   `json:"has_password"`
	CookieTTL   int    `json:"cookie_ttl,omitempty"`
	ListenPort  int    `json:"listen_port,omitempty"`
}

// sanitizeRoutes 把配置中的路由转成不含密文的安全视图。
func sanitizeRoutes(cfg *config.Config) []routeView {
	all := cfg.AllRoutes()
	out := make([]routeView, 0, len(all))
	for _, r := range all {
		v := routeView{
			Name:          r.Name,
			Hostname:      r.Hostname,
			Service:       r.Service,
			ZoneID:        r.ZoneID,
			DNSRecordID:   r.DNSRecordID,
			OriginRequest: r.OriginRequest,
		}
		if r.Auth != nil {
			v.Auth = &authView{
				Username:    r.Auth.Username,
				HasPassword: r.Auth.Password != "",
				CookieTTL:   r.Auth.CookieTTL,
				ListenPort:  r.AuthProxyPort(),
			}
		}
		out = append(out, v)
	}
	return out
}

func validateServiceURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("服务地址不能为空")
	}
	lower := strings.ToLower(s)
	allowed := []string{"http://", "https://", "tcp://", "ssh://", "rdp://", "smb://", "unix://"}
	ok := false
	for _, p := range allowed {
		if strings.HasPrefix(lower, p) {
			ok = true
			break
		}
	}
	if !ok {
		return "", fmt.Errorf("不支持的协议前缀 %q（支持 http/https/tcp/ssh/rdp/smb/unix）", s)
	}
	return s, nil
}

func (s *Server) handleRoutes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		// 返回所有隧道的所有路由（多隧道模式）
		writeOK(w, sanitizeRoutes(cfg))

	case http.MethodPut:
		// 路由更新（支持改名、改端口/完整服务 URL、改域名及回源选项）
		var body struct {
			Name          string                      `json:"name"`
			NewName       string                      `json:"new_name"`
			Port          string                      `json:"port"`
			Service       string                      `json:"service"`
			Domain        string                      `json:"domain"`
			TunnelID      string                      `json:"tunnel_id"`
			OriginRequest *config.OriginRequestConfig `json:"origin_request"`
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
		route := cfg.FindRoute(body.Name)
		if route == nil {
			writeError(w, 404, "路由不存在")
			return
		}
		logLine("更新路由 %s → name=%s port=%s domain=%s", body.Name, body.NewName, body.Port, body.Domain)
		client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
		ctx := context.Background()
		if body.Domain != "" && body.Domain != route.Hostname && body.TunnelID != "" {
			zone, err := findZoneForDomain(client, ctx, body.Domain)
			if err != nil {
				writeError(w, 400, err.Error())
				return
			}
			target := body.TunnelID + ".cfargotunnel.com"
			if route.DNSRecordID != "" && route.ZoneID == zone.ID {
				if err := client.UpdateCNAME(ctx, zone.ID, route.DNSRecordID, body.Domain, target); err != nil {
					writeError(w, 500, err.Error())
					return
				}
			} else {
				if route.DNSRecordID != "" && route.ZoneID != "" {
					if err := client.DeleteDNSRecord(ctx, route.ZoneID, route.DNSRecordID); err != nil {
						writeError(w, 500, err.Error())
						return
					}
				}
				recordID, err := client.CreateCNAME(ctx, zone.ID, body.Domain, target)
				if err != nil {
					writeError(w, 500, err.Error())
					return
				}
				route.DNSRecordID = recordID
			}
			route.ZoneID = zone.ID
		}
		// 更新字段
		if body.NewName != "" {
			route.Name = body.NewName
		}
		if body.Service != "" {
			svc, serr := validateServiceURL(body.Service)
			if serr != nil {
				writeError(w, 400, serr.Error())
				return
			}
			route.Service = svc
		} else if body.Port != "" {
			if pNum, perr := strconv.Atoi(strings.TrimSpace(body.Port)); perr != nil || pNum <= 0 || pNum > 65535 {
				writeError(w, 400, "本地端口必须是 1-65535 之间的数字")
				return
			}
			// 必须用 127.0.0.1 而非 localhost：Linux 上 localhost 优先解析为
			// ::1（IPv6 回环），而服务通常只监听 IPv4，cloudflared 连 ::1 会
			// 得到 "connection refused"，表现为 Cloudflare 502。
			route.Service = "http://127.0.0.1:" + strings.TrimSpace(body.Port)
		}
		if body.OriginRequest != nil {
			if body.OriginRequest.IsEmpty() {
				route.OriginRequest = nil
			} else {
				route.OriginRequest = body.OriginRequest
			}
		}
		if body.Domain != "" {
			route.Hostname = body.Domain
		}
		// 推送 ingress
		if body.TunnelID != "" {
			tunnel := cfg.FindTunnel(body.TunnelID)
			if tunnel != nil {
				rules, rerr := ingress.BuildRules(tunnel)
				if rerr != nil {
					writeError(w, 500, rerr.Error())
					return
				}
				if err := client.PushIngressConfig(ctx, body.TunnelID, rules); err != nil {
					writeError(w, 500, err.Error())
					return
				}
			}
		}
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		s.setCfg(cfg)
		writeOK(w, map[string]string{"status": "updated"})

	case http.MethodPost:
		var body struct {
			Name          string                      `json:"name"`
			Port          string                      `json:"port"`
			Service       string                      `json:"service"` // 可选：完整服务 URL（如 https://192.168.1.10:8006 / ssh://127.0.0.1:22 / rdp://...）
			Domain        string                      `json:"domain"`
			AuthUser      string                      `json:"auth_user"`
			AuthPass      string                      `json:"auth_pass"`
			TunnelID      string                      `json:"tunnel_id"`
			OriginRequest *config.OriginRequestConfig `json:"origin_request"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, 400, "请求格式错误")
			return
		}

		name := strings.TrimSpace(body.Name)
		port := strings.TrimSpace(body.Port)
		rawSvc := strings.TrimSpace(body.Service)
		domain := strings.TrimSpace(body.Domain)

		if name == "" || (port == "" && rawSvc == "") || domain == "" {
			writeError(w, 400, "服务名称、本地端口（或服务地址）、域名均不能为空")
			return
		}
		var svc string
		if rawSvc != "" {
			var serr error
			svc, serr = validateServiceURL(rawSvc)
			if serr != nil {
				writeError(w, 400, serr.Error())
				return
			}
		} else {
			if pNum, perr := strconv.Atoi(port); perr != nil || pNum <= 0 || pNum > 65535 {
				writeError(w, 400, "本地端口必须是 1-65535 之间的数字")
				return
			}
			svc = "http://127.0.0.1:" + port
		}

		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}

		// 查找目标隧道
		var tunnel *config.TunnelConfig
		if body.TunnelID != "" {
			tunnel = cfg.FindTunnel(body.TunnelID)
			if tunnel == nil {
				writeError(w, 400, "隧道不存在")
				return
			}
		} else {
			tunnel = cfg.EnsureActiveTunnel()
		}
		if tunnel == nil {
			writeError(w, 400, "请先创建隧道")
			return
		}

		if cfg.FindRoute(name) != nil {
			writeError(w, 400, fmt.Sprintf("路由 %s 已存在", name))
			return
		}

		if (strings.TrimSpace(body.AuthUser) == "") != (body.AuthPass == "") {
			writeError(w, 400, "认证用户名和密码必须同时填写，或同时留空")
			return
		}
		var hashedAuthPass string
		if strings.TrimSpace(body.AuthUser) != "" && body.AuthPass != "" {
			if !strings.HasPrefix(strings.ToLower(svc), "http://") && !strings.HasPrefix(strings.ToLower(svc), "https://") {
				writeError(w, 400, "非 HTTP/HTTPS 协议路由不支持本地 HTTP 鉴权代理")
				return
			}
			hashedAuthPass, err = config.HashPassword(body.AuthPass)
			if err != nil {
				writeError(w, 400, err.Error())
				return
			}
		}

		client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
		ctx := context.Background()

		zone, err := findZoneForDomain(client, ctx, domain)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}

		target := tunnel.ID + ".cfargotunnel.com"
		existingRecord, err := client.FindDNSRecord(ctx, zone.ID, domain)
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		var recordID string
		if existingRecord != "" {
			if err := client.UpdateCNAME(ctx, zone.ID, existingRecord, domain, target); err != nil {
				writeError(w, 500, err.Error())
				return
			}
			recordID = existingRecord
		} else {
			recordID, err = client.CreateCNAME(ctx, zone.ID, domain, target)
			if err != nil {
				writeError(w, 500, err.Error())
				return
			}
		}

		route := config.RouteConfig{
			Name:        name,
			Hostname:    domain,
			Service:     svc,
			ZoneID:      zone.ID,
			DNSRecordID: recordID,
		}
		if body.OriginRequest != nil && !body.OriginRequest.IsEmpty() {
			route.OriginRequest = body.OriginRequest
		}

		if strings.TrimSpace(body.AuthUser) != "" && hashedAuthPass != "" {
			route.Auth = &config.AuthProxy{
				Username:   strings.TrimSpace(body.AuthUser),
				Password:   hashedAuthPass,
				SigningKey: hex.EncodeToString(authproxy.RandomKey()),
			}
		}

		prevRoutes := append([]config.RouteConfig(nil), tunnel.Routes...)
		tunnel.Routes = append(tunnel.Routes, route)
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}

		rollbackRoute := func() {
			tunnel.Routes = prevRoutes
			_ = cfg.Save()
		}

		if route.Auth != nil {
			if _, serr := daemon.StartAuthProxies(cfg); serr != nil {
				rollbackRoute()
				writeError(w, 500, "鉴权代理启动失败: "+serr.Error())
				return
			}
			if port := route.AuthProxyPort(); port > 0 {
				if werr := authproxy.WaitReady([]int{port}, 5*time.Second); werr != nil {
					rollbackRoute()
					writeError(w, 500, "鉴权代理未就绪: "+werr.Error())
					return
				}
			}
		}

		rules, rerr := ingress.BuildRules(tunnel)
		if rerr != nil {
			rollbackRoute()
			writeError(w, 500, rerr.Error())
			return
		}
		if err := client.PushIngressConfig(ctx, tunnel.ID, rules); err != nil {
			rollbackRoute()
			writeError(w, 500, err.Error())
			return
		}

		s.setCfg(cfg)
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "route.create", Target: route.Name + " (" + route.Hostname + ")", Status: "ok"})
		logLine("路由添加: %s → %s (隧道: %s)", route.Name, route.Hostname, body.TunnelID)
		writeOK(w, map[string]interface{}{
			"name":           route.Name,
			"hostname":       route.Hostname,
			"service":        route.Service,
			"auth":           route.Auth != nil,
			"origin_request": route.OriginRequest,
		})

	case http.MethodDelete:
		name := strings.TrimPrefix(r.URL.Path, "/api/routes/")
		if name == "" {
			writeError(w, 400, "缺少路由名称")
			return
		}

		cfg, err := config.Load()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}

		// 找到并删除路由（多隧道优先）
		tunnelID, _, found, err := deleteRouteFromConfig(cfg, name)
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}

		if !found {
			writeError(w, 404, "路由不存在")
			return
		}

		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}

		// 推送 ingress（使用正确的隧道 ID）
		if tunnelID != "" {
			// 从磁盘重读配置，再走统一的 ingress 推送入口
			// （该入口会为鉴权路由换成代理端口）
			fresh, lerr := config.Load()
			if lerr != nil {
				writeError(w, 500, lerr.Error())
				return
			}
			if err := ingress.Push(context.Background(), fresh, tunnelID); err != nil {
				writeError(w, 500, err.Error())
				return
			}
		}

		s.setCfg(cfg)
		writeOK(w, map[string]string{"status": "deleted"})

	default:
		writeError(w, 405, "method not allowed")
	}
}

func findZoneForDomain(client *cfapi.Client, ctx context.Context, domain string) (*cfapi.ZoneInfo, error) {
	zoneList, err := client.ListZones(ctx)
	if err != nil {
		return nil, fmt.Errorf("获取域名列表失败: %w", err)
	}
	norm := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	var best *cfapi.ZoneInfo
	for _, z := range zoneList {
		zName := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(z.Name)), ".")
		if norm == zName || strings.HasSuffix(norm, "."+zName) {
			if best == nil || len(zName) > len(best.Name) {
				best = &cfapi.ZoneInfo{ID: z.ID, Name: z.Name}
			}
		}
	}
	if best != nil {
		return best, nil
	}
	return nil, fmt.Errorf("未找到域名 %s 对应的 Zone，请确认域名已添加到 Cloudflare", domain)
}

// ========== Zones 列表 ==========

func (s *Server) handleZones(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if cfg.Auth.APIToken == "" {
		writeError(w, 400, "请先配置 API Token")
		return
	}

	client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	zones, err := client.ListZones(ctx)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}

	result := make([]map[string]string, 0, len(zones))
	for _, z := range zones {
		result = append(result, map[string]string{
			"id":   z.ID,
			"name": z.Name,
		})
	}
	writeOK(w, result)
}

// deleteRouteFromConfig 从配置中删除路由（支持多隧道和单隧道）
// 同时清理 DNS 记录
// 返回: 隧道ID, 剩余路由列表, 是否找到
func deleteRouteFromConfig(cfg *config.Config, name string) (tunnelID string, remaining []config.RouteConfig, found bool, err error) {
	client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
	// 遍历多隧道
	for i := range cfg.Tunnels {
		for j := range cfg.Tunnels[i].Routes {
			if cfg.Tunnels[i].Routes[j].Name == name {
				r := cfg.Tunnels[i].Routes[j]
				if r.DNSRecordID != "" && r.ZoneID != "" {
					if err := client.DeleteDNSRecord(context.Background(), r.ZoneID, r.DNSRecordID); err != nil && !cfapi.IsDNSRecordNotFound(err) {
						return "", nil, false, err
					}
				}
				cfg.Tunnels[i].Routes = append(cfg.Tunnels[i].Routes[:j], cfg.Tunnels[i].Routes[j+1:]...)
				return cfg.Tunnels[i].ID, cfg.Tunnels[i].Routes, true, nil
			}
		}
	}
	// 向后兼容单隧道
	r := cfg.FindRoute(name)
	if r == nil {
		return "", nil, false, nil
	}
	if r.DNSRecordID != "" && r.ZoneID != "" {
		if err := client.DeleteDNSRecord(context.Background(), r.ZoneID, r.DNSRecordID); err != nil && !cfapi.IsDNSRecordNotFound(err) {
			return "", nil, false, err
		}
	}
	cfg.RemoveRoute(name)
	return cfg.Tunnel.ID, cfg.Routes, true, nil
}

// ========== 批量路由导入 ==========

func (s *Server) handleRoutesBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	var body struct {
		TunnelID string                   `json:"tunnel_id"`
		Routes   []map[string]interface{} `json:"routes"`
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
	var tunnel *config.TunnelConfig
	if body.TunnelID != "" {
		tunnel = cfg.FindTunnel(body.TunnelID)
	} else if len(cfg.Tunnels) > 0 {
		tunnel = &cfg.Tunnels[0]
	}
	if tunnel == nil {
		writeError(w, 400, "请先创建隧道")
		return
	}
	client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
	ctx := context.Background()
	added := 0
	failed := 0
	for _, rr := range body.Routes {
		name, _ := rr["name"].(string)
		port, _ := rr["port"].(string)
		domain, _ := rr["domain"].(string)
		if name == "" || port == "" || domain == "" {
			failed++
			continue
		}
		if cfg.FindRoute(name) != nil {
			failed++
			continue
		}
		zone, err := findZoneForDomain(client, ctx, domain)
		if err != nil {
			failed++
			continue
		}
		target := tunnel.ID + ".cfargotunnel.com"
		recordID, err := client.CreateCNAME(ctx, zone.ID, domain, target)
		if err != nil {
			failed++
			continue
		}
		tunnel.Routes = append(tunnel.Routes, config.RouteConfig{
			// 127.0.0.1 而非 localhost，原因同上（::1 回环导致 502）
			Name: name, Hostname: domain, Service: "http://127.0.0.1:" + port,
			ZoneID: zone.ID, DNSRecordID: recordID,
		})
		added++
	}
	if err := cfg.Save(); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	// 推送 ingress
	rules, rerr := ingress.BuildRules(tunnel)
	if rerr != nil {
		writeError(w, 500, rerr.Error())
		return
	}
	if err := client.PushIngressConfig(ctx, tunnel.ID, rules); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	s.setCfg(cfg)
	writeOK(w, map[string]interface{}{"added": added, "failed": failed})
}
