package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shiranzby/cftunnelX/internal/config"
)

// 会话 Cookie 机制
//
// 为什么需要这一层：去掉 WWW-Authenticate 后，浏览器不再自动保存/附带 Basic 凭据。
// 仅靠前端把凭据存进 sessionStorage 并不够 —— 浏览器发起的导航请求
// （location.href、地址栏回车、刷新、书签打开）不会带任何自定义头，
// 于是登录成功后跳转主页又被判定为未认证，形成死循环。
//
// 因此改用服务端签发的会话 Cookie：登录一次、长期免登录，
// 导航请求与页面内 fetch 都能通过认证。
//
// 设计要点：
//   - 令牌落盘持久化，服务重启后免登录继续有效（满足"一台机器认证一次"）
//   - 绑密码指纹，改密码后旧令牌立即失效
//   - HttpOnly 防 XSS 读取；SameSite=Lax 允许从外部链接进入时携带
//   - 不设 Secure：面板常通过 http:// 局域网 IP 访问

const (
	sessionCookieName = "cft_session"
	// 会话有效期 365 天。对自托管面板而言，浏览器本地保存凭据本就是常态，
	// 过短的有效期只会迫使用户反复登录，得不偿失。
	// 真正的失效触发点是改密码或关闭认证，而不是时间。
	sessionTTL = 365 * 24 * time.Hour
)

// sessionEntry 是落盘的单条会话。
type sessionEntry struct {
	Username  string `json:"username"`
	CredFP    string `json:"cred_fp"`
	ExpiresAt int64  `json:"expires_at"`
}

var (
	// sessionMu 保护会话文件的读写。并发请求会同时命中，
	// 因此 load/save 必须成对加锁。
	sessionMu sync.Mutex
)

// credFingerprint 由账号+密码派生，用于让改密码立即作废所有旧会话。
// 用 SHA-256 而非明文存储密码摘要，避免离线爆破。
func credFingerprint(username, password string) string {
	sum := sha256.Sum256([]byte(username + "\x00" + password))
	return hex.EncodeToString(sum[:])
}

// sessionStorePath 返回会话持久化文件路径。
// 每次都重新解析 config.Dir()，不缓存 —— 测试会反复切换临时配置目录，
// 缓存路径会导致后续用例写到已删除的目录。
func sessionStorePath() string {
	return filepath.Join(config.Dir(), "web_sessions.json")
}

// loadSessions 读取持久化会话；文件不存在或损坏时返回空集合。
// 损坏不应导致面板无法启动。
func loadSessions() map[string]sessionEntry {
	out := make(map[string]sessionEntry)
	b, err := os.ReadFile(sessionStorePath())
	if err != nil {
		return out
	}
	// 容忍部分损坏：逐条解析，坏行跳过
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := parseEntryLine(line)
		if ok {
			out[k] = v
		}
	}
	return out
}

// parseEntryLine 解析 "hash<TAB>json" 形式的单行。
func parseEntryLine(line string) (string, sessionEntry, bool) {
	tab := strings.IndexByte(line, '\t')
	if tab <= 0 {
		return "", sessionEntry{}, false
	}
	key := line[:tab]
	rest := line[tab+1:]
	var e sessionEntry
	if err := json.Unmarshal([]byte(rest), &e); err != nil {
		return "", sessionEntry{}, false
	}
	if e.CredFP == "" || e.ExpiresAt <= 0 {
		return "", sessionEntry{}, false
	}
	return key, e, true
}

const maxPersistedSessions = 64

// saveSessions 原子写入：使用 encoding/json 安全序列化、先写临时文件再改名，
// 避免特殊字符破坏文件格式或进程中断留下半截文件。
func saveSessions(m map[string]sessionEntry) {
	now := time.Now().Unix()
	type kv struct {
		k string
		v sessionEntry
	}
	items := make([]kv, 0, len(m))
	for k, v := range m {
		if v.ExpiresAt < now {
			continue // 过期的不再落盘
		}
		items = append(items, kv{k: k, v: v})
	}
	// 上限裁剪：保留最近过期的最多 maxPersistedSessions 条
	if len(items) > maxPersistedSessions {
		sort.Slice(items, func(i, j int) bool {
			return items[i].v.ExpiresAt > items[j].v.ExpiresAt
		})
		items = items[:maxPersistedSessions]
	}

	var sb strings.Builder
	for _, it := range items {
		encoded, err := json.Marshal(it.v)
		if err != nil {
			continue
		}
		sb.WriteString(it.k)
		sb.WriteByte('\t')
		sb.Write(encoded)
		sb.WriteByte('\n')
	}
	p := sessionStorePath()
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "web_sessions-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if _, err := tmp.WriteString(sb.String()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, p); err != nil {
		_ = os.Remove(tmpPath)
	}
}

// newSessionToken 生成不可预测的随机会话令牌（熵源失败时 fail-closed）。
func newSessionToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("web: crypto/rand.Read failed: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// sessionHash 对令牌做摘要后再作为存储 key，避免令牌原文落盘。
func sessionHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// createSession 签发会话令牌并持久化。
func createSession(username, password string) string {
	token := newSessionToken()
	sessionMu.Lock()
	defer sessionMu.Unlock()

	m := loadSessions()
	// 顺手清理过期会话
	nowSec := time.Now().Unix()
	for k, v := range m {
		if v.ExpiresAt < nowSec {
			delete(m, k)
		}
	}
	m[sessionHash(token)] = sessionEntry{
		Username:  username,
		CredFP:    credFingerprint(username, password),
		ExpiresAt: time.Now().Add(sessionTTL).Unix(),
	}
	saveSessions(m)
	return token
}

// validSession 校验令牌。用户名、密码指纹与过期时间任一不符即失效，
// 因此改密码或改用户名都会强制重新登录。
func validSession(token, username, password string) bool {
	if token == "" || username == "" {
		return false
	}
	sessionMu.Lock()
	defer sessionMu.Unlock()

	key := sessionHash(token)
	m := loadSessions()
	e, ok := m[key]
	if !ok {
		return false
	}
	if e.ExpiresAt < time.Now().Unix() {
		delete(m, key)
		saveSessions(m)
		return false
	}
	if subtle.ConstantTimeCompare([]byte(e.Username), []byte(username)) != 1 {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(e.CredFP), []byte(credFingerprint(username, password))) != 1 {
		return false
	}
	return true
}

// invalidateSessionsFor 在改密码 / 关闭认证时清空所有会话。
func invalidateSessionsFor(username string) {
	sessionMu.Lock()
	defer sessionMu.Unlock()
	m := loadSessions()
	changed := false
	for k, v := range m {
		if username == "" || v.Username == username {
			delete(m, k)
			changed = true
		}
	}
	// 无变化时不落盘：该函数在未认证分支会被每个请求触发，
	// 空写会造成无谓的磁盘 IO。
	if changed {
		saveSessions(m)
	}
}

// revokeSessionToken 吊销单条会话（主动登出用）。
func revokeSessionToken(token string) {
	if token == "" {
		return
	}
	sessionMu.Lock()
	defer sessionMu.Unlock()
	m := loadSessions()
	key := sessionHash(token)
	if _, ok := m[key]; ok {
		delete(m, key)
		saveSessions(m)
	}
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// setSessionCookie 下发会话 Cookie。
func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
}

// clearSessionCookie 清除会话（登出、改密码或关闭认证时）。
func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

// requestHasValidSession 判断请求是否带有效会话。
func requestHasValidSession(r *http.Request, username, password string) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return false
	}
	return validSession(c.Value, username, password)
}
