package authproxy

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shiranzby/cftunnelX/internal/config"
)

//go:embed login.html
var loginHTML []byte

const cookieName = "__cftunnel_auth"
const loginPath = "/___auth/login"

// RandomKey 生成 32 字节随机签名密钥
func RandomKey() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(fmt.Sprintf("authproxy: crypto/rand.Read failed: %v", err))
	}
	return key
}

// Config 鉴权代理配置
type Config struct {
	Username       string
	Password       string // 支持 bcrypt 哈希或旧明文
	TargetPort     string
	TargetURL      string // 可选：完整上游 URL（如 https://192.168.1.50:8080）；为空时回退 http://127.0.0.1:<TargetPort>
	NoTLSVerify    bool   // 上游为自签名 HTTPS 时跳过证书校验
	HTTPHostHeader string // 可选：转发至上游时覆盖 Host 请求头
	SigningKey     []byte
	CookieTTL      time.Duration
}

type loginAttempt struct {
	count   int
	resetAt time.Time
}

// Proxy 鉴权反向代理
type Proxy struct {
	cfg        Config
	signingKey []byte
	listener   net.Listener
	server     *http.Server
	reverse    *httputil.ReverseProxy
	port       int // 实际监听端口，创建时确定，供探活端点回报

	limitMu  sync.Mutex
	attempts map[string]*loginAttempt
}

// New 创建鉴权代理实例，自动探测可用端口（从 target+1 起）。
//
// 注意：仅适用于"代理生命周期与当前进程一致"的场景（如免域名模式）。
// 需要把端口写进远端 ingress 时，必须用 NewOnPort 精确绑定——见其说明。
func New(cfg Config) (*Proxy, error) {
	port, err := strconv.Atoi(strings.TrimSpace(cfg.TargetPort))
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("鉴权代理目标端口无效: %q", cfg.TargetPort)
	}
	start := port + 1
	if start > 65535 {
		start = 10000
	}
	ln, err := FindAvailableListener(start)
	if err != nil {
		return nil, err
	}
	p, err := build(cfg, ln)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	return p, nil
}

// NewOnPort 在指定端口创建鉴权代理；端口被占用时返回错误。
//
// 🔴 需要远端 ingress 指向该代理时必须用这个函数。
// 因为 ingress 里写的是固定端口号，一旦代理实际监听端口与它不一致，
// 轻则 502，重则 ingress 仍指向源站而认证被完全绕过。
// 因此这里精确绑定、冲突即报错，而不是"就近找一个可用端口"。
func NewOnPort(cfg Config, port int) (*Proxy, error) {
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("鉴权代理端口无效: %d", port)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return nil, fmt.Errorf("鉴权代理端口 %d 无法监听: %w", port, err)
	}
	p, err := build(cfg, ln)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	return p, nil
}

func resolveTargetURL(cfg Config) (*url.URL, error) {
	raw := strings.TrimSpace(cfg.TargetURL)
	if raw == "" {
		portStr := strings.TrimSpace(cfg.TargetPort)
		if portNum, err := strconv.Atoi(portStr); err != nil || portNum <= 0 || portNum > 65535 {
			return nil, fmt.Errorf("鉴权代理目标端口无效: %q", cfg.TargetPort)
		}
		raw = "http://127.0.0.1:" + portStr
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("鉴权代理目标地址无效: %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("鉴权代理仅支持 http/https 上游，不支持 %q", u.Scheme)
	}
	return u, nil
}

func deriveEffectiveKey(base []byte, username, password string) []byte {
	if len(base) == 0 {
		base = RandomKey()
	}
	mac := hmac.New(sha256.New, base)
	mac.Write([]byte("cftunnelx-authproxy-v2\x00"))
	mac.Write([]byte(username))
	mac.Write([]byte{0})
	mac.Write([]byte(password))
	return mac.Sum(nil)
}

func build(cfg Config, ln net.Listener) (*Proxy, error) {
	target, err := resolveTargetURL(cfg)
	if err != nil {
		return nil, err
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	if cfg.NoTLSVerify {
		baseTr, ok := http.DefaultTransport.(*http.Transport)
		if ok {
			tr := baseTr.Clone()
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // #nosec G402 -- explicit user origin_request.no_tls_verify
			rp.Transport = tr
		}
	}
	if hostHdr := strings.TrimSpace(cfg.HTTPHostHeader); hostHdr != "" {
		origDirector := rp.Director
		rp.Director = func(req *http.Request) {
			origDirector(req)
			req.Host = hostHdr
		}
	}

	if cfg.CookieTTL <= 0 {
		cfg.CookieTTL = 24 * time.Hour
	}

	p := &Proxy{
		cfg:        cfg,
		signingKey: deriveEffectiveKey(cfg.SigningKey, cfg.Username, cfg.Password),
		listener:   ln,
		reverse:    rp,
		port:       ln.Addr().(*net.TCPAddr).Port,
		attempts:   make(map[string]*loginAttempt),
	}
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	return p, nil
}

// ListenPort 返回代理实际监听的端口
func (p *Proxy) ListenPort() int {
	return p.port
}

// Start 非阻塞启动代理
func (p *Proxy) Start() error {
	go p.server.Serve(p.listener)
	return nil
}

// Stop 优雅关闭代理
func (p *Proxy) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.server.Shutdown(ctx); err != nil {
		_ = p.server.Close()
		return err
	}
	return nil
}

// ServeHTTP 核心路由逻辑
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 探活端点：仅响应本机直连探活，拒绝经 Cloudflare / 反向代理转发的公网探测。
	//
	// 必须放在鉴权判断之前 —— 调用方（启动流程、ingress 推送前校验）用它
	// 判断"这个端口上是不是我们的代理"，若要求先登录就无法用它做健康检查。
	// 响应里不含任何凭据，只回报服务身份与端口。
	if r.URL.Path == HealthPath {
		if r.Header.Get("CF-Connecting-IP") != "" || r.Header.Get("Cf-Ray") != "" || r.Header.Get("X-Forwarded-For") != "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(ProxyHeader, "authproxy")
		fmt.Fprintf(w, `{"service":"cftunnelx-authproxy","port":%d}`, p.port)
		return
	}

	// 登录表单提交
	if r.Method == http.MethodPost && r.URL.Path == loginPath {
		p.handleLogin(w, r)
		return
	}

	// 检查 Cookie 鉴权（包括 WebSocket 握手请求，防止通过伪造 Upgrade: websocket 绕过认证）
	if p.checkAuth(r) {
		p.reverse.ServeHTTP(w, r)
		return
	}

	// 未认证，返回登录页（禁止缓存与点击劫持）
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	w.Write(loginHTML)
}

