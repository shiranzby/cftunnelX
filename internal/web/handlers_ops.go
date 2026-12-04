package web

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/shiranzby/cftunnelX/internal/audit"
	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/notify"
	"gopkg.in/yaml.v3"
)

// ========== 审计日志 ==========

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	entries, err := audit.List(limit)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeOK(w, entries)
}

// ========== 告警通知配置 ==========

type notifyChannelView struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Enabled     bool   `json:"enabled"`
	URL         string `json:"url,omitempty"`
	HasSecret   bool   `json:"has_secret"`
	HasBotToken bool   `json:"has_bot_token"`
	ChatID      string `json:"chat_id,omitempty"`
}

func (s *Server) handleNotify(w http.ResponseWriter, r *http.Request) {
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	switch r.Method {
	case http.MethodGet:
		channels := make([]notifyChannelView, 0, len(cfg.Notify.Channels))
		for _, ch := range cfg.Notify.Channels {
			channels = append(channels, notifyChannelView{
				Name:        ch.Name,
				Type:        ch.Type,
				Enabled:     ch.Enabled,
				URL:         ch.URL,
				HasSecret:   ch.Secret != "",
				HasBotToken: ch.BotToken != "",
				ChatID:      ch.ChatID,
			})
		}
		cooldown := cfg.Notify.CooldownSec
		if cooldown <= 0 {
			cooldown = 300
		}
		threshold := cfg.Notify.RestartThreshold24h
		if threshold <= 0 {
			threshold = 5
		}
		writeOK(w, map[string]interface{}{
			"enabled":               cfg.Notify.Enabled,
			"cooldown_sec":          cooldown,
			"restart_threshold_24h": threshold,
			"channels":              channels,
		})

	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		var body struct {
			Enabled             bool                   `json:"enabled"`
			CooldownSec         int                    `json:"cooldown_sec"`
			RestartThreshold24h int                    `json:"restart_threshold_24h"`
			Channels            []config.NotifyChannel `json:"channels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, 400, "请求格式错误")
			return
		}
		// 保留未重新填写的敏感字段（Secret / BotToken）
		prevByName := make(map[string]config.NotifyChannel, len(cfg.Notify.Channels))
		for _, ch := range cfg.Notify.Channels {
			prevByName[ch.Name] = ch
		}
		cleaned := make([]config.NotifyChannel, 0, len(body.Channels))
		for _, ch := range body.Channels {
			ch.Name = strings.TrimSpace(ch.Name)
			ch.Type = strings.ToLower(strings.TrimSpace(ch.Type))
			ch.URL = strings.TrimSpace(ch.URL)
			ch.ChatID = strings.TrimSpace(ch.ChatID)
			if ch.Name == "" {
				continue
			}
			switch ch.Type {
			case "webhook", "telegram", "feishu", "lark", "dingtalk":
			default:
				writeError(w, 400, "不支持的通知渠道类型: "+ch.Type)
				return
			}
			if prev, ok := prevByName[ch.Name]; ok {
				if ch.Secret == "" {
					ch.Secret = prev.Secret
				}
				if ch.BotToken == "" {
					ch.BotToken = prev.BotToken
				}
			}
			cleaned = append(cleaned, ch)
		}
		if body.CooldownSec <= 0 {
			body.CooldownSec = 300
		}
		if body.RestartThreshold24h <= 0 {
			body.RestartThreshold24h = 5
		}
		cfg.Notify = config.NotifyConfig{
			Enabled:             body.Enabled,
			CooldownSec:         body.CooldownSec,
			RestartThreshold24h: body.RestartThreshold24h,
			Channels:            cleaned,
		}
		if err := cfg.Save(); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		s.setCfg(cfg)
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "notify.update", Status: "ok"})
		writeOK(w, map[string]string{"status": "ok"})

	default:
		writeError(w, 405, "method not allowed")
	}
}

func (s *Server) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	var body struct {
		ChannelName string `json:"channel_name"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)

	disp := notify.NewDispatcher()
	ev := notify.Event{
		Type:     "test",
		Severity: "info",
		Title:    "cftunnelX 告警通道测试",
		Message:  "这是一条来自 cftunnelX 的测试通知，用于验证推送配置是否正常。",
		Time:     time.Now(),
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	var sent int
	var errs []string
	for _, ch := range cfg.Notify.Channels {
		if body.ChannelName != "" && ch.Name != body.ChannelName {
			continue
		}
		if body.ChannelName == "" && !ch.Enabled {
			continue
		}
		sent++
		if err := disp.SendChannel(ctx, ch, ev); err != nil {
			errs = append(errs, ch.Name+": "+err.Error())
		}
	}
	if sent == 0 {
		writeError(w, 400, "没有找到可测试的已启用通知渠道")
		return
	}
	if len(errs) > 0 {
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "notify.test", Status: "error", Detail: strings.Join(errs, "; ")})
		writeError(w, 502, "部分通道推送失败: "+strings.Join(errs, "; "))
		return
	}
	audit.Record(audit.Entry{IP: webClientKey(r), Action: "notify.test", Status: "ok"})
	writeOK(w, map[string]interface{}{"status": "sent", "count": sent})
}

