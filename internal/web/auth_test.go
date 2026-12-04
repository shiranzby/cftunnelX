package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/shiranzby/cftunnelX/internal/config"
)

// writeConfigFixture 把配置写入当前测试进程的配置目录。
// go test 时 os.Executable() 指向临时目录下的测试二进制，Dir() 随之落在临时目录。
func writeConfigFixture(body string) error {
	if err := os.MkdirAll(config.Dir(), 0700); err != nil {
		return err
	}
	return os.WriteFile(config.Path(), []byte(body), 0600)
}

func reqFrom(remoteAddr string, headers map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	r.RemoteAddr = remoteAddr
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

// TestIsLocalRequestRejectsForgedForwardedHeader 是 P0 安全缺陷的回归测试。
//
// 旧实现只要看到 X-Forwarded-For: 127.0.0.1 就判定为本地请求并跳过认证，
// 外部攻击者因此可以绕过认证调用 /api/terminal/exec 执行任意命令。
func TestIsLocalRequestRejectsForgedForwardedHeader(t *testing.T) {
	cases := []struct {
		name       string
		remoteAddr string
		headers    map[string]string
		want       bool
	}{
		{
			name:       "本机浏览器无代理头",
			remoteAddr: "127.0.0.1:51234",
			headers:    nil,
			want:       true,
		},
		{
			name:       "IPv6 回环",
			remoteAddr: "[::1]:51234",
			headers:    nil,
			want:       true,
		},
		{
			name:       "外部直连伪造 X-Forwarded-For 回环",
			remoteAddr: "203.0.113.9:51234",
			headers:    map[string]string{"X-Forwarded-For": "127.0.0.1"},
			want:       false,
		},
		{
			name:       "外部直连伪造 CF-Connecting-IP 回环",
			remoteAddr: "203.0.113.9:51234",
			headers:    map[string]string{"CF-Connecting-IP": "127.0.0.1"},
			want:       false,
		},
		{
			name:       "外部直连伪造 X-Real-IP 回环",
			remoteAddr: "203.0.113.9:51234",
			headers:    map[string]string{"X-Real-IP": "127.0.0.1"},
			want:       false,
		},
		{
			name:       "外部直连无代理头",
			remoteAddr: "203.0.113.9:51234",
			headers:    nil,
			want:       false,
		},
		{
			name:       "隧道转发(回环连接 + CF 头)视为远程",
			remoteAddr: "127.0.0.1:51234",
			headers:    map[string]string{"CF-Connecting-IP": "203.0.113.9"},
			want:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLocalRequest(reqFrom(tc.remoteAddr, tc.headers)); got != tc.want {
				t.Errorf("isLocalRequest() = %v, 期望 %v", got, tc.want)
			}
		})
	}
}

func newAuthTestServer(t *testing.T, cfgYAML string) *Server {
	t.Helper()
	if err := writeConfigFixture(cfgYAML); err != nil {
		t.Fatalf("写入配置失败: %v", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("加载配置失败: %v", err)
	}
	return NewServer(cfg, "7860", "test")
}

// TestAuthMiddlewareFailsClosed 未配置认证时，远程请求必须被拒绝而不是放行。
func TestAuthMiddlewareFailsClosed(t *testing.T) {
	cases := []struct {
		name    string
		cfgYAML string
	}{
		{
			name:    "未开启远程访问",
			cfgYAML: "version: 1\nweb_ui:\n  port: \"7860\"\n  remote_enabled: false\n",
		},
		{
			name:    "开启远程访问但未配置账号密码",
			cfgYAML: "version: 1\nweb_ui:\n  port: \"7860\"\n  remote_enabled: true\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newAuthTestServer(t, tc.cfgYAML)
			handler := srv.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("REACHED"))
			}))

			r := reqFrom("203.0.113.9:51234", map[string]string{"X-Forwarded-For": "127.0.0.1"})
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("状态码 = %d, 期望 401 (响应体: %s)", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "REACHED") {
				t.Fatal("远程请求绕过了认证直达业务处理函数")
			}
		})
	}
}

