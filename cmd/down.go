package cmd

import (
	"fmt"

	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/daemon"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(downCmd)
}

var downCmd = &cobra.Command{
	Use:   "down",
	Short: "停止隧道",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}

		// 先停隧道，再按需停鉴权代理常驻进程：
		// 避免"隧道还活着但代理已死"的 502 窗口，也避免代理停止失败阻塞停隧道。
		var stopErr error
		activeID := cfg.ActiveTunnelID()
		if activeID != "" && daemon.RunningTunnel(activeID) {
			stopErr = daemon.StopTunnel(activeID)
		} else {
			stopErr = daemon.Stop()
		}

		// 仅当不再有其他运行中的隧道依赖鉴权代理时，才停止鉴权代理进程。
		otherNeedsAuth := false
		for i := range cfg.Tunnels {
			t := &cfg.Tunnels[i]
			if t.ID == activeID || !daemon.RunningTunnel(t.ID) {
				continue
			}
			for _, r := range t.Routes {
				if r.AuthEnabled() {
					otherNeedsAuth = true
					break
				}
			}
			if otherNeedsAuth {
				break
			}
		}
		if !otherNeedsAuth {
			if err := daemon.StopAuthProxies(); err != nil && stopErr == nil {
				stopErr = fmt.Errorf("隧道已停止，但停止鉴权代理失败: %w", err)
			}
		}
		return stopErr
	},
}
