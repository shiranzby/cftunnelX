package sshutil

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shiranzby/cftunnelX/internal/config"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// ConnectConfig SSH 连接参数
type ConnectConfig struct {
	Host                string // IP 或域名
	Port                int    // 默认 22
	User                string // 默认 root
	Password            string // 密码认证
	KeyPath             string // 私钥路径
	ExpectedFingerprint string // 可选：固定预期主机 SHA256 指纹（如 SHA256:...）
}

// Addr 返回 host:port（兼容 IPv6 字面量）
func (c *ConnectConfig) Addr() string {
	port := c.Port
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(strings.TrimSpace(c.Host), strconv.Itoa(port))
}

// Connect 建立 SSH 连接
// 认证优先级: 指定密钥 > 密码 > SSH Agent > 默认密钥路径
func Connect(cfg *ConnectConfig) (*ssh.Client, error) {
	var authMethods []ssh.AuthMethod

	// 1. 指定密钥文件
	if cfg.KeyPath != "" {
		if m, err := authFromKeyFile(cfg.KeyPath); err == nil {
			authMethods = append(authMethods, m)
		} else {
			return nil, fmt.Errorf("读取密钥 %s 失败: %w", cfg.KeyPath, err)
		}
	}

	// 2. 密码（同时支持 KeyboardInteractive，适配启用 PAM 认证的 VPS）
	if cfg.Password != "" {
		pw := cfg.Password
		authMethods = append(authMethods,
			ssh.Password(pw),
			ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = pw
				}
				return answers, nil
			}),
		)
	}

	// 3. SSH Agent（握手结束后关闭 unix socket，避免泄漏 fd）
	if m, closer, err := authFromAgent(); err == nil {
		defer closer.Close()
		authMethods = append(authMethods, m)
	}

	// 4. 默认密钥路径
	home, homeErr := os.UserHomeDir()
	if cfg.KeyPath == "" && homeErr == nil && home != "" {
		for _, name := range []string{"id_ed25519", "id_rsa"} {
			p := filepath.Join(home, ".ssh", name)
			if m, err := authFromKeyFile(p); err == nil {
				authMethods = append(authMethods, m)
			}
		}
	}

	if len(authMethods) == 0 {
		return nil, fmt.Errorf("无可用的 SSH 认证方式，请指定 --key 或 --password")
	}

	// TOFU 主机指纹校验：优先核对用户 ~/.ssh/known_hosts 与配置目录下的 known_hosts；
	// 首次连接记录 SHA256 指纹，后续若主机公钥变更则强制拒绝（防止中间人攻击）。
	userKnownHosts := ""
	if homeErr == nil && home != "" {
		userKnownHosts = filepath.Join(home, ".ssh", "known_hosts")
	}
	managedKnownHosts := filepath.Join(config.Dir(), "known_hosts")
	hostKeyCallback := TOFUHostKeyCallback(managedKnownHosts, userKnownHosts, cfg.ExpectedFingerprint)

	user := strings.TrimSpace(cfg.User)
	if user == "" {
		user = "root"
	}

	sshConfig := &ssh.ClientConfig{
		User:            user,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCallback,
		Timeout:         10 * time.Second,
	}

	client, err := ssh.Dial("tcp", cfg.Addr(), sshConfig)
	if err != nil {
		return nil, fmt.Errorf("SSH 连接失败 (%s): %w", cfg.Addr(), err)
	}
	return client, nil
}

// authFromKeyFile 从私钥文件创建认证方法
func authFromKeyFile(path string) (ssh.AuthMethod, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, err
	}
	return ssh.PublicKeys(signer), nil
}

// authFromAgent 从 SSH Agent 获取认证，返回需在拨号完成后关闭的连接句柄。
func authFromAgent() (ssh.AuthMethod, io.Closer, error) {
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return nil, nil, fmt.Errorf("SSH_AUTH_SOCK 未设置")
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, nil, err
	}
	agentClient := agent.NewClient(conn)
	return ssh.PublicKeysCallback(agentClient.Signers), conn, nil
}
