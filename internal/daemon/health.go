package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/shiranzby/cftunnelX/internal/cfapi"
	"github.com/shiranzby/cftunnelX/internal/config"
	"github.com/shiranzby/cftunnelX/internal/notify"
)

// 隧道健康探测与自愈。
//
// 为什么需要这一层：
//
//	原先"隧道是否正常"只靠判断 cloudflared 进程是否存在（kill -0）。
//	但 cloudflared 在边缘不可达时是**指数退避无限重试、不退出**，
//	于是进程永远"活着"：进程存活与隧道可用在这类故障下完全脱钩，
//	面板/API/命令行全部显示 running，而公网已经 530/1033。
//
// 做法：以约 3 秒的间隔轮询 Cloudflare 的隧道活动连接列表（复用 keep-alive
// 连接池，单次请求很小），得到四态结论；确认断连后立即重启**那一条**隧道。
//
//	healthy  有活动连接           不动作
//	stalled  进程在，但 0 连接     连续确认后立即重启（只重启这一条）
//	blocked  Cloudflare 根本不可达  只记录，不重启（重启无效，徒增抖动）
//	unknown  无法判定（未运行/无凭据/无权限）不动作
//
// 关于 blocked 仍不重启：边缘 7844 整段不可达时，重启只能换来新一轮超时，
// 且会瞬断该隧道全部在途连接（含 SSH 路由）。这与"断连就重启"不矛盾 ——
// 能被重启解决的断连，前提是网络本身通、只是我方连接坏了。
type TunnelHealth string

const (
	HealthHealthy TunnelHealth = "healthy"
	HealthStalled TunnelHealth = "stalled"
	HealthBlocked TunnelHealth = "blocked"
	HealthUnknown TunnelHealth = "unknown"
)

// 探测与自愈参数。
//
// 用 var 而非 const：单元测试需要缩短间隔来验证判定逻辑。
// ⚠ 修改这些值应在 StartHealthMonitor 之前完成，运行期变更不保证生效。
var (
	// ProbeInterval 探测周期。接近实时；查询走 keep-alive 连接，
	// 单次是几十毫秒的小请求，这个频率在 Cloudflare 的接口配额内。
	ProbeInterval = 3 * time.Second
	// ProbeTimeout 单次 Cloudflare API 查询的超时。
	ProbeTimeout = 8 * time.Second
	// StalledConfirm 连续多少次探测都"无连接"才判定为真断连。
	// 取 2 是为了滤掉单次网络抖动的误报（约 3 秒），不是延迟策略。
	StalledConfirm = 2
	// RestartSettle 首次发现隧道在运行、以及每次重启之后，留给 cloudflared
	// 完成边缘注册的宽限时间。没有它，会在进程刚起来、还没注册完时就判死
	// 并杀掉，陷入"启动→3 秒后被杀→再启动"的死循环。
	RestartSettle = 15 * time.Second
	// HealthyStableFor 连续 healthy 达到该时长，才清零重启计数与退避。
	//
	// 必须"持续"而不是"一次"：偶发抖动造成的短暂 healthy 会让退避失效，
	// 一抖动又回到"立即重启"。
	HealthyStableFor = 60 * time.Second
	// RestartBackoff 连续重启却始终恢复不了时的退避梯度。
	//
	// 索引 = 本隧道自上次稳定健康以来已重启的次数：
	//   第 1 次 → 0（立即）      常见情况：重启一次就好
	//   第 2 次 → 0（立即）      覆盖"第一次恰好赶上坏时机"
	//   第 3 次 → 60s           从此开始怀疑重启是不是根本没用
	//   第 4 次 → 5min
	//   第 5 次起 → 15min（封顶）
	//
	// 为什么需要它：RestartSettle 只保证"不误杀启动中的进程"，不构成熔断。
	// 一旦故障是"重启解决不了的"（网络确实不通、注册不上），宽限一过就会
	// 再次判定并重启，实测形成每 18 秒一次的无限重启风暴 —— 每次都瞬断
	// 该隧道的全部在途连接。退避把这种空转压到可接受频率。
	//
	// 注意这不违反"断连就重启"：真正能靠重启恢复的断连，在第 1~2 次就恢复了，
	// 根本走不到退避分支。
	RestartBackoff = []time.Duration{
		0, 0, time.Minute, 5 * time.Minute, 15 * time.Minute,
	}
	// RestartGrace 平滑重启时 SIGTERM 后等待退出的宽限期。
	RestartGrace = 5 * time.Second
	// EdgeProbeTimeout 边缘连通性探测超时。
	EdgeProbeTimeout = 3 * time.Second
	// RateLimitBackoff 收到 Cloudflare API 429 限流后暂停探测该隧道的时长。
	RateLimitBackoff = 60 * time.Second
	// configTTL 配置缓存有效期。3 秒轮询没必要每次都读盘解析 YAML。
	configTTL = 15 * time.Second

	// edgeProbeHost/Port 是 cloudflared 自己使用的边缘入口，
	// 用它做"我能不能连出去"的判据最贴近真实情况。
	edgeProbeHost = "region1.v2.argotunnel.com"
	edgeProbePort = "7844"
)

