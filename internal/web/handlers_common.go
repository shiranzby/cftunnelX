package web

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/daemon"
	"github.com/shiranzby/cftunnelX/internal/logutil"
	"github.com/shiranzby/cftunnelX/internal/relay"
)

// netDialTimeout 包装 net.DialTimeout
func netDialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	return net.DialTimeout(network, address, timeout)
}

// netLookupHost 包装 net.LookupHost
func netLookupHost(host string) ([]string, error) {
	return net.LookupHost(host)
}

// extractPortFromService 从 service 字符串提取端口
func extractPortFromService(service string) string {
	raw := strings.TrimSpace(service)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	case "ssh":
		return "22"
	default:
		return ""
	}
}

// checkCloudflaredReadOnly 只读检测 cloudflared（不下载）
func checkCloudflaredReadOnly() map[string]interface{} {
	result := map[string]interface{}{
		"installed": false,
		"running":   false,
	}
	// 检查配置中的路径
	cfg, err := config.Load()
	if err == nil && cfg.Cloudflared.Path != "" {
		if _, err := os.Stat(cfg.Cloudflared.Path); err == nil {
			result["installed"] = true
			result["path"] = cfg.Cloudflared.Path
			// 获取版本
			if out, err := hiddenCommand(cfg.Cloudflared.Path, "version").CombinedOutput(); err == nil {
				result["version"] = strings.TrimSpace(string(out))
			}
		}
	}
	// 检查默认下载位置
	binPath := daemon.CloudflaredPath()
	if binPath != "" {
		if _, err := os.Stat(binPath); err == nil {
			result["installed"] = true
			result["path"] = binPath
			if out, err := hiddenCommand(binPath, "version").CombinedOutput(); err == nil {
				result["version"] = strings.TrimSpace(string(out))
			}
		}
	}
	// 检查便携版内置位置
	if p, ok := daemon.BundledCloudflaredPath(); ok {
		result["installed"] = true
		result["path"] = p
		result["bundled"] = true
		if out, err := hiddenCommand(p, "version").CombinedOutput(); err == nil {
			result["version"] = strings.TrimSpace(string(out))
		}
	}
	// 检查系统 PATH
	if p, err := exec.LookPath("cloudflared"); err == nil {
		result["installed"] = true
		result["path"] = p
		if out, err := hiddenCommand(p, "version").CombinedOutput(); err == nil {
			result["version"] = strings.TrimSpace(string(out))
		}
	}
	// 运行状态：汇总多隧道 / 旧版单隧道 / 免域名三种 PID 文件。
	// 只用 daemon.Running()（仅读 cloudflared.pid）会导致本接口与
	// /api/status 的 RunningTunnels() 给出相反结论。
	if inst := daemon.AnyRunning(); inst.Running {
		result["running"] = true
		result["pid"] = inst.PID
		result["scope"] = inst.Scope
		result["pid_file"] = inst.PidFile
	}
	return result
}

