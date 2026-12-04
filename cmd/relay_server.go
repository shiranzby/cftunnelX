package cmd

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"github.com/shiranzby/cftunnelX/internal/relay"
	"github.com/spf13/cobra"
)

var relayServerPort int

func init() {
	relayServerInstallCmd.Flags().IntVar(&relayServerPort, "port", 7000, "frps 监听端口")
	relayServerCmd.AddCommand(relayServerInstallCmd)
	relayServerCmd.AddCommand(relayServerUninstallCmd)
	relayServerCmd.AddCommand(relayServerStatusCmd)
	relayCmd.AddCommand(relayServerCmd)
}

var relayServerCmd = &cobra.Command{
	Use:   "server",
	Short: "管理中继服务端（frps）",
}

var relayServerInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "安装并启动 frps 服务端（仅 Linux）",
	RunE:  runRelayServerInstall,
}

var relayServerUninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "卸载 frps 服务端",
	RunE:  runRelayServerUninstall,
}

var relayServerStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "查看 frps 服务端状态",
	RunE:  runRelayServerStatus,
}

func randomToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成随机 token 失败: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func runRelayServerInstall(cmd *cobra.Command, args []string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("服务端安装仅支持 Linux，当前平台: %s", runtime.GOOS)
	}
	if relayServerPort < 1 || relayServerPort > 65535 {
		return fmt.Errorf("无效端口号 %d（应为 1-65535）", relayServerPort)
	}

	// 下载 frps
	binPath, err := relay.EnsureFrps()
	if err != nil {
		return err
	}

	// 原子复制到 /usr/local/bin（避免覆盖运行中的二进制时报 ETXTBSY）
	destBin := "/usr/local/bin/frps"
	input, err := os.ReadFile(binPath)
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp("/usr/local/bin", ".frps-tmp-*")
	if err != nil {
		return fmt.Errorf("复制 frps 到 %s 失败（需要 sudo？）: %w", destBin, err)
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(input); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("写入临时文件失败: %w", err)
	}
	if err := tmpFile.Chmod(0755); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("设置 frps 权限失败: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, destBin); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("安装 frps 到 %s 失败（需要 sudo？）: %w", destBin, err)
	}

	// 生成 token
	token, err := randomToken()
	if err != nil {
		return err
	}

	// 写配置文件
	configDir := "/etc/frps"
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return fmt.Errorf("创建配置目录失败: %w", err)
	}
	configPath := configDir + "/frps.toml"
	configContent := fmt.Sprintf("bindPort = %d\nauth.token = %q\n", relayServerPort, token)
	if err := os.WriteFile(configPath, []byte(configContent), 0600); err != nil {
		return fmt.Errorf("写入配置失败: %w", err)
	}

	// 注册 systemd 服务
	unit := fmt.Sprintf(`[Unit]
Description=frps relay server (cftunnel)
After=network.target

[Service]
ExecStart=%s -c %s
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`, destBin, configPath)

	unitPath := "/etc/systemd/system/frps.service"
	if err := os.WriteFile(unitPath, []byte(unit), 0644); err != nil {
		return fmt.Errorf("写入 systemd unit 失败: %w", err)
	}
	if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
		return fmt.Errorf("systemctl daemon-reload 失败: %w", err)
	}
	if err := exec.Command("systemctl", "enable", "--now", "frps").Run(); err != nil {
		return fmt.Errorf("启动 frps 服务失败: %w", err)
	}

	fmt.Println("✓ frps 已安装到", destBin)
	fmt.Println("✓ 配置文件:", configPath)
	fmt.Printf("✓ systemd 服务已启动 (端口 %d)\n", relayServerPort)
	fmt.Println()
	fmt.Println("在客户端执行以下命令连接:")
	fmt.Printf("  cftunnel relay init --server <服务器IP>:%d --token %s\n", relayServerPort, token)

	return nil
}

func runRelayServerUninstall(cmd *cobra.Command, args []string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("服务端卸载仅支持 Linux，当前平台: %s", runtime.GOOS)
	}
	_ = exec.Command("systemctl", "disable", "--now", "frps").Run()
	for _, p := range []string{"/etc/systemd/system/frps.service", "/usr/local/bin/frps"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("删除 %s 失败（需要 sudo？）: %w", p, err)
		}
	}
	if err := os.RemoveAll("/etc/frps"); err != nil {
		return fmt.Errorf("删除 /etc/frps 失败（需要 sudo？）: %w", err)
	}
	_ = exec.Command("systemctl", "daemon-reload").Run()
	fmt.Println("✓ frps 服务端已卸载")
	return nil
}

func runRelayServerStatus(cmd *cobra.Command, args []string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("服务端状态查看仅支持 Linux，当前平台: %s", runtime.GOOS)
	}
	out, err := exec.Command("systemctl", "is-active", "frps").Output()
	if err != nil {
		fmt.Println("frps 服务状态: 未运行")
		return nil
	}
	status := string(out)
	fmt.Printf("frps 服务状态: %s", status)
	return nil
}