// HealthEvent 记录单次健康状态变更或自愈重启事件（用于面板时间线与告警）。
type HealthEvent struct {
	Time       string       `json:"time"`
	TunnelID   string       `json:"tunnel_id"`
	TunnelName string       `json:"tunnel_name,omitempty"`
	Type       string       `json:"type"` // state_change | self_heal_restart
	From       TunnelHealth `json:"from,omitempty"`
	To         TunnelHealth `json:"to,omitempty"`
	Detail     string       `json:"detail,omitempty"`
}

// healthEntry 单条隧道的探测状态。所有字段受 healthMonitor.mu 保护。
type healthEntry struct {
	tunnelName     string
	state          TunnelHealth
	stateSince     time.Time // 进入当前状态的时间
	connectors     int       // 活动连接数；-1 表示未知
	colos          []string  // 当前接入的 Cloudflare 边缘节点（去重排序，如 ["hkg04","lax13"]）
	lastRegistered time.Time // 最近一次确认有连接的时间
	lastChecked    time.Time
	detail         string      // 判定依据，便于排查
	restartTimes   []time.Time // 自动重启时间，用于 24h 计数

	stalledStreak int       // 连续判定为 stalled 的次数
	graceUntil    time.Time // 在此之前不做重启决策（等 cloudflared 注册）
	restarting    bool      // 重启进行中，避免并发重复触发

	restartStreak    int       // 自上次稳定健康以来已自动重启的次数，用于退避
	nextRestartAt    time.Time // 退避窗口：在此之前不再重启
	healthySince     time.Time // 连续 healthy 的起点，用于清零 restartStreak
	lastBackoffLog   time.Time // 退避日志节流
	rateLimitedUntil time.Time // 限流退避窗口：在此之前跳过 API 探测
}

// HealthSnapshot 是对外暴露的只读快照。
type HealthSnapshot struct {
	Health           TunnelHealth `json:"health"`
	Connectors       int          `json:"connectors"`
	Colos            []string     `json:"colos,omitempty"`
	LastRegisteredAt string       `json:"last_registered_at"`
	LastCheckedAt    string       `json:"last_checked_at"`
	RestartCount24h  int          `json:"restart_count_24h"`
	OutageSeconds    int64        `json:"outage_seconds"`
	Detail           string       `json:"detail,omitempty"`
}

// healthMonitor 是全局单例：探测器在后台写，HTTP handler 只读快照。
// 读路径只做内存拷贝，保证 /api/status 仍然秒回。
type healthMonitor struct {
	mu           sync.RWMutex
	entries      map[string]*healthEntry
	recentEvents []HealthEvent // 最近 20 条状态变更/自愈时间线（最新在末尾）

	startOnce sync.Once
	stopOnce  sync.Once
	stopCh    chan struct{}

	// 配置缓存：避免 3 秒一次读盘解析 YAML
	cfgMu     sync.Mutex
	cfgCache  *config.Config
	cfgLoaded time.Time

	// Cloudflare 客户端缓存：复用其底层 keep-alive 连接池
	clientMu  sync.Mutex
	client    *cfapi.Client
	clientKey string

	// 告警推送器（含冷却去重）
	notifier *notify.Dispatcher
}

var monitor = &healthMonitor{
	entries:  make(map[string]*healthEntry),
	stopCh:   make(chan struct{}),
	notifier: notify.NewDispatcher(),
}

