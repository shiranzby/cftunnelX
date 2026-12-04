package audit

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/shiranzby/cftunnelX/internal/config"
)

const (
	maxAuditFileBytes = 2 * 1024 * 1024 // 2 MiB
	defaultListLimit  = 100
	maxListLimit      = 500
)

// Entry represents a single structured security audit log event.
type Entry struct {
	Time   string `json:"time"`
	IP     string `json:"ip,omitempty"`
	User   string `json:"user,omitempty"`
	Action string `json:"action"`
	Target string `json:"target,omitempty"`
	Status string `json:"status"` // ok | denied | error
	Detail string `json:"detail,omitempty"`
}

var (
	mu           sync.Mutex
	pathOverride string
)

// SetPathForTest overrides the audit log file path (for unit tests).
func SetPathForTest(p string) {
	mu.Lock()
	pathOverride = p
	mu.Unlock()
}

// FilePath returns the path to the audit JSONL file.
func FilePath() string {
	mu.Lock()
	p := pathOverride
	mu.Unlock()
	if p != "" {
		return p
	}
	return filepath.Join(config.LogDir(), "audit.jsonl")
}

// Record appends an audit event to the JSONL log (0600, thread-safe, rotated at 2 MiB).
func Record(e Entry) {
	if e.Time == "" {
		e.Time = time.Now().Format(time.RFC3339)
	}
	if e.Status == "" {
		e.Status = "ok"
	}
	e.Detail = sanitizeInline(e.Detail, 300)
	e.Target = sanitizeInline(e.Target, 200)
	e.Action = sanitizeInline(e.Action, 80)

	raw, err := json.Marshal(e)
	if err != nil {
		return
	}
	raw = append(raw, '\n')

	mu.Lock()
	defer mu.Unlock()

	p := FilePathUnlocked()
	_ = os.MkdirAll(filepath.Dir(p), 0700)
	if info, err := os.Stat(p); err == nil && info.Size() >= maxAuditFileBytes {
		_ = os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	_, _ = f.Write(raw)
	_ = f.Close()
}

func FilePathUnlocked() string {
	if pathOverride != "" {
		return pathOverride
	}
	return filepath.Join(config.LogDir(), "audit.jsonl")
}

// List returns the latest audit entries (newest first).
func List(limit int) ([]Entry, error) {
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}

	mu.Lock()
	p := FilePathUnlocked()
	f, err := os.Open(p)
	mu.Unlock()
	if err != nil {
		if os.IsNotExist(err) {
			return []Entry{}, nil
		}
		return nil, err
	}
	defer f.Close()

	var all []Entry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e Entry
		if err := json.Unmarshal([]byte(line), &e); err == nil {
			all = append(all, e)
		}
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	// Reverse to newest-first
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	if all == nil {
		return []Entry{}, nil
	}
	return all, nil
}

var secretFlagRe = regexp.MustCompile(`(?i)(--?(?:token|pass|password|auth|secret|key)(?:=|\s+))(\S+)`)
var secretKVRe = regexp.MustCompile(`(?i)((?:token|pass|password|secret|api_key)\s*[=:]\s*)(\S+)`)

// SanitizeCommand redacts obvious credential flags/values before storing in audit logs.
func SanitizeCommand(cmd string) string {
	s := secretFlagRe.ReplaceAllString(cmd, "${1}***")
	s = secretKVRe.ReplaceAllString(s, "${1}***")
	return sanitizeInline(s, 200)
}

func sanitizeInline(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if maxLen > 0 && len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}
