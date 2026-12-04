package cmd

import (
	"fmt"
	"net"
	"strings"

	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/relay"
	"github.com/spf13/cobra"
)

var (
	rpServer string
	rpToken  string
)

func init() {
	relayProfileAddCmd.Flags().StringVar(&rpServer, "server", "", "中继服务器地址 (IP:端口)")
	relayProfileAddCmd.Flags().StringVar(&rpToken, "token", "", "中继认证 Token")
	_ = relayProfileAddCmd.MarkFlagRequired("server")

	relayProfileCmd.AddCommand(relayProfileListCmd)
	relayProfileCmd.AddCommand(relayProfileAddCmd)
	relayProfileCmd.AddCommand(relayProfileUseCmd)
	relayProfileCmd.AddCommand(relayProfileRemoveCmd)
	relayCmd.AddCommand(relayProfileCmd)
}

var relayProfileCmd = &cobra.Command{
	Use:   "profile",
	Short: "管理多中继服务端节点配置（主备切换/容灾）",
}

var relayProfileListCmd = &cobra.Command{
	Use:   "list",
	Short: "列出所有中继节点配置",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		if len(cfg.Relay.Profiles) == 0 {
			fmt.Println("暂无多节点配置，当前服务器:", cfg.Relay.Server)
			return nil
		}
		for _, p := range cfg.Relay.Profiles {
			mark := " "
			if p.Name == cfg.Relay.ActiveProfile {
				mark = "*"
			}
			fmt.Printf(" %s %s  %s\n", mark, p.Name, p.Server)
		}
		return nil
	},
}

var relayProfileAddCmd = &cobra.Command{
	Use:   "add <名称>",
	Short: "添加或更新中继节点配置",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := strings.TrimSpace(args[0])
		server := strings.TrimSpace(rpServer)
		if name == "" {
			return fmt.Errorf("节点名称不能为空")
		}
		if _, _, err := net.SplitHostPort(server); err != nil {
			return fmt.Errorf("服务器地址格式应为 IP:端口")
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		updated := false
		for i := range cfg.Relay.Profiles {
			if cfg.Relay.Profiles[i].Name == name {
				cfg.Relay.Profiles[i].Server = server
				if rpToken != "" {
					cfg.Relay.Profiles[i].Token = rpToken
				}
				updated = true
				break
			}
		}
		if !updated {
			cfg.Relay.Profiles = append(cfg.Relay.Profiles, config.RelayProfile{
				Name: name, Server: server, Token: rpToken,
			})
		}
		if cfg.Relay.ActiveProfile == "" {
			cfg.Relay.ActiveProfile = name
			cfg.Relay.Server = server
			cfg.Relay.Token = rpToken
		}
		if err := cfg.Save(); err != nil {
			return err
		}
		fmt.Printf("✓ 中继节点 %s (%s) 已保存\n", name, server)
		return nil
	},
}

var relayProfileUseCmd = &cobra.Command{
	Use:   "use <名称>",
	Short: "切换活动的中继节点并热重载 frpc",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := strings.TrimSpace(args[0])
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		var chosen *config.RelayProfile
		for i := range cfg.Relay.Profiles {
			if cfg.Relay.Profiles[i].Name == name {
				chosen = &cfg.Relay.Profiles[i]
				break
			}
		}
		if chosen == nil {
			return fmt.Errorf("未找到中继节点 %q", name)
		}
		cfg.Relay.ActiveProfile = chosen.Name
		cfg.Relay.Server = chosen.Server
		cfg.Relay.Token = chosen.Token
		if err := cfg.Save(); err != nil {
			return err
		}
		if relay.Running() {
			if err := relay.Reload(); err != nil {
				fmt.Printf("警告: 热重载 frpc 失败: %v\n", err)
			}
		}
		fmt.Printf("✓ 已切换到中继节点 %s (%s)\n", chosen.Name, chosen.Server)
		return nil
	},
}

var relayProfileRemoveCmd = &cobra.Command{
	Use:   "remove <名称>",
	Short: "删除中继节点配置",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := strings.TrimSpace(args[0])
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		found := false
		kept := cfg.Relay.Profiles[:0]
		for _, p := range cfg.Relay.Profiles {
			if p.Name == name {
				found = true
				continue
			}
			kept = append(kept, p)
		}
		if !found {
			return fmt.Errorf("未找到中继节点 %q", name)
		}
		cfg.Relay.Profiles = kept
		if cfg.Relay.ActiveProfile == name {
			cfg.Relay.ActiveProfile = ""
		}
		if err := cfg.Save(); err != nil {
			return err
		}
		fmt.Printf("✓ 已删除中继节点 %s\n", name)
		return nil
	},
}
