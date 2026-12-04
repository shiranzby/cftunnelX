package cmd

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/shiranzby/cftunnelX/internal/authproxy"
	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/daemon"
	"github.com/shiranzby/cftunnelX/internal/relay"
	"github.com/spf13/cobra"
)

var relayAddProto string
var relayAddLocal int
var relayAddRemote int
var relayAddDomain string
var relayAddSecretKey string
var relayAddVisitor bool
var relayAddServerName string
var relayAddBindPort int
var relayAddAuth string

func init() {
	relayAddCmd.Flags().StringVar(&relayAddProto, "proto", "tcp", "协议类型 (tcp/udp/http/https/stcp)")
	relayAddCmd.Flags().IntVar(&relayAddLocal, "local", 0, "本地端口")
	relayAddCmd.Flags().IntVar(&relayAddRemote, "remote", 0, "远程端口")
	relayAddCmd.Flags().StringVar(&relayAddDomain, "domain", "", "自定义域名（HTTP/HTTPS 模式用）")
	relayAddCmd.Flags().StringVar(&relayAddSecretKey, "secret-key", "", "STCP 共享密钥")
	relayAddCmd.Flags().BoolVar(&relayAddVisitor, "visitor", false, "作为 STCP 访问端（visitor）运行")
	relayAddCmd.Flags().StringVar(&relayAddServerName, "server-name", "", "STCP 访问端目标服务名称")
	relayAddCmd.Flags().IntVar(&relayAddBindPort, "bind-port", 0, "STCP 访问端本地监听端口")
	relayAddCmd.Flags().StringVar(&relayAddAuth, "auth", "", "HTTP/HTTPS 规则启用密码保护 (格式: 用户名:密码)")
	relayCmd.AddCommand(relayAddCmd)
}

var relayAddCmd = &cobra.Command{
	Use:   "add <名称>",
	Short: "添加中继穿透规则",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := strings.TrimSpace(args[0])
		if name == "" || strings.ContainsAny(name, " \t\r\n[]\"") {
			return fmt.Errorf("无效规则名称 %q（不能包含空白、换行或引号）", name)
		}
		proto := strings.ToLower(strings.TrimSpace(relayAddProto))
		switch proto {
		case "tcp", "udp", "http", "https", "stcp":
		default:
			return fmt.Errorf("不支持的协议 %q（仅支持 tcp/udp/http/https/stcp）", relayAddProto)
		}
		if !relayAddVisitor && (relayAddLocal < 1 || relayAddLocal > 65535) {
			return fmt.Errorf("无效本地端口 %d（应为 1-65535）", relayAddLocal)
		}
		if relayAddVisitor && relayAddBindPort <= 0 && relayAddLocal <= 0 {
			return fmt.Errorf("STCP 访问端需通过 --bind-port 或 --local 指定本地监听端口")
		}
		if relayAddRemote != 0 && (relayAddRemote < 1 || relayAddRemote > 65535) {
			return fmt.Errorf("无效远程端口 %d（应为 1-65535）", relayAddRemote)
		}
		domain := strings.TrimSpace(relayAddDomain)
		if (proto == "http" || proto == "https") && domain == "" {
			return fmt.Errorf("%s 协议必须通过 --domain 指定域名", proto)
		}
		var authCfg *config.AuthProxy
		if relayAddAuth != "" {
			if proto != "http" && proto != "https" {
				return fmt.Errorf("仅 http/https 中继规则支持 --auth 密码保护")
			}
			u, p, err := parseAuth(relayAddAuth)
			if err != nil {
				return err
			}
			hashed, err := config.HashPassword(p)
			if err != nil {
				return err
			}
			authCfg = &config.AuthProxy{
				Username:   u,
				Password:   hashed,
				SigningKey: hex.EncodeToString(authproxy.RandomKey()),
			}
		}

		cfg, err := config.Load()
		if err != nil {
			return err
		}
		if srv, _ := cfg.Relay.ActiveRelayEndpoint(); srv == "" {
			return fmt.Errorf("未配置中继服务器，请先执行 cftunnel relay init")
		}
		if cfg.FindRelayRule(name) != nil {
			return fmt.Errorf("规则 %q 已存在", name)
		}

		rule := config.RelayRule{
			Name:       name,
			Proto:      proto,
			LocalPort:  relayAddLocal,
			RemotePort: relayAddRemote,
			Domain:     domain,
			SecretKey:  strings.TrimSpace(relayAddSecretKey),
			Visitor:    relayAddVisitor,
			ServerName: strings.TrimSpace(relayAddServerName),
			BindPort:   relayAddBindPort,
			Auth:       authCfg,
		}
		cfg.Relay.Rules = append(cfg.Relay.Rules, rule)
		if err := cfg.Save(); err != nil {
			return err
		}
		if rule.AuthEnabled() {
			if _, err := daemon.StartAuthProxies(cfg); err != nil {
				return fmt.Errorf("规则已保存，但启动鉴权代理失败: %w", err)
			}
		}
		if relay.Running() {
			if err := relay.Reload(); err != nil {
				fmt.Printf("警告: frpc 热重载失败（请手动 relay down && relay up）: %v\n", err)
			}
		}

		desc := fmt.Sprintf("localhost:%d", relayAddLocal)
		if relayAddRemote > 0 {
			desc += " → :" + strconv.Itoa(relayAddRemote)
		}
		fmt.Printf("✔ 规则已添加: %s (%s %s)\n", name, proto, desc)
		return nil
	},
}
