package logutil

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	// 仅匹配已知日志级别前缀，避免把正文中开头的全大写词（HTTP/DNS/TLS/SSH/API）误吞成级别
	bracketRe = regexp.MustCompile(`^\[(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})\]\s*(?:(INFO|INF|WARN|WRN|WARNING|ERROR|ERR|DEBUG)\s+)?(.*)$`)
	isoRe     = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.\d+)?Z\s+([A-Z]+)\s*(.*)$`)
	writeMu   sync.Mutex
)

func Timestamp() string {
	return time.Now().Format("[2006-01-02 15:04:05]")
}

func sanitizeSingleLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func Format(level, msg string) string {
	msg = sanitizeSingleLine(msg)
	level = normalizeLevel(level, msg)
	return fmt.Sprintf("%s%s %s", Timestamp(), level, msg)
}

func Write(path, level, format string, args ...interface{}) {
	line := Format(level, fmt.Sprintf(format, args...))
	fmt.Println(line)
	Append(path, line)
}

func Append(path, line string) {
	if path == "" {
		return
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	_ = os.MkdirAll(filepath.Dir(path), 0700)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(NormalizeLine(line) + "\n")
	_ = f.Close()
}

func NormalizeLine(line string) string {
	line = sanitizeSingleLine(strings.TrimPrefix(line, "\ufeff"))
	if line == "" {
		return ""
	}
	if m := bracketRe.FindStringSubmatch(line); m != nil {
		level := normalizeLevel(m[2], m[3])
		return fmt.Sprintf("[%s]%s %s", m[1], level, strings.TrimSpace(m[3]))
	}
	if m := isoRe.FindStringSubmatch(line); m != nil {
		ts := strings.Replace(m[1], "T", " ", 1)
		if parsed, err := time.Parse(time.RFC3339, m[1]+"Z"); err == nil {
			ts = parsed.Local().Format("2006-01-02 15:04:05")
		}
		level := normalizeLevel(m[2], m[3])
		return fmt.Sprintf("[%s]%s %s", ts, level, strings.TrimSpace(m[3]))
	}
	return Format("", line)
}

func NormalizeLines(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if n := NormalizeLine(line); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func normalizeLevel(level, msg string) string {
	level = strings.ToUpper(strings.TrimSpace(level))
	switch level {
	case "INF":
		return "INFO"
	case "WRN", "WARNING":
		return "WARN"
	case "ERR":
		return "ERROR"
	case "INFO", "WARN", "ERROR", "DEBUG":
		return level
	}
	upper := strings.ToUpper(msg)
	switch {
	case strings.Contains(upper, "ERROR") || strings.Contains(upper, "FAILED") || strings.Contains(msg, "失败") || strings.Contains(msg, "错误"):
		return "ERROR"
	case strings.Contains(upper, "WARN") || strings.Contains(msg, "警告"):
		return "WARN"
	case strings.Contains(upper, "DEBUG"):
		return "DEBUG"
	default:
		return "INFO"
	}
}

const maxWriterBuf = 64 * 1024

type Writer struct {
	Path  string
	Level string
	mu    sync.Mutex
	buf   bytes.Buffer
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			if w.buf.Len() > maxWriterBuf {
				line := strings.TrimRight(w.buf.String(), "\r")
				w.buf.Reset()
				w.emit(line)
			}
			break
		}
		line := strings.TrimRight(string(data[:i]), "\r")
		w.buf.Next(i + 1)
		w.emit(line)
	}
	return len(p), nil
}

func (w *Writer) emit(line string) {
	if strings.TrimSpace(line) == "" {
		return
	}
	if w.Level != "" && !bracketRe.MatchString(line) && !isoRe.MatchString(line) {
		Append(w.Path, Format(w.Level, line))
		return
	}
	Append(w.Path, NormalizeLine(line))
}
