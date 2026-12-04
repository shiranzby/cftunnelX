package sshutil

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func genTestPubKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("转换 SSH 公钥失败: %v", err)
	}
	return sshPub
}

func TestTOFUHostKeyCallback(t *testing.T) {
	kh := filepath.Join(t.TempDir(), "known_hosts")
	key1 := genTestPubKey(t)
	key2 := genTestPubKey(t)
	addr := &net.TCPAddr{IP: net.ParseIP("198.51.100.10"), Port: 22}

	cb := TOFUHostKeyCallback(kh, "", "")
	// 1. 首次连接应自动信任并记录
	if err := cb("198.51.100.10:22", addr, key1); err != nil {
		t.Fatalf("首次 TOFU 连接应成功: %v", err)
	}
	// 2. 相同公钥再次连接应通过
	if err := cb("198.51.100.10:22", addr, key1); err != nil {
		t.Fatalf("已记录公钥应验证通过: %v", err)
	}
	// 3. 公钥变更必须拒绝（MITM 防护）
	err := cb("198.51.100.10:22", addr, key2)
	if err == nil || !strings.Contains(err.Error(), "已变更") {
		t.Fatalf("公钥变更必须被拒绝，实际 err=%v", err)
	}
	// 4. 指定预期指纹不匹配必须拒绝
	cbPin := TOFUHostKeyCallback(kh, "", "SHA256:wrongfingerprint")
	if err := cbPin("198.51.100.20:22", addr, key2); err == nil {
		t.Fatal("预期指纹不匹配应被拒绝")
	}
}