// ========== 状态查询 ==========

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg, err := config.Load()
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}

	result := map[string]interface{}{
		"cloud": nil,
		"relay": nil,
		"quick": nil,
	}

	// 多隧道状态
	runningTunnels := daemon.RunningTunnels()
	tunnels := make([]map[string]interface{}, 0, len(cfg.Tunnels))
	for _, t := range cfg.Tunnels {
		pid := 0
		running := false
		if p, ok := runningTunnels[t.ID]; ok {
			pid = p
			running = true
		}
		// 健康快照来自后台探测器（内存读，不影响本接口的响应速度）
		hs := daemon.HealthOf(t.ID)
		routes := make([]map[string]interface{}, 0, len(t.Routes))
		for _, r := range t.Routes {
			routes = append(routes, map[string]interface{}{
				"name": r.Name, "hostname": r.Hostname, "service": r.Service, "auth": r.Auth != nil,
			})
		}
		tunnels = append(tunnels, map[string]interface{}{
			"tunnel_id":   t.ID,
			"tunnel_name": t.Name,
			"running":     running,
			"pid":         pid,
			"routes":      routes,

			// ---- 以下为「隧道可用性」字段，只增不改 ----
			// running 只代表进程存在；连接是否活着要看 health / connectors。
			// 这两者在"边缘不可达但进程不退出"时会分叉，正是本组字段存在的原因。
			"health":             hs.Health,
			"connectors":         hs.Connectors,
			"colos":              hs.Colos,
			"last_registered_at": hs.LastRegisteredAt,
			"last_checked_at":    hs.LastCheckedAt,
			"restart_count_24h":  hs.RestartCount24h,
			"health_detail":      hs.Detail,
		})
	}
	if len(tunnels) > 0 {
		// 统计运行中的隧道数和总路由数
		runningCount := 0
		totalRoutes := 0
		for _, t := range tunnels {
			if t["running"].(bool) {
				runningCount++
			}
			if rs, ok := t["routes"].([]map[string]interface{}); ok {
				totalRoutes += len(rs)
			}
		}
		result["cloud"] = map[string]interface{}{
			"tunnels":       tunnels,
			"tunnel_count":  len(tunnels),
			"running_count": runningCount,
			"total_routes":  totalRoutes,
		}
	} else if cfg.Tunnel.ID != "" {
		// 向后兼容单隧道
		running := daemon.Running()
		pid := 0
		if running {
			pid = daemon.PID()
		}
		routes := make([]map[string]interface{}, 0, len(cfg.Routes))
		for _, r := range cfg.Routes {
			routes = append(routes, map[string]interface{}{
				"name": r.Name, "hostname": r.Hostname, "service": r.Service, "auth": r.Auth != nil,
			})
		}
		hs := daemon.HealthOf(cfg.Tunnel.ID)
		result["cloud"] = map[string]interface{}{
			"tunnels": []map[string]interface{}{{
				"tunnel_id": cfg.Tunnel.ID, "tunnel_name": cfg.Tunnel.Name,
				"running": running, "pid": pid, "routes": routes,

				"health":             hs.Health,
				"connectors":         hs.Connectors,
				"last_registered_at": hs.LastRegisteredAt,
				"last_checked_at":    hs.LastCheckedAt,
				"restart_count_24h":  hs.RestartCount24h,
				"health_detail":      hs.Detail,
			}},
		}
	}

	if srv, _ := cfg.Relay.ActiveRelayEndpoint(); srv != "" {
		running := relay.Running()
		pid := 0
		if running {
			pid = relay.PID()
		}
		rules := make([]map[string]interface{}, 0, len(cfg.Relay.Rules))
		for _, r := range cfg.Relay.Rules {
			rules = append(rules, map[string]interface{}{
				"name":        r.Name,
				"proto":       r.Proto,
				"local_port":  r.LocalPort,
				"remote_port": r.RemotePort,
				"domain":      r.Domain,
				"visitor":     r.Visitor,
				"auth":        r.AuthEnabled(),
			})
		}
		result["relay"] = map[string]interface{}{
			"server":         srv,
			"active_profile": cfg.Relay.ActiveProfile,
			"running":        running,
			"pid":            pid,
			"rules":          rules,
		}
	}

	// 免域名模式状态
	quickRunning := daemon.QuickRunning()
	result["quick"] = map[string]interface{}{
		"running": quickRunning,
		"url":     daemon.QuickURL(),
		"pid":     daemon.QuickPID(),
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	result["system"] = map[string]interface{}{
		"mode":          modeName(),
		"started_at":    s.started.Format("2006-01-02 15:04:05"),
		"uptime_sec":    int64(time.Since(s.started).Seconds()),
		"local_ips":     localIPs(),
		"web_running":   true,
		"web_port":      s.listenPort(),
		"cloud_running": len(runningTunnels) > 0 || daemon.Running(),
		"relay_running": relay.Running(),
		"cpu":           runtime.NumCPU(),
		"goroutines":    runtime.NumGoroutine(),
		"memory_alloc":  ms.Alloc,
		"memory_sys":    ms.Sys,
		"kernel_memory": ms.Sys,
		"log_count":        logLineCount(logFilePath()),
		"health_events":    daemon.RecentHealthEvents(),
		"terminal_enabled": cfg.WebUI.IsRemoteTerminalEnabled(),
		"notify_enabled":   cfg.Notify.Enabled,
		// 汇总后的隧道可用性。cloud_running 只说明"有进程在跑"，
		// tunnel_health 才回答"公网到底通不通"。
		"tunnel_health": daemon.OverallHealthOf(),
		"traffic": map[string]interface{}{
			"active_connections": runningCount(runningTunnels) + boolInt(relay.Running()),
			"upload_speed":       int64(0),
			"download_speed":     int64(0),
			"upload_total":       int64(0),
			"download_total":     int64(0),
			"cpu_usage":          runtime.NumGoroutine(),
			"memory_usage":       ms.Alloc,
			"kernel_memory":      ms.Sys,
		},
	}

	writeOK(w, result)
}

