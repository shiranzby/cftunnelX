package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shiranzby/cftunnelX/internal/audit"
	"github.com/shiranzby/cftunnelX/internal/config"
)

type webLoginAttempt struct {
	count   int
	resetAt time.Time
}

var (
	webLoginMu       sync.Mutex
	webLoginAttempts = make(map[string]*webLoginAttempt)
)

func allowWebLogin(key string) bool {
	now := time.Now()
	webLoginMu.Lock()
	defer webLoginMu.Unlock()
	if len(webLoginAttempts) > 1024 {
		for k, a := range webLoginAttempts {
			if now.After(a.resetAt) {
				delete(webLoginAttempts, k)
			}
		}
		if len(webLoginAttempts) > 1024 {
			webLoginAttempts = make(map[string]*webLoginAttempt)
		}
	}
	a, ok := webLoginAttempts[key]
	if !ok || now.After(a.resetAt) {
		return true
	}
	return a.count < 10
}

func recordWebLoginFailure(key string) {
	now := time.Now()
	webLoginMu.Lock()
	defer webLoginMu.Unlock()
	a, ok := webLoginAttempts[key]
	if !ok || now.After(a.resetAt) {
		webLoginAttempts[key] = &webLoginAttempt{count: 1, resetAt: now.Add(5 * time.Minute)}
		return
	}
	a.count++
}

func clearWebLoginFailures(key string) {
	webLoginMu.Lock()
	delete(webLoginAttempts, key)
	webLoginMu.Unlock()
}

func webClientKey(r *http.Request) string {
	if ip := effectiveClientIP(r); ip != nil {
		return ip.String()
	}
	return r.RemoteAddr
}

func constantTimeEqualStr(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// isCrossSiteMutation 拦截跨站写请求（防浏览器 CSRF 攻击本机或局域网面板）。
//
// 浏览器从外部恶意网页向 127.0.0.1:7860 发起 no-cors POST 时会带上：
//   - Sec-Fetch-Site: cross-site
//   - Origin: https://evil.example（与 r.Host 不一致）
//   - Content-Type: text/plain / application/x-www-form-urlencoded（CORS 简单请求）
// 拦截上述特征即可彻底阻断浏览器 drive-by CSRF，同时不影响同源前端与本机 curl/CLI。
func isCrossSiteMutation(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs == "cross-site" {
		return true
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if strings.EqualFold(origin, "null") {
			return true
		}
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return true
		}
	}
	// 非登录 API 拒绝浏览器 CORS-safelisted 的纯文本/表单写请求，防止绕过预检
	if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/session" {
		ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		if semi := strings.IndexByte(ct, ';'); semi >= 0 {
			ct = strings.TrimSpace(ct[:semi])
		}
		if ct == "text/plain" || ct == "application/x-www-form-urlencoded" || ct == "multipart/form-data" {
			return true
		}
	}
	return false
}

// isLocalRequest 判断请求是否来自本机浏览器。
//
// 安全模型（重要）：
//   - 先看 TCP 连接的真实来源地址。非回环连接一律视为远程，代理头在此完全不可信，
//     否则外部攻击者只需伪造 X-Forwarded-For: 127.0.0.1 即可绕过认证。
//   - 连接确实来自回环时，仍可能是 cloudflared 隧道转发的流量（cloudflared 在本机，
//     因此 RemoteAddr 也是回环）。此时若携带 Cloudflare/代理来源头，说明请求来自
//     隧道之外，必须按远程处理。
func isLocalRequest(r *http.Request) bool {
	if !isLoopbackRemote(r.RemoteAddr) {
		return false
	}
	return forwardedClientHost(r) == ""
}