// StartHealthMonitor 启动后台探测循环。可重复调用，只有首次生效。
func StartHealthMonitor() {
	monitor.start()
}

// StopHealthMonitor 停止后台探测循环。可重复调用。
func StopHealthMonitor() {
	monitor.stop()
}

func (m *healthMonitor) start() {
	m.startOnce.Do(func() {
		go m.loop()
	})
}

func (m *healthMonitor) stop() {
	m.stopOnce.Do(func() {
		close(m.stopCh)
	})
}

func (m *healthMonitor) loop() {
	ticker := time.NewTicker(ProbeInterval)
	defer ticker.Stop()

	// 启动即探一次，不必等满一个周期
	m.safeProbe()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.safeProbe()
		}
	}
}

// safeProbe 包一层 recover：探测器自身出错不能把后台循环打死，
// 更不能因此影响隧道运行（探测只是观察者）。
func (m *healthMonitor) safeProbe() {
	defer func() {
		if r := recover(); r != nil {
			logf("隧道健康探测发生 panic（已恢复，隧道不受影响）: %v", r)
		}
	}()
	m.probeAll()
}

func (m *healthMonitor) probeAll() {
	cfg := m.loadConfig()
	if cfg == nil {
		return
	}

	client := m.getClient(cfg)

	// Load 时 migrateSingleTunnel 已把旧配置搬进 Tunnels，这里直接遍历即可。
	tunnels := cfg.Tunnels
	if len(tunnels) == 0 && cfg.Tunnel.ID != "" {
		tunnels = []config.TunnelConfig{cfg.Tunnel}
	}

	for _, t := range tunnels {
		if t.ID == "" {
			continue
		}
		m.probeOne(client, t)
	}

	// 清理已从配置中删除的隧道，避免快照无限增长
	m.prune(tunnels)
}

// loadConfig 带 TTL 的配置读取。隧道列表变动不频繁，每次轮询都全量解析没必要。
func (m *healthMonitor) loadConfig() *config.Config {
	m.cfgMu.Lock()
	defer m.cfgMu.Unlock()

	if m.cfgCache != nil && time.Since(m.cfgLoaded) < configTTL {
		return m.cfgCache
	}
	cfg, err := config.Load()
	if err != nil || cfg == nil {
		return m.cfgCache // 读失败时沿用旧值，避免瞬时抖动导致漏探
	}
	m.cfgCache = cfg
	m.cfgLoaded = time.Now()
	return cfg
}

// getClient 复用同一个 Cloudflare 客户端，从而复用底层 keep-alive 连接池。
// 这就是"保持一个连接做保活监测"的落点：不必每次探测都新建连接。
func (m *healthMonitor) getClient(cfg *config.Config) *cfapi.Client {
	if cfg == nil || cfg.Auth.APIToken == "" || cfg.Auth.AccountID == "" {
		return nil
	}
	key := cfg.Auth.APIToken + "\x00" + cfg.Auth.AccountID

	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	if m.client != nil && m.clientKey == key {
		return m.client
	}
	m.client = cfapi.New(cfg.Auth.APIToken, cfg.Auth.AccountID)
	m.clientKey = key
	return m.client
}

func (m *healthMonitor) probeOne(client *cfapi.Client, t config.TunnelConfig) {
	now := time.Now()

	// 记录隧道名称以便告警和时间线展示可读名称
	m.mu.Lock()
	m.entryLocked(t.ID).tunnelName = t.Name
	m.mu.Unlock()

	// 重启进行中时跳过 !RunningTunnel 判定，避免中途重置 stateSince / OutageSeconds
	if m.isRestarting(t.ID) {
		return
	}

	// 进程不在：不调 API，直接 unknown（运行态由 running 字段表达）
	if !RunningTunnel(t.ID) {
		m.setColos(t.ID, nil)
		m.apply(t.ID, HealthUnknown, -1, now, "进程未运行")
		m.markNotRunning(t.ID)
		return
	}

	if client == nil {
		m.apply(t.ID, HealthUnknown, -1, now, "未配置 API Token / Account ID，无法探测连接状态")
		return
	}

	// 首次发现该隧道在运行 → 给 cloudflared 留出注册时间
	m.startGraceIfNeeded(t.ID, now)

	if m.inRateLimitBackoff(t.ID, now) {
		return
	}

	res := probeTunnel(client, t.ID)
	if res.rateLimited {
		m.setRateLimitBackoff(t.ID, now)
	}
	m.setColos(t.ID, res.colos)
	m.apply(t.ID, res.state, res.connectors, now, res.detail)

	if res.state != HealthStalled {
		m.resetStreak(t.ID)
		return
	}
	if !m.markStalled(t.ID, now) {
		return
	}
	go m.restartTunnel(t.ID, t.Token)
}