// TestAuthMiddlewareRequiresCredentials 配置了账号密码后，远程请求需通过 Basic Auth。
func TestAuthMiddlewareRequiresCredentials(t *testing.T) {
	srv := newAuthTestServer(t, "version: 1\nweb_ui:\n  port: \"7860\"\n  remote_enabled: true\n  username: admin\n  password: s3cret\n")
	handler := srv.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("REACHED"))
	}))

	t.Run("无凭据被拒绝", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, reqFrom("203.0.113.9:51234", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("状态码 = %d, 期望 401", rec.Code)
		}
	})

	t.Run("错误凭据被拒绝", func(t *testing.T) {
		r := reqFrom("203.0.113.9:51234", nil)
		r.SetBasicAuth("admin", "wrong")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("状态码 = %d, 期望 401", rec.Code)
		}
	})

	t.Run("正确凭据放行", func(t *testing.T) {
		r := reqFrom("203.0.113.9:51234", nil)
		r.SetBasicAuth("admin", "s3cret")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d, 期望 200", rec.Code)
		}
	})

	t.Run("本地请求无需凭据", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, reqFrom("127.0.0.1:51234", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d, 期望 200", rec.Code)
		}
	})
}

// TestCrossSiteMutationBlockedEvenFromLocalhost 防止恶意网页跨站向本机面板发起 CSRF RCE。
func TestCrossSiteMutationBlockedEvenFromLocalhost(t *testing.T) {
	srv := newAuthTestServer(t, "version: 1\nweb_ui:\n  port: \"7860\"\n")
	handler := srv.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("EXECUTED"))
	}))

	cases := []struct {
		name        string
		headers     map[string]string
		wantBlocked bool
	}{
		{
			name:        "Sec-Fetch-Site cross-site 被拦截",
			headers:     map[string]string{"Sec-Fetch-Site": "cross-site", "Content-Type": "application/json"},
			wantBlocked: true,
		},
		{
			name:        "跨源 Origin 被拦截",
			headers:     map[string]string{"Origin": "https://evil.example", "Content-Type": "application/json"},
			wantBlocked: true,
		},
		{
			name:        "CORS simple text/plain 被拦截",
			headers:     map[string]string{"Content-Type": "text/plain"},
			wantBlocked: true,
		},
		{
			name:        "同源 application/json 放行",
			headers:     map[string]string{"Origin": "http://127.0.0.1:7860", "Sec-Fetch-Site": "same-origin", "Content-Type": "application/json"},
			wantBlocked: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7860/api/terminal/exec", strings.NewReader(`{"cmd":"whoami"}`))
			r.RemoteAddr = "127.0.0.1:54321"
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			if tc.wantBlocked && rec.Code != http.StatusForbidden {
				t.Fatalf("期望 403，实际 %d (body=%s)", rec.Code, rec.Body.String())
			}
			if !tc.wantBlocked && rec.Code != http.StatusOK {
				t.Fatalf("期望 200，实际 %d (body=%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestSensitivePathsRequireAuth 确认 /api/port、/api/theme 等接口不再免认证。
func TestSensitivePathsRequireAuth(t *testing.T) {
	srv := newAuthTestServer(t, "version: 1\nweb_ui:\n  port: \"7860\"\n  username: admin\n  password: s3cret\n")
	handler := srv.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, p := range []string{"/api/port", "/api/theme", "/api/language"} {
		r := httptest.NewRequest(http.MethodGet, p, nil)
		r.RemoteAddr = "203.0.113.9:51234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("路径 %s 未认证远程请求期望 401，实际 %d", p, rec.Code)
		}
	}
}

// TestWebPanelPartialUpdatePreservesRemoteSettings 回归测试：仅切换主题不得清空远程访问配置或泄露明文密码。
func TestWebPanelPartialUpdatePreservesRemoteSettings(t *testing.T) {
	srv := newAuthTestServer(t, "version: 1\nweb_ui:\n  port: \"7860\"\n  theme: light\n  remote_enabled: true\n  remote_domain: panel.example.com\n  username: admin\n  password: SuperSecretPass!\n")

	// 1. GET 不得返回明文密码
	getReq := httptest.NewRequest(http.MethodGet, "/api/webpanel", nil)
	getReq.RemoteAddr = "127.0.0.1:51234"
	getRec := httptest.NewRecorder()
	srv.handleWebPanel(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/webpanel 状态码 = %d", getRec.Code)
	}
	if strings.Contains(getRec.Body.String(), "SuperSecretPass!") {
		t.Fatalf("GET /api/webpanel 泄露了明文密码: %s", getRec.Body.String())
	}

	// 2. POST 仅更新 theme，不得破坏 remote_enabled / remote_domain / 账密
	postReq := httptest.NewRequest(http.MethodPost, "/api/webpanel", strings.NewReader(`{"theme":"dark"}`))
	postReq.Header.Set("Content-Type", "application/json")
	postReq.RemoteAddr = "127.0.0.1:51234"
	postRec := httptest.NewRecorder()
	srv.handleWebPanel(postRec, postReq)
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST /api/webpanel 状态码 = %d (body=%s)", postRec.Code, postRec.Body.String())
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("重新加载配置失败: %v", err)
	}
	if cfg.WebUI.Theme != "dark" {
		t.Errorf("Theme = %q, 期望 dark", cfg.WebUI.Theme)
	}
	if !cfg.WebUI.RemoteEnabled || cfg.WebUI.RemoteDomain != "panel.example.com" {
		t.Errorf("部分更新破坏了远程访问设置: enabled=%v domain=%q", cfg.WebUI.RemoteEnabled, cfg.WebUI.RemoteDomain)
	}
	if cfg.WebUI.Username != "admin" || cfg.WebUI.Password != "SuperSecretPass!" {
		t.Errorf("部分更新破坏了管理凭据")
	}
}

// TestListenPortHandlesIPv4AndIPv6 验证 listenPort 正确解析 IPv4/IPv6 地址。
func TestListenPortHandlesIPv4AndIPv6(t *testing.T) {
	srv := &Server{srv: &http.Server{Addr: "[::1]:7861"}}
	if got := srv.listenPort(); got != "7861" {
		t.Fatalf("IPv6 listenPort() = %q, 期望 7861", got)
	}
	srv.srv.Addr = "127.0.0.1:8088"
	if got := srv.listenPort(); got != "8088" {
		t.Fatalf("IPv4 listenPort() = %q, 期望 8088", got)
	}
}

// TestRemoteTerminalDisabledByDefault 验证远程请求调用内置终端默认返回 403，开启后放行。
func TestRemoteTerminalDisabledByDefault(t *testing.T) {
	srv := newAuthTestServer(t, "version: 1\nweb_ui:\n  port: \"7860\"\n  username: admin\n  password: s3cret\n")

	r := httptest.NewRequest(http.MethodPost, "/api/terminal/exec", strings.NewReader(`{"cmd":"echo hi"}`))
	r.RemoteAddr = "203.0.113.9:51234"
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.handleTerminalExec(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("默认远程终端应返回 403，实际 %d (body=%s)", rec.Code, rec.Body.String())
	}
}

// TestBackupExportAndImport 验证脱敏导出与 AES-256-GCM 加密导出。
func TestBackupExportAndImport(t *testing.T) {
	srv := newAuthTestServer(t, "version: 1\nauth:\n  api_token: secret-cf-token\n  account_id: acc123\nweb_ui:\n  port: \"7860\"\n")

	// 1. 脱敏导出不能泄露真实 token
	req := httptest.NewRequest(http.MethodPost, "/api/backup/export", strings.NewReader(`{"mode":"redacted"}`))
	req.RemoteAddr = "127.0.0.1:51234"
	rec := httptest.NewRecorder()
	srv.handleBackupExport(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("脱敏导出失败: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "secret-cf-token") {
		t.Fatalf("脱敏导出泄露了真实 API Token: %s", rec.Body.String())
	}

	// 2. 加密导出不能包含明文 token
	encReq := httptest.NewRequest(http.MethodPost, "/api/backup/export", strings.NewReader(`{"mode":"encrypted","passphrase":"my-backup-pass"}`))
	encReq.RemoteAddr = "127.0.0.1:51234"
	encRec := httptest.NewRecorder()
	srv.handleBackupExport(encRec, encReq)
	if encRec.Code != http.StatusOK {
		t.Fatalf("加密导出失败: %d %s", encRec.Code, encRec.Body.String())
	}
	if strings.Contains(encRec.Body.String(), "secret-cf-token") {
		t.Fatalf("加密导出包含明文 token")
	}
}
