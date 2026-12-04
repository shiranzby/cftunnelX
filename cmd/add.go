package cmd

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/shiranzby/cftunnelX/internal/authproxy"
	"github.com/shiranzby/cftunnelX/internal/cfapi"
	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/daemon"
	"github.com/shiranzby/cftunnelX/internal/ingress"
	"github.com/spf13/cobra"
)

var addDomain string
var addAuth string
var addService string
var addNoTLSVerify bool
var addHostHeader string
var addOriginSNI string
var addConnectTimeout string

func init() {
	addCmd.Flags().StringVarP(&addDomain, "domain", "d", "", "完整域名 (如 webhook.example.com)")
	addCmd.MarkFlagRequired("domain")
	addCmd.Flags().StringVarP(&addAuth, "auth", "a", "", "启用密码保护 (格式: 用户名:密码)")
	addCmd.Flags().StringVar(&addService, "service", "", "完整回源地址 (如 https://192.168.1.10:8006 / ssh://127.0.0.1:22 / rdp://127.0.0.1:3389)")
	addCmd.Flags().BoolVar(&addNoTLSVerify, "no-tls-verify", false, "跳过上游自签名 HTTPS 证书校验（适合 PVE/群晖/ESXi）")
	addCmd.Flags().StringVar(&addHostHeader, "host-header", "", "自定义回源 HTTP Host 请求头")
	addCmd.Flags().StringVar(&addOriginSNI, "origin-server-name", "", "自定义回源 TLS SNI 主机名")
	addCmd.Flags().StringVar(&addConnectTimeout, "connect-timeout", "", "自定义回源连接超时 (如 30s)")
	rootCmd.AddCommand(addCmd)
}

// pushIngress 同步当前活动隧道的 ingress。
//
// 注意用的是 cfg.IngressRoutes() 而不是 ActiveRoutes()：
// 前者会把启用鉴权的路由替换成鉴权代理地址，后者会直接暴露源站端口
// ——那等于认证不生效，而且不会有任何报错。
//
// 但仅仅"替换成代理地址"还不够：代理可能根本没起来、或该端口被别的进程占用。
// 因此改走 ingress.BuildRulesForConfig，它在推送前会做带身份的就绪校验，
// 未就绪直接报错、不推送。
func pushIngress(client *cfapi.Client, ctx context.Context, cfg *config.Config) error {
	rules, err := ingress.BuildRulesForConfig(cfg)
	if err != nil {
		return err
	}
	return client.PushIngressConfig(ctx, cfg.ActiveTunnelID(), rules)
}

func pushTunnelIngress(client *cfapi.Client, ctx context.Context, tunnel *config.TunnelConfig) error {
	if tunnel == nil {
		return fmt.Errorf("未找到目标隧道")
	}
	rules, err := ingress.BuildRules(tunnel)
	if err != nil {
		return err
	}
	return client.PushIngressConfig(ctx, tunnel.ID, rules)
}

func validatePortStr(port string) (int, error) {
	p, err := strconv.Atoi(strings.TrimSpace(port))
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("无效端口号 %q（应为 1-65535）", port)
	}
	return p, nil
}