// probeResult 一次探测的原始结论，不涉及状态机。
type probeResult struct {
	state       TunnelHealth
	connectors  int
	colos       []string
	detail      string
	rateLimited bool
}

// probeTunnel 只回答"现在是什么状态"，不修改任何状态、不做自愈。
func probeTunnel(client *cfapi.Client, tunnelID string) probeResult {
	ctx, cancel := context.WithTimeout(context.Background(), ProbeTimeout)
	defer cancel()

	conns, err := client.GetTunnelConnections(ctx, tunnelID)
	if err != nil {
		// 分类逻辑抽成纯函数，便于在无法做现场故障注入的环境里单测覆盖
		return classifyAPIError(err, edgeReachable())
	}

	if len(conns) > 0 {
		seen := make(map[string]struct{}, len(conns))
		colos := make([]string, 0, len(conns))
		for _, c := range conns {
			if c.ColoName == "" {
				continue
			}
			if _, ok := seen[c.ColoName]; !ok {
				seen[c.ColoName] = struct{}{}
				colos = append(colos, c.ColoName)
			}
		}
		sort.Strings(colos)
		return probeResult{state: HealthHealthy, connectors: len(conns), colos: colos}
	}
	return probeResult{state: HealthStalled, connectors: 0, detail: "api_ok=true, connectors=0，进程在运行但没有任何活动连接"}
}

// classifyAPIError 把"查询连接数失败"翻译成健康态。
//
// 这是整套自愈里最关键的一次判断：判错会直接导致误重启（把健康隧道打死）
// 或该重启时不动（隧道长期不可用）。因此单独拆成纯函数并用单测锁定每种组合。
//
//	权限不足 / 隧道已删除 / API 限流  → unknown（重启解决不了，绝不自愈）
//	其余错误 + 边缘可达               → unknown（API 不可达无法确认连接数，且边缘通说明隧道可能仍可用，绝不误杀）
//	其余错误 + 边缘也不可达           → blocked（外部阻断，重启无效且有害）
func classifyAPIError(err error, edgeOK bool) probeResult {
	if cfapi.IsAuthError(err) {
		return probeResult{state: HealthUnknown, connectors: -1,
			detail: fmt.Sprintf("api_ok=false, 凭据或权限不足，无法探测连接: %v", err)}
	}
	if cfapi.IsTunnelNotFound(err) {
		return probeResult{state: HealthUnknown, connectors: -1,
			detail: fmt.Sprintf("api_ok=false, 隧道在 Cloudflare 侧不存在: %v", err)}
	}
	if cfapi.IsRateLimited(err) {
		return probeResult{state: HealthUnknown, connectors: -1,
			detail:      fmt.Sprintf("api_ok=false, Cloudflare API 限流，暂停探测: %v", err),
			rateLimited: true}
	}
	if edgeOK {
		return probeResult{state: HealthUnknown, connectors: -1,
			detail: fmt.Sprintf("api_ok=false, edge_reachable=true，无法确认连接数，跳过重启: %v", err)}
	}
	return probeResult{state: HealthBlocked, connectors: -1,
		detail: fmt.Sprintf("api_ok=false, edge_reachable=false，外部阻断: %v", err)}
}

// edgeReachable 判断本机能否建立到 Cloudflare 隧道边缘的 TCP 连接。
// 直接按域名拨号以启用 Go 内置的 RFC 6555 Happy Eyeballs 双栈回退，
// 避免 IPv6 黑洞按顺序耗尽整个 EdgeProbeTimeout 导致误判 IPv4 不可达。
func edgeReachable() bool {
	ctx, cancel := context.WithTimeout(context.Background(), EdgeProbeTimeout)
	defer cancel()

	d := net.Dialer{Timeout: EdgeProbeTimeout}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(edgeProbeHost, edgeProbePort))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (m *healthMonitor) setColos(tunnelID string, colos []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entryLocked(tunnelID)
	if len(colos) == 0 {
		e.colos = nil
		return
	}
	cp := make([]string, len(colos))
	copy(cp, colos)
	e.colos = cp
}

