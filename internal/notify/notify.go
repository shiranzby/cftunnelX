package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shiranzby/cftunnelX/internal/config"
)

// Event represents an alert notification event from HealthMonitor or system actions.
type Event struct {
	Type       string    `json:"type"`                  // health_degraded | health_recovered | self_heal_restart | restart_threshold | test
	Severity   string    `json:"severity"`              // info | warning | critical
	TunnelID   string    `json:"tunnel_id,omitempty"`
	TunnelName string    `json:"tunnel_name,omitempty"`
	FromState  string    `json:"from_state,omitempty"`
	ToState    string    `json:"to_state,omitempty"`
	Title      string    `json:"title"`
	Message    string    `json:"message"`
	Time       time.Time `json:"time"`
}

// Dispatcher sends alert events to configured channels with cooldown deduplication.
type Dispatcher struct {
	client *http.Client

	mu       sync.Mutex
	lastSent map[string]time.Time
}

// NewDispatcher creates a notification dispatcher.
func NewDispatcher() *Dispatcher {
	return &Dispatcher{
		client:   &http.Client{Timeout: 10 * time.Second},
		lastSent: make(map[string]time.Time),
	}
}

// Dispatch evaluates cooldown and dispatches event to all enabled channels asynchronously/synchronously.
// Returns any per-channel delivery errors.
func (d *Dispatcher) Dispatch(ctx context.Context, cfg config.NotifyConfig, ev Event) []error {
	if !cfg.Enabled || len(cfg.Channels) == 0 {
		return nil
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}

	cooldown := time.Duration(cfg.CooldownSec) * time.Second
	if cooldown <= 0 {
		cooldown = 300 * time.Second
	}

	dedupKey := ev.Type + "|" + ev.TunnelID + "|" + ev.ToState
	if ev.Type != "test" && !d.allowAndStamp(dedupKey, cooldown, ev.Time) {
		return nil
	}

	var errs []error
	for _, ch := range cfg.Channels {
		if !ch.Enabled {
			continue
		}
		if err := d.SendChannel(ctx, ch, ev); err != nil {
			errs = append(errs, fmt.Errorf("[%s/%s] %w", ch.Type, ch.Name, err))
		}
	}
	return errs
}

func (d *Dispatcher) allowAndStamp(key string, cooldown time.Duration, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if prev, ok := d.lastSent[key]; ok && now.Sub(prev) < cooldown {
		return false
	}
	d.lastSent[key] = now
	if len(d.lastSent) > 256 {
		for k, t := range d.lastSent {
			if now.Sub(t) >= cooldown {
				delete(d.lastSent, k)
			}
		}
	}
	return true
}

// SendChannel sends an event to a single notification channel.
func (d *Dispatcher) SendChannel(ctx context.Context, ch config.NotifyChannel, ev Event) error {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	switch strings.ToLower(strings.TrimSpace(ch.Type)) {
	case "webhook":
		return d.sendWebhook(ctx, ch, ev)
	case "telegram":
		return d.sendTelegram(ctx, ch, ev)
	case "feishu", "lark":
		return d.sendFeishu(ctx, ch, ev)
	case "dingtalk":
		return d.sendDingTalk(ctx, ch, ev)
	default:
		return fmt.Errorf("不支持的通知渠道类型: %q", ch.Type)
	}
}

func formatTextBody(ev Event) string {
	var b strings.Builder
	b.WriteString("[cftunnelX] ")
	b.WriteString(ev.Title)
	if ev.TunnelName != "" {
		b.WriteString("\n隧道: " + ev.TunnelName)
	}
	if ev.FromState != "" || ev.ToState != "" {
		b.WriteString(fmt.Sprintf("\n状态: %s -> %s", ev.FromState, ev.ToState))
	}
	if ev.Message != "" {
		b.WriteString("\n详情: " + ev.Message)
	}
	b.WriteString("\n时间: " + ev.Time.Format("2006-01-02 15:04:05"))
	return b.String()
}

func (d *Dispatcher) sendWebhook(ctx context.Context, ch config.NotifyChannel, ev Event) error {
	target := strings.TrimSpace(ch.URL)
	if !isHTTPURL(target) {
		return fmt.Errorf("Webhook URL 无效")
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if secret := strings.TrimSpace(ch.Secret); secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(payload)
		req.Header.Set("X-CftunnelX-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	return d.doJSON(req)
}

func (d *Dispatcher) sendTelegram(ctx context.Context, ch config.NotifyChannel, ev Event) error {
	token := strings.TrimSpace(ch.BotToken)
	chatID := strings.TrimSpace(ch.ChatID)
	if token == "" || chatID == "" {
		return fmt.Errorf("Telegram 需要填写 bot_token 和 chat_id")
	}
	base := strings.TrimRight(strings.TrimSpace(ch.URL), "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	if !isHTTPURL(base) {
		return fmt.Errorf("Telegram API URL 无效")
	}
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", base, url.PathEscape(token))
	body, _ := json.Marshal(map[string]interface{}{
		"chat_id": chatID,
		"text":    formatTextBody(ev),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return d.doJSON(req)
}

func (d *Dispatcher) sendFeishu(ctx context.Context, ch config.NotifyChannel, ev Event) error {
	target := strings.TrimSpace(ch.URL)
	if !isHTTPURL(target) {
		return fmt.Errorf("飞书 Webhook URL 无效")
	}
	msg := map[string]interface{}{
		"msg_type": "text",
		"content": map[string]string{
			"text": formatTextBody(ev),
		},
	}
	if secret := strings.TrimSpace(ch.Secret); secret != "" {
		ts := strconv.FormatInt(ev.Time.Unix(), 10)
		// Feishu bot v2 sign: HMAC-SHA256(key = timestamp + "\n" + secret, data = "")
		mac := hmac.New(sha256.New, []byte(ts+"\n"+secret))
		msg["timestamp"] = ts
		msg["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	body, _ := json.Marshal(msg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return d.doJSON(req)
}

func (d *Dispatcher) sendDingTalk(ctx context.Context, ch config.NotifyChannel, ev Event) error {
	target := strings.TrimSpace(ch.URL)
	if !isHTTPURL(target) {
		return fmt.Errorf("钉钉 Webhook URL 无效")
	}
	if secret := strings.TrimSpace(ch.Secret); secret != "" {
		ts := strconv.FormatInt(ev.Time.UnixMilli(), 10)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(ts + "\n" + secret))
		sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target = fmt.Sprintf("%s%stimestamp=%s&sign=%s", target, sep, ts, url.QueryEscape(sign))
	}
	body, _ := json.Marshal(map[string]interface{}{
		"msgtype": "text",
		"text": map[string]string{
			"content": formatTextBody(ev),
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return d.doJSON(req)
}

func (d *Dispatcher) doJSON(req *http.Request) error {
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}
