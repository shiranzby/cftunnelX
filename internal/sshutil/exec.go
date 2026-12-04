package sshutil

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

// RunCommand 执行单条命令，stdout/stderr 实时回显
func RunCommand(client *ssh.Client, command string) error {
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("创建 SSH session 失败: %w", err)
	}
	defer session.Close()

	session.Stdout = os.Stdout
	session.Stderr = os.Stderr
	return session.Run(command)
}

// RunCommandOutput 执行命令并捕获输出（不回显）
func RunCommandOutput(client *ssh.Client, command string) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", fmt.Errorf("创建 SSH session 失败: %w", err)
	}
	defer session.Close()

	out, err := session.CombinedOutput(command)
	return strings.TrimSpace(string(out)), err
}

// RunScript 通过 /bin/sh -s stdin 执行多行脚本，实时回显（避免交互式 login shell 干扰或非 POSIX shell 失败）
func RunScript(client *ssh.Client, script string) error {
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("创建 SSH session 失败: %w", err)
	}
	defer session.Close()

	session.Stdout = os.Stdout
	session.Stderr = os.Stderr
	session.Stdin = strings.NewReader(script)
	return session.Run("/bin/sh -s")
}