func (m *healthMonitor) appendEventLocked(ev HealthEvent) {
	m.recentEvents = append(m.recentEvents, ev)
	const maxEvents = 20
	if len(m.recentEvents) > maxEvents {
		m.recentEvents = append([]HealthEvent(nil), m.recentEvents[len(m.recentEvents)-maxEvents:]...)
	}
}

func (m *healthMonitor) dispatchAlertAsync(ev notify.Event) {
	if m.notifier == nil {
		return
	}
	cfg := m.loadConfig()
	if cfg == nil || !cfg.Notify.Enabled || len(cfg.Notify.Channels) == 0 {
		return
	}
	nc := cfg.Notify
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if errs := m.notifier.Dispatch(ctx, nc, ev); len(errs) > 0 {
			logf("告警推送部分失败: %v", errs)
		}
	}()
}

// apply 写入一次探测结果，处理"进入状态"的时间戳。
func (m *healthMonitor) apply(tunnelID string, state TunnelHealth, connectors int, now time.Time, detail string) {
	changed := false
	var prevState TunnelHealth
	var tunnelName string

	m.mu.Lock()
	e := m.entryLocked(tunnelID)
	prevState = e.state
	tunnelName = e.tunnelName
	if e.state != state {
		e.state = state
		e.stateSince = now
		changed = true
		m.appendEventLocked(HealthEvent{
			Time:       now.UTC().Format(time.RFC3339),
			TunnelID:   tunnelID,
			TunnelName: tunnelName,
			Type:       "state_change",
			From:       prevState,
			To:         state,
			Detail:     detail,
		})
	}
	e.connectors = connectors
	e.lastChecked = now
	e.detail = detail

	backoffReset := false
	if state == HealthHealthy {
		e.lastRegistered = now
		if e.healthySince.IsZero() {
			e.healthySince = now
		}
		// 持续健康够久才认定"这条隧道真的好了"，清零退避。
		// 只凭一次 healthy 就清零会被抖动骗过去。
		if e.restartStreak > 0 && now.Sub(e.healthySince) >= HealthyStableFor {
			e.restartStreak = 0
			e.nextRestartAt = time.Time{}
			backoffReset = true
		}
	} else {
		e.healthySince = time.Time{}
	}
	m.mu.Unlock()

	if backoffReset {
		logf("隧道 %s 已持续健康 %s，退出退避（下次断连将立即重启）", tunnelID, HealthyStableFor)
	}

	// 日志与告警放在锁外：避免拖慢 /api/status 的快照读。
	if changed {
		logf("隧道 %s 健康状态变更: %s（连接 %d）%s", tunnelID, state, connectors, detail)
		name := tunnelName
		if name == "" {
			name = tunnelID
		}
		if state == HealthStalled || state == HealthBlocked {
			m.dispatchAlertAsync(notify.Event{
				Type:       "health_degraded",
				Severity:   "critical",
				TunnelID:   tunnelID,
				TunnelName: name,
				FromState:  string(prevState),
				ToState:    string(state),
				Title:      fmt.Sprintf("隧道 %s 健康异常 (%s)", name, state),
				Message:    detail,
				Time:       now,
			})
		} else if state == HealthHealthy && (prevState == HealthStalled || prevState == HealthBlocked) {
			m.dispatchAlertAsync(notify.Event{
				Type:       "health_recovered",
				Severity:   "info",
				TunnelID:   tunnelID,
				TunnelName: name,
				FromState:  string(prevState),
				ToState:    string(state),
				Title:      fmt.Sprintf("隧道 %s 已恢复健康", name),
				Message:    fmt.Sprintf("当前活动连接数: %d", connectors),
				Time:       now,
			})
		}
	}
}

// startGraceIfNeeded 首次发现隧道在运行时，给它留出注册宽限。
func (m *healthMonitor) startGraceIfNeeded(tunnelID string, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	e := m.entryLocked(tunnelID)
	if e.graceUntil.IsZero() {
		e.graceUntil = now.Add(RestartSettle)
	}
}

