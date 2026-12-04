package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shiranzby/cftunnelX/internal/config"
)

func TestDispatcherWebhookSignAndCooldown(t *testing.T) {
	var hits atomic.Int32
	var gotSig string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotSig = r.Header.Get("X-CftunnelX-Signature")
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := NewDispatcher()
	cfg := config.NotifyConfig{
		Enabled:     true,
		CooldownSec: 60,
		Channels: []config.NotifyChannel{{
			Name: "ops", Type: "webhook", Enabled: true, URL: srv.URL, Secret: "my-secret",
		}},
	}
	ev := Event{
		Type: "health_degraded", Severity: "critical",
		TunnelID: "t1", TunnelName: "main", FromState: "healthy", ToState: "stalled",
		Title: "隧道断连", Message: "connectors=0", Time: time.Now(),
	}

	if errs := d.Dispatch(context.Background(), cfg, ev); len(errs) > 0 {
		t.Fatalf("首次推送不应失败: %v", errs)
	}
	if hits.Load() != 1 || !strings.HasPrefix(gotSig, "sha256=") {
		t.Fatalf("hits=%d sig=%q", hits.Load(), gotSig)
	}
	// 冷却期内重复事件应去重
	if errs := d.Dispatch(context.Background(), cfg, ev); len(errs) > 0 {
		t.Fatalf("冷却去重不应报错: %v", errs)
	}
	if hits.Load() != 1 {
		t.Fatalf("冷却期内不应重复推送，hits=%d", hits.Load())
	}
}

func TestDispatcherFeishuDingTalkTelegram(t *testing.T) {
	var lastBody string
	var lastPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		lastBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := NewDispatcher()
	ev := Event{Type: "test", Title: "测试告警", Message: "hello", Time: time.Now()}

	// Feishu
	if err := d.SendChannel(context.Background(), config.NotifyChannel{
		Name: "fs", Type: "feishu", Enabled: true, URL: srv.URL, Secret: "sec",
	}, ev); err != nil {
		t.Fatalf("飞书推送失败: %v", err)
	}
	var fsPayload map[string]interface{}
	if err := json.Unmarshal([]byte(lastBody), &fsPayload); err != nil || fsPayload["sign"] == "" {
		t.Fatalf("飞书负载缺少签名: %s", lastBody)
	}

	// DingTalk
	if err := d.SendChannel(context.Background(), config.NotifyChannel{
		Name: "dt", Type: "dingtalk", Enabled: true, URL: srv.URL, Secret: "sec",
	}, ev); err != nil {
		t.Fatalf("钉钉推送失败: %v", err)
	}
	if !strings.Contains(lastBody, "测试告警") {
		t.Fatalf("钉钉负载内容异常: %s", lastBody)
	}

	// Telegram
	if err := d.SendChannel(context.Background(), config.NotifyChannel{
		Name: "tg", Type: "telegram", Enabled: true, URL: srv.URL, BotToken: "123:abc", ChatID: "999",
	}, ev); err != nil {
		t.Fatalf("Telegram 推送失败: %v", err)
	}
	if !strings.Contains(lastPath, "/sendMessage") {
		t.Fatalf("Telegram 路径异常: %s", lastPath)
	}
}
