package relay

import (
	"strings"
	"testing"

	"github.com/shiranzby/cftunnelX/internal/config"
)

func TestRenderFrpcConfigValidationAndIPv6(t *testing.T) {
	// 1. 正常 IPv6 地址应正确生成
	out, err := renderFrpcConfig(&config.RelayConfig{
		Server: "[2001:db8::1]:7000",
		Token:  "secret-token",
		Rules: []config.RelayRule{
			{Name: "ssh", Proto: "tcp", LocalPort: 22, RemotePort: 2222},
		},
	})
	if err != nil {
		t.Fatalf("IPv6 配置生成失败: %v", err)
	}
	if !strings.Contains(out, `serverAddr = "2001:db8::1"`) || !strings.Contains(out, "serverPort = 7000") {
		t.Fatalf("生成结果不符合预期:\n%s", out)
	}

	// 2. 恶意注入端口号必须被拒绝
	if _, err := renderFrpcConfig(&config.RelayConfig{
		Server: "1.2.3.4:7000\nfoo = bar",
		Token:  "t",
	}); err == nil {
		t.Fatal("包含非数字/换行符的 serverPort 必须被拒绝")
	}

	// 3. 越界端口必须被拒绝
	if _, err := renderFrpcConfig(&config.RelayConfig{
		Server: "1.2.3.4:99999",
		Token:  "t",
	}); err == nil {
		t.Fatal("越界 serverPort 必须被拒绝")
	}

	// 4. 多节点 Profile、STCP 访问端与本地热重载管理端口渲染
	out2, err := renderFrpcConfig(&config.RelayConfig{
		ActiveProfile: "hk",
		Profiles: []config.RelayProfile{
			{Name: "hk", Server: "198.51.100.2:7000", Token: "tok-hk"},
		},
		AdminPort:  7400,
		AdminToken: "adm-secret",
		Rules: []config.RelayRule{
			{Name: "nas-stcp", Proto: "stcp", Visitor: true, ServerName: "nas-ssh", SecretKey: "sk123", BindAddr: "127.0.0.1", BindPort: 6000},
		},
	})
	if err != nil {
		t.Fatalf("多节点/STCP 配置生成失败: %v", err)
	}
	for _, want := range []string{`serverAddr = "198.51.100.2"`, `webServer.port = 7400`, `[[visitors]]`, `serverName = "nas-ssh"`, `secretKey = "sk123"`} {
		if !strings.Contains(out2, want) {
			t.Errorf("缺少预期配置项 %q:\n%s", want, out2)
		}
	}

	// 5. HTTP 中继规则启用 auth 但代理未就绪时必须 fail-closed
	if _, err := renderFrpcConfig(&config.RelayConfig{
		Server: "198.51.100.2:7000",
		Rules: []config.RelayRule{
			{Name: "web", Proto: "http", LocalPort: 18080, Domain: "a.example.com", Auth: &config.AuthProxy{Username: "u", Password: "p", ListenPort: 59991}},
		},
	}); err == nil {
		t.Fatal("中继 HTTP 鉴权代理未就绪时必须 fail-closed 报错")
	}
}