// resetStreak 清空连续 stalled 计数。
func (m *healthMonitor) resetStreak(tunnelID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.entries[tunnelID]; ok {
		e.stalledStreak = 0
	}
}

// markNotRunning 在隧道进程未运行时重置运行期状态，
// 确保下次重新拉起时 startGraceIfNeeded 能重新授予完整的注册宽限。
func (m *healthMonitor) markNotRunning(tunnelID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.entries[tunnelID]; ok {
		e.stalledStreak = 0
		e.graceUntil = time.Time{}
		e.rateLimitedUntil = time.Time{}
	}
}

func (m *healthMonitor) isRestarting(tunnelID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.entries[tunnelID]
	return ok && e.restarting
}

func (m *healthMonitor) inRateLimitBackoff(tunnelID string, now time.Time) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.entries[tunnelID]
	return ok && now.Before(e.rateLimitedUntil)
}

func (m *healthMonitor) setRateLimitBackoff(tunnelID string, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entryLocked(tunnelID)
	e.rateLimitedUntil = now.Add(RateLimitBackoff)
}

// markStalled 累加连续 stalled 次数，并判断当前是否应当重启。
// 返回 true 时调用方负责真正执行重启（本函数已把 restarting 置位）。
func (m *healthMonitor) markStalled(tunnelID string, now time.Time) bool {
	m.mu.Lock()
	e := m.entryLocked(tunnelID)
	e.stalledStreak++

	allow := false
	var backoffWait time.Duration
	var streak int

	// 三个前提：连续确认够次数、已过注册宽限、没有正在进行的重启
	if e.stalledStreak >= StalledConfirm && !now.Before(e.graceUntil) && !e.restarting {
		if now.Before(e.nextRestartAt) {
			// 仍在退避窗口内：记录等待时长，供外层打一条节流日志
			backoffWait = e.nextRestartAt.Sub(now)
			streak = e.restartStreak
		} else {
			step := e.restartStreak
			if step >= len(RestartBackoff) {
				step = len(RestartBackoff) - 1
			}
			e.restarting = true
			e.restartStreak++
			// 为"下一次"尝试设置最早时间：本次退避梯度的取值
			e.nextRestartAt = now.Add(RestartBackoff[step])
			allow = true
		}
	}
	m.mu.Unlock()

	// 日志写在锁外：logf 是磁盘写，持锁会拖慢 /api/status 的快照读。
	if backoffWait > 0 {
		m.logBackoff(tunnelID, streak, backoffWait, now)
	}
	return allow
}

// logBackoff 在进入退避时打一条日志，同一隧道 60 秒内最多一条，避免刷屏。
func (m *healthMonitor) logBackoff(tunnelID string, streak int, wait time.Duration, now time.Time) {
	m.mu.Lock()
	e := m.entryLocked(tunnelID)
	should := now.Sub(e.lastBackoffLog) >= time.Minute
	if should {
		e.lastBackoffLog = now
	}
	m.mu.Unlock()

	if should {
		logf("隧道 %s 已连续重启 %d 次仍未恢复，进入退避：%s 后再试（重启可能无效，避免空转）",
			tunnelID, streak, wait.Round(time.Second))
	}
}

// recordRestart 记录一次自动重启，并顺手裁掉 24 小时之外的记录。
func (m *healthMonitor) recordRestart(tunnelID string, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	e := m.entryLocked(tunnelID)
	kept := e.restartTimes[:0]
	for _, rt := range e.restartTimes {
		if now.Sub(rt) <= 24*time.Hour {
			kept = append(kept, rt)
		}
	}
	e.restartTimes = append(kept, now)
}