func runningCount(items map[string]int) int {
	n := 0
	for _, pid := range items {
		if pid > 0 {
			n++
		}
	}
	return n
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// ========== 版本信息 ==========

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeOK(w, map[string]string{
		"version": s.version,
		"go":      runtime.Version(),
		"os":      runtime.GOOS + "/" + runtime.GOARCH,
	})
}

// ========== 日志 ==========

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	logPath := logFilePath()
	if r.Method == http.MethodDelete {
		if err := os.WriteFile(logPath, []byte{}, 0644); err != nil {
			writeError(w, 500, err.Error())
			return
		}
		writeOK(w, map[string]string{"status": "cleared"})
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, 405, "method not allowed")
		return
	}
	if _, err := os.Stat(logPath); os.IsNotExist(err) {
		ensureBootLog(s.version, s.listenPort())
	} else if err == nil {
		if info, statErr := os.Stat(logPath); statErr == nil && info.Size() == 0 {
			ensureBootLog(s.version, s.listenPort())
		}
	}

	limit := 200
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 {
			limit = n
		}
	}

	lines, err := readLogTailLines(logPath, limit)
	if err != nil {
		ensureBootLog(s.version, s.listenPort())
		lines, err = readLogTailLines(logPath, limit)
		if err == nil {
			writeOK(w, map[string]interface{}{
				"lines": lines,
				"path":  logPath,
			})
			return
		}
		writeOK(w, map[string]interface{}{
			"lines": []string{},
			"path":  logPath,
		})
		return
	}
	if len(lines) == 0 {
		ensureBootLog(s.version, s.listenPort())
		lines, _ = readLogTailLines(logPath, limit)
	}
	writeOK(w, map[string]interface{}{
		"lines": lines,
		"path":  logPath,
	})
}

// OpenBrowser 打开浏览器
func (s *Server) OpenBrowser(url string) {
	_ = openBrowserURL(url)
}

// ========== 日志时间戳工具 ==========

// ts 返回带时间戳的日志前缀 [2026-07-03 23:05:40]
func ts() string {
	return logutil.Timestamp()
}

// logLine 向日志文件写入一行带时间戳的日志
func logLine(msg string, args ...interface{}) {
	logutil.Write(logFilePath(), "INFO", msg, args...)
}

func modeName() string {
	if config.Portable() {
		return "relative"
	}
	if runtime.GOOS == "windows" {
		return "windows"
	}
	return "service"
}

func localIPs() []string {
	seen := map[string]bool{}
	ips := make([]string, 0, 4)
	if conn, err := net.DialTimeout("udp", "8.8.8.8:80", 500*time.Millisecond); err == nil {
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			if ip := addr.IP.To4(); ip != nil && usableLocalIP(ip) {
				ips = append(ips, ip.String())
				seen[ip.String()] = true
			}
		}
		conn.Close()
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ips
	}
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		ip := ipNet.IP.To4()
		if ip == nil {
			continue
		}
		s := ip.String()
		if usableLocalIP(ip) && !seen[s] {
			ips = append(ips, s)
			seen[s] = true
		}
	}
	return ips
}

func usableLocalIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if ip[0] == 169 && ip[1] == 254 {
		return false
	}
	return true
}

func logLineCount(path string) int {
	lines, err := readLogTailLines(path, 1000)
	if err != nil {
		return 0
	}
	return len(lines)
}

func readLogTailLines(path string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	readSize := int64(limit * 512)
	if readSize < 64*1024 {
		readSize = 64 * 1024
	}
	if readSize > 1024*1024 {
		readSize = 1024 * 1024
	}
	if readSize > stat.Size() {
		readSize = stat.Size()
	}
	offset := stat.Size() - readSize
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lines := make([]string, 0, limit)
	first := offset > 0
	for scanner.Scan() {
		if first {
			first = false
			continue
		}
		line := logutil.NormalizeLine(scanner.Text())
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if len(lines) > limit {
			copy(lines, lines[len(lines)-limit:])
			lines = lines[:limit]
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return lines, nil
}
