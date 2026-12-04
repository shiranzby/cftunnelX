package config

import (
	"bytes"
	"testing"
)

func TestHashAndVerifyPassword(t *testing.T) {
	h, err := HashPassword("s3cret-pass!")
	if err != nil {
		t.Fatalf("HashPassword 失败: %v", err)
	}
	if !IsPasswordHash(h) {
		t.Fatalf("期望返回 bcrypt 哈希，实际: %q", h)
	}
	if !VerifyPassword(h, "s3cret-pass!") {
		t.Fatal("正确密码应校验通过")
	}
	if VerifyPassword(h, "wrong") {
		t.Fatal("错误密码不应校验通过")
	}
	// 幂等性：再次哈希已哈希值不二次哈希
	h2, err := HashPassword(h)
	if err != nil || h2 != h {
		t.Fatalf("重复哈希应幂等: err=%v h2=%q", err, h2)
	}
	// 兼容旧明文配置
	if !VerifyPassword("legacy-plain", "legacy-plain") {
		t.Fatal("旧明文密码应兼容校验通过")
	}
	if VerifyPassword("legacy-plain", "other") {
		t.Fatal("错误候选密码不应通过旧明文校验")
	}
}

func TestEncryptDecryptBackup(t *testing.T) {
	plain := []byte("version: 1\nauth:\n  api_token: demo-token\n")
	enc, err := EncryptBackup(plain, "strong-passphrase")
	if err != nil {
		t.Fatalf("EncryptBackup 失败: %v", err)
	}
	if bytes.Contains(enc, []byte("demo-token")) {
		t.Fatal("密文中不应包含明文 token")
	}
	dec, err := DecryptBackup(enc, "strong-passphrase")
	if err != nil {
		t.Fatalf("DecryptBackup 失败: %v", err)
	}
	if !bytes.Equal(dec, plain) {
		t.Fatalf("解密内容不一致: got=%q want=%q", dec, plain)
	}
	if _, err := DecryptBackup(enc, "wrong-passphrase"); err == nil {
		t.Fatal("错误口令必须解密失败")
	}
}