// restartTunnel 平滑重启**这一条**隧道：SIGTERM → 宽限 → SIGKILL，然后重新拉起。
//
// 只操作目标隧道的 PID 文件与进程，其余隧道完全不受影响。
func (m *healthMonitor) restartTunnel(tunnelID, token string) {
	defer func() {
		// 无论成败都要解除标记并给出新一轮注册宽限，
		// 否则该隧道会永远不再被自愈。
		m.mu.Lock()
		if e, ok := m.entries[tunnelID]; ok {
			e.restarting = false
			e.graceUntil = time.Now().Add(RestartSettle)
			e.stalledStreak = 0
		}
		m.mu.Unlock()

		if r := recover(); r != nil {
			logf("隧道 %s 重启过程发生 panic（已恢复）: %v", tunnelID, r)
		}
	}()

	if token == "" {
		logf("隧道 %s 判定为断连，但配置里没有 token，无法自动重启", tunnelID)
		return
	}

	now := time.Now()
	m.recordRestart(tunnelID, now)
	m.mu.Lock()
	e := m.entryLocked(tunnelID)
	tName := e.tunnelName
	count24h := countRecent(e.restartTimes, now)
	m.appendEventLocked(HealthEvent{
		Time:       now.UTC().Format(time.RFC3339),
		TunnelID:   tunnelID,
		TunnelName: tName,
		Type:       "self_heal_restart",
		From:       HealthStalled,
		To:         HealthStalled,
		Detail:     fmt.Sprintf("触发自动重启（24h 内第 %d 次）", count24h),
	})
	m.mu.Unlock()

	if tName == "" {
		tName = tunnelID
	}
	threshold := 5
	if cfg := m.loadConfig(); cfg != nil && cfg.Notify.RestartThreshold24h > 0 {
		threshold = cfg.Notify.RestartThreshold24h
	}
	if count24h >= threshold {
		m.dispatchAlertAsync(notify.Event{
			Type:       "restart_threshold",
			Severity:   "critical",
			TunnelID:   tunnelID,
			TunnelName: tName,
			Title:      fmt.Sprintf("隧道 %s 24h 重启达阈值 (%d 次)", tName, count24h),
			Message:    "建议排查本地出口网络或 Cloudflare 边缘连通性",
			Time:       now,
		})
	} else {
		m.dispatchAlertAsync(notify.Event{
			Type:       "self_heal_restart",
			Severity:   "warning",
			TunnelID:   tunnelID,
			TunnelName: tName,
			Title:      fmt.Sprintf("隧道 %s 触发自愈重启", tName),
			Message:    fmt.Sprintf("24h 内第 %d 次重启", count24h),
			Time:       now,
		})
	}

	logf("隧道 %s 连接中断（stalled），立即重启该隧道", tunnelID)

	if pid := TunnelPID(tunnelID); pid > 0 {
		if err := processTerminateGraceful(pid, RestartGrace); err != nil {
			logf("隧道 %s 终止旧进程失败: %v", tunnelID, err)
		}
	}
	os.Remove(tunnelPIDPath(tunnelID))
	time.Sleep(500 * time.Millisecond)

	if err := StartTunnel(tunnelID, token); err != nil {
		logf("隧道 %s 自动重启失败: %v", tunnelID, err)
		return
	}
	// 重启后的复检由探测循环自然完成：宽限期内不会再次重启，
	// 注册成功后状态会切回 healthy 并单独记一条日志。
	logf("隧道 %s 已重启，等待边缘注册（宽限 %s）", tunnelID, RestartSettle)
}

// entryLocked 取（必要时创建）条目。调用方必须已持有 m.mu。
func (m *healthMonitor) entryLocked(tunnelID string) *healthEntry {
	e, ok := m.entries[tunnelID]
	if !ok {
		e = &healthEntry{state: HealthUnknown, stateSince: time.Now(), connectors: -1}
		m.entries[tunnelID] = e
	}
	return e
}