// findZoneForDomain 通过遍历账户 Zone 列表匹配域名（支持多级 TLD，大小写不敏感且取最长后缀匹配）
func findZoneForDomain(client *cfapi.Client, ctx context.Context, domain string) (*cfapi.ZoneInfo, error) {
	zoneList, err := client.ListZones(ctx)
	if err != nil {
		return nil, err
	}
	lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	var best *cfapi.ZoneInfo
	for _, z := range zoneList {
		zName := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(z.Name), "."))
		if zName == "" {
			continue
		}
		if lower == zName || strings.HasSuffix(lower, "."+zName) {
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

var addCmd = &cobra.Command{
	Use:   "add <名称> [端口]",
	Short: "添加路由（自动创建 CNAME + 更新 ingress）",
	Args:  cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := strings.TrimSpace(args[0])
		if name == "" {
			return fmt.Errorf("路由名称不能为空")
		}
		var service string
		if strings.TrimSpace(addService) != "" {
			service = strings.TrimSpace(addService)
		} else {
			if len(args) < 2 {
				return fmt.Errorf("请提供本地端口，或通过 --service 指定完整服务地址")
			}
			portNum, err := validatePortStr(args[1])
			if err != nil {
				return err
			}
			// 127.0.0.1 而非 localhost：Linux 上 localhost 优先解析为 ::1，
			// 服务只监听 IPv4 时 cloudflared 连 ::1 会 connection refused，表现为 502。
			service = fmt.Sprintf("http://127.0.0.1:%d", portNum)
		}

		var authCfg *config.AuthProxy
		if addAuth != "" {
			user, pass, err := parseAuth(addAuth)
			if err != nil {
				return err
			}
			hashedPass, err := config.HashPassword(pass)
			if err != nil {
				return err
			}
			authCfg = &config.AuthProxy{
				Username:   user,
				Password:   hashedPass,
				SigningKey: hex.EncodeToString(authproxy.RandomKey()),
			}
		}

		var originReq *config.OriginRequestConfig
		candidateOrigin := &config.OriginRequestConfig{
			NoTLSVerify:      addNoTLSVerify,
			HTTPHostHeader:   strings.TrimSpace(addHostHeader),
			OriginServerName: strings.TrimSpace(addOriginSNI),
			ConnectTimeout:   strings.TrimSpace(addConnectTimeout),
		}
		if !candidateOrigin.IsEmpty() {
			originReq = candidateOrigin
		}

		cfg, err := config.Load()
		if err != nil {
			return err
		}
		if cfg.ActiveTunnel() == nil {
			return fmt.Errorf("请先运行 cftunnelX init && cftunnelX create <名称>")
		}
		if cfg.FindRoute(name) != nil {
			return fmt.Errorf("路由 %s 已存在", name)
		}

		client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
		ctx := context.Background()

		// 查找域名对应的 Zone（支持多级 TLD）
		zone, err := findZoneForDomain(client, ctx, addDomain)
		if err != nil {
			return err
		}

		// 检查 DNS 记录是否已存在
		target := cfg.ActiveTunnelID() + ".cfargotunnel.com"
		existingRecordID, err := client.FindDNSRecord(ctx, zone.ID, addDomain)
		if err != nil {
			return err
		}

		var recordID string
		if existingRecordID != "" {
			// 记录已存在,更新
			fmt.Printf("DNS 记录已存在,正在更新 %s → %s\n", addDomain, target)
			if err := client.UpdateCNAME(ctx, zone.ID, existingRecordID, addDomain, target); err != nil {
				return err
			}
			recordID = existingRecordID
		} else {
			// 记录不存在,创建
			fmt.Printf("正在创建 DNS 记录 %s → %s\n", addDomain, target)
			recordID, err = client.CreateCNAME(ctx, zone.ID, addDomain, target)
			if err != nil {
				return err
			}
		}

		// 构建路由配置
		route := config.RouteConfig{
			Name:          name,
			Hostname:      addDomain,
			Service:       service,
			ZoneID:        zone.ID,
			DNSRecordID:   recordID,
			Auth:          authCfg,
			OriginRequest: originReq,
		}
		if authCfg != nil {
			fmt.Printf("已启用密码保护: %s\n", addDomain)
		}

		// 保存路由
		cfg.AddActiveRoute(route)
		if err := cfg.Save(); err != nil {
			return err
		}

		if authCfg != nil {
			if _, err := daemon.StartAuthProxies(cfg); err != nil {
				cfg.RemoveRoute(name)
				_ = cfg.Save()
				return fmt.Errorf("启动鉴权代理失败: %w（已回滚本地路由；DNS 记录已创建，请排查后重试）", err)
			}
		}

		// 推送 ingress 配置到远端
		fmt.Println("正在同步 ingress 配置...")
		if err := pushIngress(client, ctx, cfg); err != nil {
			cfg.RemoveRoute(name)
			_ = cfg.Save()
			return fmt.Errorf("推送 ingress 失败: %w（已回滚本地路由；DNS 记录已创建，请排查后重试 add 或手动删除 DNS 记录）", err)
		}

		fmt.Printf("路由已添加: %s → %s (%s)\n", addDomain, service, name)
		return nil
	},
}
