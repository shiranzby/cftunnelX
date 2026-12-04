package audit

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRecordAndListAudit(t *testing.T) {
	p := filepath.Join(t.TempDir(), "audit.jsonl")
	SetPathForTest(p)
	defer SetPathForTest("")

	Record(Entry{IP: "127.0.0.1", User: "admin", Action: "route.create", Target: "app", Status: "ok"})
	Record(Entry{IP: "203.0.113.5", User: "admin", Action: "terminal.exec", Status: "denied", Detail: "remote disabled"})

	list, err := List(10)
	if err != nil {
		t.Fatalf("List 失败: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("期望 2 条，实际 %d", len(list))
	}
	if list[0].Action != "terminal.exec" || list[1].Action != "route.create" {
		t.Fatalf("顺序应为最新在前: %+v", list)
	}
}

func TestSanitizeCommand(t *testing.T) {
	in := "cftunnelX relay init --server 1.2.3.4:7000 --token supersecret123 --auth admin:pass99"
	got := SanitizeCommand(in)
	if strings.Contains(got, "supersecret123") || strings.Contains(got, "pass99") {
		t.Fatalf("敏感凭据未脱敏: %s", got)
	}
}