// prune 删除已不在配置中的隧道条目。
func (m *healthMonitor) prune(tunnels []config.TunnelConfig) {
	alive := make(map[string]bool, len(tunnels))
	for _, t := range tunnels {
		alive[t.ID] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.entries {
		if !alive[id] {
			delete(m.entries, id)
		}
	}
}

// HealthOf 返回单条隧道的健康快照。未探测过时返回 unknown。
// 路径极短（一次内存读），可安全用于每次 /api/status。
func HealthOf(tunnelID string) HealthSnapshot {
	return monitor.snapshot(tunnelID)
}

func (m *healthMonitor) snapshot(tunnelID string) HealthSnapshot {
	now := time.Now()

	m.mu.RLock()
	defer m.mu.RUnlock()

	e, ok := m.entries[tunnelID]
	if !ok {
		return HealthSnapshot{
			Health:     HealthUnknown,
			Connectors: -1,
		}
	}

	var colosCopy []string
	if len(e.colos) > 0 {
		colosCopy = append([]string(nil), e.colos...)
	}
	snap := HealthSnapshot{
		Health:          e.state,
		Connectors:      e.connectors,
		Colos:           colosCopy,
		RestartCount24h: countRecent(e.restartTimes, now),
		Detail:          e.detail,
	}
	if !e.lastRegistered.IsZero() {
		snap.LastRegisteredAt = e.lastRegistered.UTC().Format(time.RFC3339)
	}
	if !e.lastChecked.IsZero() {
		snap.LastCheckedAt = e.lastChecked.UTC().Format(time.RFC3339)
	}
	// 只有 stalled / blocked 才算"中断"。unknown 表示无法判定
	//（例如隧道本来就是停止状态），此时累计中断时长只会无限增长、误导使用者。
	if isOutage(e.state) && !e.stateSince.IsZero() {
		snap.OutageSeconds = int64(now.Sub(e.stateSince).Seconds())
	}
	return snap
}

// isOutage 判断该状态是否代表"本应可用但当前不可用"。
func isOutage(s TunnelHealth) bool {
	return s == HealthStalled || s == HealthBlocked
}

// OverallHealth 汇总所有隧道的健康度，取"最需要关注"的那一档。
// 优先级：stalled（可自救）> blocked（外部阻断）> unknown > healthy。
type OverallHealth struct {
	State         TunnelHealth `json:"state"`
	Since         string       `json:"since"`
	OutageSeconds int64        `json:"outage_seconds"`
}

func OverallHealthOf() OverallHealth {
	return monitor.overall()
}

func (m *healthMonitor) overall() OverallHealth {
	now := time.Now()

	m.mu.RLock()
	defer m.mu.RUnlock()

	if len(m.entries) == 0 {
		return OverallHealth{State: HealthUnknown}
	}

	rank := func(s TunnelHealth) int {
		switch s {
		case HealthStalled:
			return 3
		case HealthBlocked:
			return 2
		case HealthUnknown:
			return 1
		default:
			return 0
		}
	}

	worst := HealthHealthy
	var worstSince time.Time
	seenHealthy := false
	var healthySince time.Time // 全部健康时，取最晚进入 healthy 的那条（= 全部恢复的时刻）

	for _, e := range m.entries {
		if e.state == HealthHealthy {
			seenHealthy = true
			if e.stateSince.After(healthySince) {
				healthySince = e.stateSince
			}
			continue
		}
		if r := rank(e.state); r > rank(worst) {
			worst = e.state
			worstSince = e.stateSince
		} else if r == rank(worst) && !e.stateSince.IsZero() && (worstSince.IsZero() || e.stateSince.Before(worstSince)) {
			// 同级别取最早进入异常的时间，避免 Go map 遍历顺序导致 OverallHealth.Since 抖动
			worstSince = e.stateSince
		}
	}
	if worst == HealthHealthy && seenHealthy {
		out := OverallHealth{State: HealthHealthy}
		if !healthySince.IsZero() {
			out.Since = healthySince.UTC().Format(time.RFC3339)
		}
		return out
	}
	if worst == HealthHealthy {
		return OverallHealth{State: HealthUnknown}
	}

	out := OverallHealth{State: worst}
	if !worstSince.IsZero() {
		out.Since = worstSince.UTC().Format(time.RFC3339)
		if isOutage(worst) {
			out.OutageSeconds = int64(now.Sub(worstSince).Seconds())
		}
	}
	return out
}

// RecentHealthEvents 返回最近的状态变更与自愈时间线（最新在前）。
func RecentHealthEvents() []HealthEvent {
	monitor.mu.RLock()
	defer monitor.mu.RUnlock()
	if len(monitor.recentEvents) == 0 {
		return nil
	}
	out := make([]HealthEvent, len(monitor.recentEvents))
	for i := range monitor.recentEvents {
		out[len(monitor.recentEvents)-1-i] = monitor.recentEvents[i]
	}
	return out
}

// countRecent 统计 24 小时内的重启次数。
func countRecent(times []time.Time, now time.Time) int {
	n := 0
	for _, t := range times {
		if now.Sub(t) <= 24*time.Hour {
			n++
		}
	}
	return n
}
