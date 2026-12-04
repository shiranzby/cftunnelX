package sshutil

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

var knownHostsMu sync.Mutex

// TOFUHostKeyCallback returns an ssh.HostKeyCallback implementing Trust-On-First-Use (TOFU)
// backed by knownHostsPath:
//   - If the host is already recorded in knownHostsPath (or userKnownHostsPath if provided)
//     and the key matches -> accept.
//   - If the host is already recorded with a DIFFERENT key -> reject (MITM protection).
//   - If the host is new:
//     - If expectedFP != "" and differs from SHA256 fingerprint -> reject.
//     - Otherwise append the host key to knownHostsPath (0600) and accept.
func TOFUHostKeyCallback(knownHostsPath, userKnownHostsPath, expectedFP string) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		fp := ssh.FingerprintSHA256(key)
		if exp := strings.TrimSpace(expectedFP); exp != "" && exp != fp {
			return fmt.Errorf("SSH 主机指纹不匹配（期望 %s，实际 %s），已中止连接", exp, fp)
		}

		knownHostsMu.Lock()
		defer knownHostsMu.Unlock()

		// 1. Check user's existing ~/.ssh/known_hosts first if present.
		if userKnownHostsPath != "" {
			if _, err := os.Stat(userKnownHostsPath); err == nil {
				if cb, err := knownhosts.New(userKnownHostsPath); err == nil {
					err = cb(hostname, remote, key)
					if err == nil {
						return nil
					}
					var keyErr *knownhosts.KeyError
					if errors.As(err, &keyErr) && len(keyErr.Want) > 0 {
						return fmt.Errorf("SSH 主机公钥已变更（%s 指纹 %s），可能存在中间人攻击；请核实后清理 %s 中对应记录",
							hostname, fp, userKnownHostsPath)
					}
				}
			}
		}

		// 2. Check cftunnelX managed known_hosts file.
		if knownHostsPath == "" {
			return fmt.Errorf("未配置 known_hosts 路径，拒绝建立未校验的 SSH 连接")
		}
		if _, err := os.Stat(knownHostsPath); err == nil {
			cb, err := knownhosts.New(knownHostsPath)
			if err != nil {
				return fmt.Errorf("解析 known_hosts (%s) 失败: %w", knownHostsPath, err)
			}
			err = cb(hostname, remote, key)
			if err == nil {
				return nil
			}
			var keyErr *knownhosts.KeyError
			if errors.As(err, &keyErr) && len(keyErr.Want) > 0 {
				return fmt.Errorf("SSH 主机公钥已变更（%s 指纹 %s），可能存在中间人攻击；若确认主机已重装，请删除 %s 中对应记录后重试",
					hostname, fp, knownHostsPath)
			}
		}

		// 3. First time seeing this host: record key (TOFU).
		if err := os.MkdirAll(filepath.Dir(knownHostsPath), 0700); err != nil {
			return fmt.Errorf("创建 known_hosts 目录失败: %w", err)
		}
		line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key) + "\n"
		f, err := os.OpenFile(knownHostsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return fmt.Errorf("写入 known_hosts 失败: %w", err)
		}
		_, writeErr := f.WriteString(line)
		closeErr := f.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
		fmt.Printf("首次连接 SSH 主机 %s，已记录主机指纹 (TOFU): %s\n", hostname, fp)
		return nil
	}
}
