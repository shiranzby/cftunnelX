package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/scrypt"
)

const (
	backupFormatVersion = 1
	bcryptCost          = bcrypt.DefaultCost
)

// IsPasswordHash reports whether s looks like a bcrypt password hash.
func IsPasswordHash(s string) bool {
	if len(s) < 59 {
		return false
	}
	return strings.HasPrefix(s, "$2a$") || strings.HasPrefix(s, "$2b$") || strings.HasPrefix(s, "$2y$")
}

// HashPassword hashes a plaintext password with bcrypt.
// If plain is already a bcrypt hash, it is returned unchanged.
func HashPassword(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	if IsPasswordHash(plain) {
		return plain, nil
	}
	// bcrypt silently truncates inputs longer than 72 bytes; reject overly long passwords cleanly.
	if len(plain) > 72 {
		return "", fmt.Errorf("密码长度不能超过 72 字节")
	}
	h, err := bcrypt.GenerateFromPassword([]byte(plain), bcryptCost)
	if err != nil {
		return "", fmt.Errorf("密码哈希失败: %w", err)
	}
	return string(h), nil
}

// VerifyPassword compares a candidate plaintext password against a stored value.
// Supports both bcrypt hashes and legacy plaintext entries (constant-time SHA-256 compare)
// for transparent backward-compatible migration.
func VerifyPassword(stored, candidate string) bool {
	if stored == "" || candidate == "" {
		return false
	}
	if IsPasswordHash(stored) {
		return bcrypt.CompareHashAndPassword([]byte(stored), []byte(candidate)) == nil
	}
	a := sha256.Sum256([]byte(stored))
	b := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

type encryptedBackupEnvelope struct {
	Version    int    `json:"version"`
	KDF        string `json:"kdf"`
	Cipher     string `json:"cipher"`
	Salt       string `json:"salt"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

// EncryptBackup encrypts arbitrary config bytes using scrypt + AES-256-GCM.
func EncryptBackup(plaintext []byte, passphrase string) ([]byte, error) {
	if len(passphrase) < 6 {
		return nil, fmt.Errorf("加密口令长度至少 6 位")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("生成盐值失败: %w", err)
	}
	key, err := scrypt.Key([]byte(passphrase), salt, 32768, 8, 1, 32)
	if err != nil {
		return nil, fmt.Errorf("密钥派生失败: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("生成随机数失败: %w", err)
	}
	ct := gcm.Seal(nil, nonce, plaintext, []byte("cftunnelX-backup-v1"))
	env := encryptedBackupEnvelope{
		Version:    backupFormatVersion,
		KDF:        "scrypt-32768-8-1",
		Cipher:     "aes-256-gcm",
		Salt:       base64.StdEncoding.EncodeToString(salt),
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		Ciphertext: base64.StdEncoding.EncodeToString(ct),
	}
	return json.MarshalIndent(env, "", "  ")
}

// DecryptBackup decrypts an envelope produced by EncryptBackup.
func DecryptBackup(blob []byte, passphrase string) ([]byte, error) {
	if passphrase == "" {
		return nil, fmt.Errorf("解密口令不能为空")
	}
	var env encryptedBackupEnvelope
	if err := json.Unmarshal(blob, &env); err != nil {
		return nil, fmt.Errorf("备份文件格式无效: %w", err)
	}
	if env.Version != backupFormatVersion || env.Cipher != "aes-256-gcm" {
		return nil, fmt.Errorf("不支持的备份加密版本: %d (%s)", env.Version, env.Cipher)
	}
	salt, err := base64.StdEncoding.DecodeString(env.Salt)
	if err != nil || len(salt) < 8 {
		return nil, fmt.Errorf("备份盐值无效")
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil {
		return nil, fmt.Errorf("备份 nonce 无效")
	}
	ct, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("备份密文无效")
	}
	key, err := scrypt.Key([]byte(passphrase), salt, 32768, 8, 1, 32)
	if err != nil {
		return nil, fmt.Errorf("密钥派生失败: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, fmt.Errorf("备份 nonce 长度不匹配")
	}
	plain, err := gcm.Open(nil, nonce, ct, []byte("cftunnelX-backup-v1"))
	if err != nil {
		return nil, fmt.Errorf("解密失败（口令错误或备份已损坏）")
	}
	return plain, nil
}