// isLoopbackRemote 判断 TCP 对端地址是否为回环地址。
func isLoopbackRemote(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// forwardedClientHost 返回代理头中声明的真实客户端地址（无则返回空串）。
// 仅用于识别"经隧道转发"的流量，不再用于判定请求是否本地。
func forwardedClientHost(r *http.Request) string {
	for _, name := range []string{"CF-Connecting-IP", "X-Real-IP", "X-Forwarded-For"} {
		v := strings.TrimSpace(r.Header.Get(name))
		if v == "" {
			continue
		}
		if name == "X-Forwarded-For" {
			v = strings.TrimSpace(strings.Split(v, ",")[0])
		}
		if v != "" {
			return strings.Trim(v, "[]")
		}
	}
	return ""
}

// noAuthPaths 不需要认证的资源/探测路径。所有修改配置的接口（含 /api/port、/api/theme）必须受认证保护。
var noAuthPaths = map[string]bool{
	"/api/version":     true,
	"/assets/logo.png": true,
}

// isNoAuthPath 检查路径是否在免认证白名单中
func isNoAuthPath(path string) bool {
	// 精确匹配
	if noAuthPaths[path] {
		return true
	}
	// 前缀匹配（如 /api/config/test）
	for p := range noAuthPaths {
		if strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// authMiddleware 对非本地请求实施访问控制。
//
// 策略（兼顾安全与可用性）：
//  1. 本机浏览器：直接放行。
//  2. 已配置管理账号密码：所有非本地请求强制 Basic Auth。
//  3. 未配置账号密码且开启了远程访问：一律拒绝。否则等于把带终端执行能力的
//     接口暴露到公网（远程链路必须配凭据）。
//  4. 未配置账号密码且未开启远程访问：仅放行私有网段来源。
//     OpenWrt / 服务器是 headless 环境，管理面板需要从局域网打开，
//     因此不能像桌面端那样只认回环；但公网来源仍然拒绝。
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isCrossSiteMutation(r) {
			writeError(w, http.StatusForbidden, "禁止跨站写请求")
			return
		}
		// 登录端点提前处理，确保本机与远程均可用（本机不会落入 404）
		if r.URL.Path == "/api/session" {
			s.handleSession(w, r)
			return
		}
		if isLocalRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		// 非敏感的探测路径与静态资源放行
		if isNoAuthPath(r.URL.Path) ||
			strings.HasPrefix(r.URL.Path, "/static/") ||
			strings.HasPrefix(r.URL.Path, "/assets/") {
			next.ServeHTTP(w, r)
			return
		}
		cfg, err := config.Load()
		if err != nil || cfg == nil {
			denyUnauthorized(w, r, "读取配置失败")
			return
		}
		if hasWebCredentials(cfg) {
			// 已登录的会话直接放行。
			// 这一支专门支撑浏览器发起的导航请求（跳转、地址栏回车、刷新），
			// 它们不会携带 Authorization 头，只能靠会话 Cookie 识别。
			if requestHasValidSession(r, cfg.WebUI.Username, cfg.WebUI.Password) {
				next.ServeHTTP(w, r)
				return
			}
			user, pass, ok := r.BasicAuth()
			if ok {
				ckey := webClientKey(r)
				if !allowWebLogin(ckey) {
					w.Header().Set("Retry-After", "300")
					writeError(w, http.StatusTooManyRequests, "尝试次数过多，请稍后再试")
					return
				}
				if constantTimeEqualStr(user, cfg.WebUI.Username) &&
					config.VerifyPassword(cfg.WebUI.Password, pass) {
					clearWebLoginFailures(ckey)
					audit.Record(audit.Entry{IP: ckey, User: user, Action: "auth.basic_login", Status: "ok"})
					// 页面导航场景：直接签发会话，避免登录后跳转又要求认证
					if !strings.HasPrefix(r.URL.Path, "/api/") {
						setSessionCookie(w, r, createSession(cfg.WebUI.Username, cfg.WebUI.Password))
					}
					next.ServeHTTP(w, r)
					return
				}
				recordWebLoginFailure(ckey)
				audit.Record(audit.Entry{IP: ckey, User: user, Action: "auth.basic_login", Status: "denied", Detail: "invalid credentials"})
				// 带了凭据但校验不通过：明确提示错误
				denyUnauthorized(w, r, "账号或密码不正确")
				return
			}
			// 完全没有凭据：属正常状态（首次访问，或会话已过期）。
			// 不传错误文案，否则用户还没输入任何东西就先看到"认证失败"。
			denyUnauthorized(w, r, "")
			return
		}
		// 认证已关闭：作废所有历史会话，避免用户清空账号密码后
		// 浏览器仍凭旧 Cookie 免登录进入。
		invalidateSessionsFor("")
		clearSessionCookie(w)
		// 凭据只配了一半：属于配置错误，明确拒绝而不是静默放行。
		// 旧行为下"只填密码不填用户名"会让远程请求落到免认证分支，
		// 用户以为有密码保护，实际谁都能进。
		if (strings.TrimSpace(cfg.WebUI.Username) == "") != (strings.TrimSpace(cfg.WebUI.Password) == "") {
			denyUnauthorized(w, r,
				"管理用户名与密码只设置了一项，认证不会生效。请同时填写两者，或同时清空以关闭认证")
			return
		}
		if cfg.WebUI.RemoteEnabled {
			denyUnauthorized(w, r, "已开启远程访问但未配置管理账号密码，请先在设置中配置账号密码")
			return
		}
		if isPrivateClient(r) {
			next.ServeHTTP(w, r)
			return
		}
		denyUnauthorized(w, r, "来源不在内网且未配置管理账号密码")
	})
}

