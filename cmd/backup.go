package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	backupEncrypt    bool
	backupPassphrase string
	backupOutput     string
)

func init() {
	backupExportCmd.Flags().BoolVar(&backupEncrypt, "encrypt", false, "使用 AES-256-GCM 加密导出完整配置（默认导出脱敏配置）")
	backupExportCmd.Flags().StringVar(&backupPassphrase, "passphrase", "", "加密/解密口令（至少 6 位）")
	backupExportCmd.Flags().StringVarP(&backupOutput, "output", "o", "", "输出文件路径（默认打印到标准输出）")

	backupImportCmd.Flags().StringVar(&backupPassphrase, "passphrase", "", "解密口令（导入加密备份时必填）")

	backupCmd.AddCommand(backupExportCmd)
	backupCmd.AddCommand(backupImportCmd)
	rootCmd.AddCommand(backupCmd)
}

var backupCmd = &cobra.Command{
	Use:   "backup",
	Short: "配置脱敏导出与加密备份/恢复",
}

var backupExportCmd = &cobra.Command{
	Use:   "export",
	Short: "导出配置（默认脱敏，支持 --encrypt 加密备份完整配置）",
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		var out []byte
		if backupEncrypt {
			raw, err := yaml.Marshal(cfg)
			if err != nil {
				return err
			}
			out, err = config.EncryptBackup(raw, backupPassphrase)
			if err != nil {
				return err
			}
		} else {
			out, err = yaml.Marshal(cfg.RedactedCopy())
			if err != nil {
				return err
			}
		}
		if backupOutput != "" {
			if err := os.WriteFile(backupOutput, out, 0600); err != nil {
				return err
			}
			fmt.Printf("配置已导出到 %s\n", backupOutput)
			return nil
		}
		fmt.Println(string(out))
		return nil
	},
}

var backupImportCmd = &cobra.Command{
	Use:   "import <备份文件路径>",
	Short: "从加密备份或完整 YAML 恢复配置",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		data, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		trimmed := strings.TrimSpace(string(data))
		var yamlBytes []byte
		if strings.HasPrefix(trimmed, "{") {
			dec, err := config.DecryptBackup([]byte(trimmed), backupPassphrase)
			if err != nil {
				return err
			}
			yamlBytes = dec
		} else {
			if strings.Contains(trimmed, "***REDACTED***") {
				return fmt.Errorf("脱敏配置包含 ***REDACTED*** 占位符，不能直接恢复")
			}
			yamlBytes = []byte(trimmed)
		}
		var imported config.Config
		if err := yaml.Unmarshal(yamlBytes, &imported); err != nil {
			return fmt.Errorf("解析 YAML 失败: %w", err)
		}
		if imported.Version <= 0 {
			imported.Version = 1
		}
		if prev, err := os.ReadFile(config.Path()); err == nil && len(prev) > 0 {
			_ = os.WriteFile(config.Path()+".bak", prev, 0600)
		}
		if err := imported.Save(); err != nil {
			return err
		}
		fmt.Printf("配置已恢复至 %s（原配置已备份至 %s.bak）\n", config.Path(), config.Path())
		return nil
	},
}