// ========== 配置备份与恢复 ==========

func (s *Server) handleBackupExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var body struct {
		Mode       string `json:"mode"`       // redacted (默认) | encrypted
		Passphrase string `json:"passphrase"` // mode=encrypted 时必填
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "请求格式错误")
		return
	}
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}

	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode == "" {
		mode = "redacted"
	}
	switch mode {
	case "redacted":
		out, err := yaml.Marshal(cfg.RedactedCopy())
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "backup.export", Target: "redacted", Status: "ok"})
		writeOK(w, map[string]string{
			"mode":     "redacted",
			"filename": "cftunnelX-config-redacted.yml",
			"content":  string(out),
		})

	case "encrypted":
		raw, err := yaml.Marshal(cfg)
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		enc, err := config.EncryptBackup(raw, body.Passphrase)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		audit.Record(audit.Entry{IP: webClientKey(r), Action: "backup.export", Target: "encrypted", Status: "ok"})
		writeOK(w, map[string]string{
			"mode":     "encrypted",
			"filename": "cftunnelX-backup.enc.json",
			"content":  string(enc),
		})

	default:
		writeError(w, 400, "不支持的导出模式（仅支持 redacted / encrypted）")
	}
}

func (s *Server) handleBackupImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, 405, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024*1024) // 1 MiB
	var body struct {
		Content    string `json:"content"`
		Passphrase string `json:"passphrase"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "请求格式错误")
		return
	}
	content := strings.TrimSpace(body.Content)
	if content == "" {
		writeError(w, 400, "备份内容不能为空")
		return
	}

	var yamlBytes []byte
	if strings.HasPrefix(content, "{") {
		dec, err := config.DecryptBackup([]byte(content), body.Passphrase)
		if err != nil {
			audit.Record(audit.Entry{IP: webClientKey(r), Action: "backup.import", Status: "denied", Detail: err.Error()})
			writeError(w, 400, err.Error())
			return
		}
		yamlBytes = dec
	} else {
		if strings.Contains(content, "***REDACTED***") {
			writeError(w, 400, "该文件为脱敏分享配置，包含 ***REDACTED*** 占位符，不能直接覆盖生产配置")
			return
		}
		yamlBytes = []byte(content)
	}

	var imported config.Config
	if err := yaml.Unmarshal(yamlBytes, &imported); err != nil {
		writeError(w, 400, "配置 YAML 解析失败: "+err.Error())
		return
	}
	if imported.Version <= 0 {
		imported.Version = 1
	}

	// 导入前备份当前磁盘配置以便回滚
	if prev, err := os.ReadFile(config.Path()); err == nil && len(prev) > 0 {
		_ = os.WriteFile(config.Path()+".bak", prev, 0600)
	}
	if err := imported.Save(); err != nil {
		writeError(w, 500, "保存导入配置失败: "+err.Error())
		return
	}
	reloaded, err := config.Load()
	if err == nil {
		s.setCfg(reloaded)
	}
	invalidateSessionsFor("")
	audit.Record(audit.Entry{IP: webClientKey(r), Action: "backup.import", Status: "ok"})
	writeOK(w, map[string]string{"status": "imported"})
}