// hasWebCredentials 判断是否已配置完整的 Web 管理账号密码。
func hasWebCredentials(cfg *config.Config) bool {
	return cfg != nil &&
		strings.TrimSpace(cfg.WebUI.Username) != "" &&
		strings.TrimSpace(cfg.WebUI.Password) != ""
}

// effectiveClientIP 返回用于访问控制的客户端 IP。
// 隧道流量（回环连接 + 代理头）取代理头声明的真实客户端地址；
// 若携带了代理头但无法解析为合法 IP，直接返回 nil（fail-closed，绝不回退到回环地址）。
func effectiveClientIP(r *http.Request) net.IP {
	if isLoopbackRemote(r.RemoteAddr) {
		if h := forwardedClientHost(r); h != "" {
			if host, _, err := net.SplitHostPort(h); err == nil {
				h = host
			}
			return net.ParseIP(strings.Trim(h, "[]"))
		}
	}
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return net.ParseIP(strings.Trim(host, "[]"))
}

// isPrivateClient 判断客户端是否位于本机或私有网段。
func isPrivateClient(r *http.Request) bool {
	ip := effectiveClientIP(r)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// denyUnauthorized 统一输出 401。
//
// API 请求返回 JSON；页面请求返回自绘登录页（login_page.go），
// 刻意不再设置 WWW-Authenticate: Basic —— 那会触发浏览器内置弹窗，
// 无法适配站点主题、无法展示品牌信息，在 Safari 上表现割裂。
func denyUnauthorized(w http.ResponseWriter, r *http.Request, reason string) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": reason})
		return
	}
	renderLoginPage(w, reason)
}

// handleSession 接收登录表单，校验通过后签发会话 Cookie。
//
// 为什么需要它：去掉 WWW-Authenticate 后浏览器不再自动保存凭据，
// 而登录页跳转主页属于导航请求，不会携带 Authorization 头。
// 用 Cookie 承载会话状态，导航与 fetch 才能同时通过认证。
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
			revokeSessionToken(c.Value)
		}
		clearSessionCookie(w)
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "auth.logout", Status: "ok"})
		writeOK(w, map[string]string{"status": "logged_out"})
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	ckey := webClientKey(r)
	if !allowWebLogin(ckey) {
		w.Header().Set("Retry-After", "300")
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			renderLoginPage(w, "尝试次数过多，请稍后再试")
			return
		}
		writeError(w, http.StatusTooManyRequests, "尝试次数过多，请稍后再试")
		return
	}
	cfg, err := config.Load()
	if err != nil || cfg == nil || !hasWebCredentials(cfg) {
		writeError(w, 400, "未配置管理账号密码")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		writeError(w, 400, "请求格式错误")
		return
	}
	user := r.PostFormValue("username")
	pass := r.PostFormValue("password")
	// 本机来源同样允许登录，便于本地调试
	if !constantTimeEqualStr(user, cfg.WebUI.Username) ||
		!config.VerifyPassword(cfg.WebUI.Password, pass) {
		recordWebLoginFailure(ckey)
		audit.Record(audit.Entry{IP: ckey, User: user, Action: "auth.login", Status: "denied", Detail: "invalid credentials"})
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			renderLoginPage(w, "账号或密码不正确")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "账号或密码不正确"})
		return
	}
	clearWebLoginFailures(ckey)
	audit.Record(audit.Entry{IP: ckey, User: user, Action: "auth.login", Status: "ok"})
	setSessionCookie(w, r, createSession(cfg.WebUI.Username, cfg.WebUI.Password))
	// 登录页是普通表单提交（action=/api/session），浏览器导航到本端点后
	// 期望看到页面而不是 JSON。用 303 重定向回主页，
	// 否则用户会停留在一段裸 JSON 上，以为登录失败。
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	// 供 XHR 调用的 JSON 响应
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
