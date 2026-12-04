package relay

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/shiranzby/cftunnelX/internal/authproxy"
	"github.com/shiranzby/cftunnelX/internal/config"
)

// FrpcConfigPath 返回 frpc.toml 路径
func FrpcConfigPath() string {
	return filepath.Join(config.Dir(), "frpc.toml")
}

// FrpsConfigPath 返回 frps.toml 路径
func FrpsConfigPath() string {
	return filepath.Join(config.Dir(), "frps.toml")
}

// renderFrpcConfig 渲染 frpc.toml 内容（校验端口范围，防止 TOML 注入；
// 支持多 Profile 切换、STCP 访问端/服务端、HTTP/HTTPS 鉴权代理 fail-closed 与本地热重载管理端口）。
func renderFrpcConfig(relay *config.RelayConfig) (string, error) {
	server, token := relay.ActiveRelayEndpoint()
	if server == "" {
		return "", fmt.Errorf("未配置中继服务器，请先执行 cftunnel relay init")
	}

	host, portStr, err := net.SplitHostPort(server)
	if err != nil {
		return "", fmt.Errorf("服务器地址格式错误（应为 IP:端口）: %w", err)
	}
	portNum, err := strconv.Atoi(strings.TrimSpace(portStr))
	if err != nil || portNum <= 0 || portNum > 65535 {
		return "", fmt.Errorf("服务器端口无效（必须为 1-65535 的整数）: %q", portStr)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "serverAddr = %q\n", host)
	fmt.Fprintf(&b, "serverPort = %d\n", portNum)
	if token != "" {
		fmt.Fprintf(&b, "auth.token = %q\n", token)
	}
	// 启用本地 admin API 以支持 `frpc reload` 热重载（仅监听 127.0.0.1）
	if relay.AdminPort > 0 && relay.AdminPort <= 65535 {
		b.WriteString("\nwebServer.addr = \"127.0.0.1\"\n")
		fmt.Fprintf(&b, "webServer.port = %d\n", relay.AdminPort)
		if relay.AdminToken != "" {
			b.WriteString("webServer.user = \"cftunnelx\"\n")
			fmt.Fprintf(&b, "webServer.password = %q\n", relay.AdminToken)
		}
	}
	b.WriteString("\n")

	for _, rule := range relay.Rules {
		proto := strings.ToLower(strings.TrimSpace(rule.Proto))
		if proto == "stcp" && rule.Visitor {
			b.WriteString("[[visitors]]\n")
			fmt.Fprintf(&b, "name = %q\n", rule.Name)
			b.WriteString("type = \"stcp\"\n")
			serverName := strings.TrimSpace(rule.ServerName)
			if serverName == "" {
				serverName = rule.Name
			}
			fmt.Fprintf(&b, "serverName = %q\n", serverName)
			if rule.SecretKey != "" {
				fmt.Fprintf(&b, "secretKey = %q\n", rule.SecretKey)
			}
			bindAddr := strings.TrimSpace(rule.BindAddr)
			if bindAddr == "" {
				bindAddr = "127.0.0.1"
			}
			bindPort := rule.BindPort
			if bindPort <= 0 {
				bindPort = rule.LocalPort
			}
			fmt.Fprintf(&b, "bindAddr = %q\n", bindAddr)
			fmt.Fprintf(&b, "bindPort = %d\n\n", bindPort)
			continue
		}

		// 若 HTTP/HTTPS 中继规则启用了密码保护，fail-closed 校验本地鉴权代理并把流量导入代理端口
		localIP := strings.TrimSpace(rule.LocalIP)
		if localIP == "" {
			localIP = "127.0.0.1"
		}
		localPort := rule.LocalPort
		if rule.Auth != nil && !rule.AuthEnabled() {
			return "", fmt.Errorf("中继规则 %s 配置了 auth 但非 HTTP/HTTPS 或凭据不完整，已拒绝生成配置", rule.Name)
		}
		if rule.AuthEnabled() {
			proxyPort := rule.AuthProxyPort()
			if proxyPort <= 0 || !authproxy.Probe(proxyPort) {
				return "", fmt.Errorf("中继规则 %s 的鉴权代理端口 %d 未就绪，已拒绝生成无认证配置", rule.Name, proxyPort)
			}
			localIP = "127.0.0.1"
			localPort = proxyPort
		}

		b.WriteString("[[proxies]]\n")
		fmt.Fprintf(&b, "name = %q\n", rule.Name)
		fmt.Fprintf(&b, "type = %q\n", proto)
		fmt.Fprintf(&b, "localIP = %q\n", localIP)
		fmt.Fprintf(&b, "localPort = %d\n", localPort)
		if rule.RemotePort > 0 {
			fmt.Fprintf(&b, "remotePort = %d\n", rule.RemotePort)
		}
		if rule.Domain != "" {
			fmt.Fprintf(&b, "customDomains = [%q]\n", rule.Domain)
		}
		if proto == "stcp" && rule.SecretKey != "" {
			fmt.Fprintf(&b, "secretKey = %q\n", rule.SecretKey)
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}

// GenerateFrpcConfig 从 config.yml 的 relay 配置生成 frpc.toml
func GenerateFrpcConfig(relay *config.RelayConfig) error {
	content, err := renderFrpcConfig(relay)
	if err != nil {
		return err
	}
	p := FrpcConfigPath()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(content), 0600)
}

// GenerateFrpsConfig 生成服务端 frps.toml
func GenerateFrpsConfig(bindPort int, token string) error {
	if bindPort <= 0 || bindPort > 65535 {
		return fmt.Errorf("frps 监听端口无效: %d", bindPort)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "bindPort = %d\n", bindPort)
	if token != "" {
		fmt.Fprintf(&b, "auth.token = %q\n", token)
	}
	p := FrpsConfigPath()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(b.String()), 0600)
}
