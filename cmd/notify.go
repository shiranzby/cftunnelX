package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/notify"
	"github.com/spf13/cobra"
)

func init() {
	notifyCmd.AddCommand(notifyStatusCmd)
	notifyCmd.AddCommand(notifyTestCmd)
	rootCmd.AddCommand(notifyCmd)
}

var notifyCmd = &cobra.Command{
	Use:   "notify",
	Short: "管理隧道健康告警通知（Webhook / Telegram / 飞书 / 钉钉）",
}

var notifyStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "查看当前告警通知配置",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		fmt.Printf("告警推送: %v (冷却 %ds, 24h 重启阈值 %d)\n",
			cfg.Notify.Enabled, cfg.Notify.CooldownSec, cfg.Notify.RestartThreshold24h)
		if len(cfg.Notify.Channels) == 0 {
			fmt.Println("暂无通知渠道（可在 Web 面板「设置 → 告警通知」中配置）")
			return nil
		}
		for _, ch := range cfg.Notify.Channels {
			state := "禁用"
			if ch.Enabled {
				state = "启用"
			}
			fmt.Printf("  - %s [%s] (%s)\n", ch.Name, ch.Type, state)
		}
		return nil
	},
}

var notifyTestCmd = &cobra.Command{
	Use:   "test",
	Short: "向所有已启用通知渠道发送测试消息",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		disp := notify.NewDispatcher()
		ev := notify.Event{
			Type:     "test",
			Severity: "info",
			Title:    "cftunnelX CLI 告警测试",
			Message:  "这是一条来自 cftunnelX CLI 的测试通知。",
			Time:     time.Now(),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		sent := 0
		for _, ch := range cfg.Notify.Channels {
			if !ch.Enabled {
				continue
			}
			sent++
			if err := disp.SendChannel(ctx, ch, ev); err != nil {
				fmt.Printf("  ✗ %s [%s]: %v\n", ch.Name, ch.Type, err)
			} else {
				fmt.Printf("  ✓ %s [%s]: 发送成功\n", ch.Name, ch.Type)
			}
		}
		if sent == 0 {
			return fmt.Errorf("未配置任何已启用的通知渠道")
		}
		return nil
	},
}