func clientKey(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

func (p *Proxy) allowLoginAttempt(key string) bool {
	now := time.Now()
	p.limitMu.Lock()
	defer p.limitMu.Unlock()

	if len(p.attempts) > 1024 {
		for k, a := range p.attempts {
			if now.After(a.resetAt) {
				delete(p.attempts, k)
			}
		}
		if len(p.attempts) > 1024 {
			p.attempts = make(map[string]*loginAttempt)
		}
	}
	a, ok := p.attempts[key]
	if !ok || now.After(a.resetAt) {
		return true
	}
	return a.count < 10
}

func (p *Proxy) recordLoginFailure(key string) {
	now := time.Now()
	p.limitMu.Lock()
	defer p.limitMu.Unlock()

	a, ok := p.attempts[key]
	if !ok || now.After(a.resetAt) {
		p.attempts[key] = &loginAttempt{count: 1, resetAt: now.Add(5 * time.Minute)}
		return
	}
	a.count++
}

func (p *Proxy) clearLoginFailures(key string) {
	p.limitMu.Lock()
	delete(p.attempts, key)
	p.limitMu.Unlock()
}

func constantTimeStringEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// handleLogin 处理登录表单提交
func (p *Proxy) handleLogin(w http.ResponseWriter, r *http.Request) {
	ckey := clientKey(r)
	if !p.allowLoginAttempt(ckey) {
		w.Header().Set("Retry-After", "300")
		http.Error(w, "尝试次数过多，请稍后再试", http.StatusTooManyRequests)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "请求体无效", http.StatusBadRequest)
		return
	}
	username := r.FormValue("username")
	password := r.FormValue("password")

	userOK := constantTimeStringEqual(username, p.cfg.Username)
	passOK := config.VerifyPassword(p.cfg.Password, password)
	if !userOK || !passOK {
		p.recordLoginFailure(ckey)
		http.Redirect(w, r, "/?error=1", http.StatusSeeOther)
		return
	}
	p.clearLoginFailures(ckey)

	// 签发 Cookie：用户名走 base64url 编码，兼容中文及特殊字符
	expiry := time.Now().Add(p.cfg.CookieTTL).Unix()
	encodedUser := base64.RawURLEncoding.EncodeToString([]byte(username))
	payload := fmt.Sprintf("%s:%x", encodedUser, expiry)
	sig := signPayload(p.signingKey, payload)
	value := payload + "." + sig

	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   int(p.cfg.CookieTTL.Seconds()),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// checkAuth 校验请求中的鉴权 Cookie
func (p *Proxy) checkAuth(r *http.Request) bool {
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}

	// 格式：base64url(username):expiry_hex.hmac_hex
	dotIdx := strings.LastIndex(cookie.Value, ".")
	if dotIdx < 0 {
		return false
	}
	payload := cookie.Value[:dotIdx]
	sigHex := cookie.Value[dotIdx+1:]

	gotSig, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	expectedSig := signPayloadBytes(p.signingKey, payload)
	if !hmac.Equal(expectedSig, gotSig) {
		return false
	}

	// 验证用户名与过期时间
	colonIdx := strings.LastIndex(payload, ":")
	if colonIdx < 0 {
		return false
	}
	userBytes, err := base64.RawURLEncoding.DecodeString(payload[:colonIdx])
	if err != nil || !constantTimeStringEqual(string(userBytes), p.cfg.Username) {
		return false
	}
	expiryHex := payload[colonIdx+1:]
	expiry, err := strconv.ParseInt(expiryHex, 16, 64)
	if err != nil {
		return false
	}
	return time.Now().Unix() < expiry
}

// signPayloadBytes 使用 HMAC-SHA256 签名并返回原始字节
func signPayloadBytes(key []byte, payload string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))
	return mac.Sum(nil)
}

// signPayload 使用 HMAC-SHA256 签名
func signPayload(key []byte, payload string) string {
	return hex.EncodeToString(signPayloadBytes(key, payload))
}
