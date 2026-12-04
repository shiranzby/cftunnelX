package cmd

import (
	"context"
	"fmt"

	"github.com/shiranzby/cftunnelX/internal/cfapi"
	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(removeCmd)
}

var removeCmd = &cobra.Command{
	Use:   "remove <名称>",
	Short: "删除路由（清理 DNS + ingress）",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		var ownerID string
		var route *config.RouteConfig
		for i := range cfg.Tunnels {
			for j := range cfg.Tunnels[i].Routes {
				if cfg.Tunnels[i].Routes[j].Name == name {
					ownerID = cfg.Tunnels[i].ID
					r := cfg.Tunnels[i].Routes[j]
					route = &r
					break
				}
			}
			if route != nil {
				break
			}
		}
		if route == nil {
			return fmt.Errorf("路由 %s 不存在", name)
		}

		client := cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
		ctx := context.Background()

		// 删除 DNS 记录
		if route.DNSRecordID != "" && route.ZoneID != "" {
			fmt.Printf("正在删除 DNS 记录 %s...\n", route.Hostname)
			if err := client.DeleteDNSRecord(ctx, route.ZoneID, route.DNSRecordID); err != nil && !cfapi.IsDNSRecordNotFound(err) {
				fmt.Printf("警告: 删除 DNS 记录失败: %v\n", err)
			}
		}

		cfg.RemoveRoute(name)
		if err := cfg.Save(); err != nil {
			return err
		}

		// 推送所属隧道的 ingress 配置到远端
		fmt.Println("正在同步 ingress 配置...")
		owner := cfg.FindTunnel(ownerID)
		if owner == nil {
			owner = cfg.ActiveTunnel()
		}
		if err := pushTunnelIngress(client, ctx, owner); err != nil {
			fmt.Printf("警告: 推送 ingress 失败: %v\n", err)
		}

		fmt.Printf("路由 %s 已删除\n", name)
		return nil
	},
}
