package cfapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	cf "github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/shared"
	"github.com/cloudflare/cloudflare-go/v6/zero_trust"
)

// CreateTunnel 创建 Cloudflare Tunnel
func (c *Client) CreateTunnel(ctx context.Context, name string) (*shared.CloudflareTunnel, error) {
	tunnel, err := c.api.ZeroTrust.Tunnels.Cloudflared.New(ctx, zero_trust.TunnelCloudflaredNewParams{
		AccountID: cf.F(c.accountID),
		Name:      cf.F(name),
		ConfigSrc: cf.F(zero_trust.TunnelCloudflaredNewParamsConfigSrcCloudflare),
	})
	if err != nil {
		return nil, fmt.Errorf("创建隧道失败: %w", err)
	}
	return tunnel, nil
}

// DeleteTunnel 删除隧道
func (c *Client) DeleteTunnel(ctx context.Context, tunnelID string) error {
	_, err := c.api.ZeroTrust.Tunnels.Cloudflared.Delete(ctx, tunnelID, zero_trust.TunnelCloudflaredDeleteParams{
		AccountID: cf.F(c.accountID),
	})
	if err != nil {
		return fmt.Errorf("删除隧道失败: %w", err)
	}
	return nil
}

func cfStatusCode(err error) int {
	var apiErr *cf.Error
	if errors.As(err, &apiErr) && apiErr != nil {
		return apiErr.StatusCode
	}
	return 0
}

func cfHasErrorCode(err error, code int64) bool {
	var apiErr *cf.Error
	if errors.As(err, &apiErr) && apiErr != nil {
		for _, e := range apiErr.Errors {
			if e.Code == code {
				return true
			}
		}
	}
	return false
}

func IsTunnelActiveConnections(err error) bool {
	if err == nil {
		return false
	}
	if cfHasErrorCode(err, 1022) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "code\":1022") ||
		strings.Contains(s, "code 1022") ||
		strings.Contains(s, "active connections")
}

func IsTunnelNotFound(err error) bool {
	if err == nil {
		return false
	}
	if cfStatusCode(err) == http.StatusNotFound {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "404 not found") ||
		strings.Contains(s, "not found") ||
		strings.Contains(s, "does not exist")
}

// IsAuthError 判断错误是否为凭据/权限问题。
//
// 必须与"网络不可达"区分开：优先检查 *cf.Error 的结构化状态码与错误码，
// 字符串回退使用带上下文的锚定短语，避免 AccountID/TunnelUUID/临时端口中的
// 裸数字（如 401/403/10000）造成误判。
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	if sc := cfStatusCode(err); sc == http.StatusUnauthorized || sc == http.StatusForbidden {
		return true
	}
	if cfHasErrorCode(err, 10000) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "401 unauthorized") ||
		strings.Contains(s, "403 forbidden") ||
		strings.Contains(s, "http 401") ||
		strings.Contains(s, "http 403") ||
		strings.Contains(s, "authentication error") ||
		strings.Contains(s, "unauthorized") ||
		strings.Contains(s, "forbidden") ||
		strings.Contains(s, "invalid token") ||
		strings.Contains(s, "invalid api token") ||
		strings.Contains(s, "code\":10000") ||
		strings.Contains(s, "code 10000")
}

// IsRateLimited 判断错误是否为 Cloudflare API 限流（429）。
//
// 限流说明请求过于频繁，不代表隧道断连：应归入 unknown 并退避。
// 使用结构化状态码 + 锚定短语，避免 UUID/端口包含 "429" 造成误判。
func IsRateLimited(err error) bool {
	if err == nil {
		return false
	}
	if cfStatusCode(err) == http.StatusTooManyRequests {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "429 too many requests") ||
		strings.Contains(s, "http 429") ||
		strings.Contains(s, "too many requests") ||
		strings.Contains(s, "rate limit")
}

// ListTunnels 列出所有隧道（过滤已删除的历史隧道）
func (c *Client) ListTunnels(ctx context.Context) ([]shared.CloudflareTunnel, error) {
	pager := c.api.ZeroTrust.Tunnels.Cloudflared.ListAutoPaging(ctx, zero_trust.TunnelCloudflaredListParams{
		AccountID: cf.F(c.accountID),
		IsDeleted: cf.F(false),
	})
	var result []shared.CloudflareTunnel
	for pager.Next() {
		result = append(result, pager.Current())
	}
	if err := pager.Err(); err != nil {
		return nil, fmt.Errorf("列出隧道失败: %w", err)
	}
	return result, nil
}

// PushIngressConfig 推送 ingress 配置到 Cloudflare 远端
func (c *Client) PushIngressConfig(ctx context.Context, tunnelID string, routes []IngressRule) error {
	// 添加 catch-all 规则
	ingress := make([]zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress, 0, len(routes)+1)
	for _, r := range routes {
		item := zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress{
			Hostname: cf.F(r.Hostname),
			Service:  cf.F(r.Service),
		}
		if r.OriginRequest != nil && !r.OriginRequest.IsEmpty() {
			or := zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngressOriginRequest{}
			if r.OriginRequest.NoTLSVerify {
				or.NoTLSVerify = cf.F(true)
			}
			if h := strings.TrimSpace(r.OriginRequest.HTTPHostHeader); h != "" {
				or.HTTPHostHeader = cf.F(h)
			}
			if sni := strings.TrimSpace(r.OriginRequest.OriginServerName); sni != "" {
				or.OriginServerName = cf.F(sni)
			}
			if r.OriginRequest.NoHappyEyeballs {
				or.NoHappyEyeballs = cf.F(true)
			}
			if r.OriginRequest.KeepAliveConnections > 0 {
				or.KeepAliveConnections = cf.F(int64(r.OriginRequest.KeepAliveConnections))
			}
			if raw := strings.TrimSpace(r.OriginRequest.ConnectTimeout); raw != "" {
				if d, err := time.ParseDuration(raw); err == nil && d > 0 {
					sec := int64(d.Seconds())
					if sec <= 0 {
						sec = 1
					}
					or.ConnectTimeout = cf.F(sec)
				}
			}
			item.OriginRequest = cf.F(or)
		}
		ingress = append(ingress, item)
	}
	ingress = append(ingress, zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress{
		Service: cf.F("http_status:404"),
	})

	_, err := c.api.ZeroTrust.Tunnels.Cloudflared.Configurations.Update(ctx, tunnelID, zero_trust.TunnelCloudflaredConfigurationUpdateParams{
		AccountID: cf.F(c.accountID),
		Config: cf.F(zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfig{
			Ingress: cf.F(ingress),
		}),
	})
	if err != nil {
		return fmt.Errorf("推送 ingress 配置失败: %w", err)
	}
	return nil
}

// OriginRequest 回源连接选项（与 config.OriginRequestConfig 对齐）
type OriginRequest struct {
	NoTLSVerify          bool
	HTTPHostHeader       string
	OriginServerName     string
	ConnectTimeout       string
	NoHappyEyeballs      bool
	KeepAliveConnections int
}

// IsEmpty 判断是否未设置任何回源选项
func (o *OriginRequest) IsEmpty() bool {
	if o == nil {
		return true
	}
	return !o.NoTLSVerify &&
		strings.TrimSpace(o.HTTPHostHeader) == "" &&
		strings.TrimSpace(o.OriginServerName) == "" &&
		strings.TrimSpace(o.ConnectTimeout) == "" &&
		!o.NoHappyEyeballs &&
		o.KeepAliveConnections <= 0
}

// IngressRule ingress 路由规则
type IngressRule struct {
	Hostname      string
	Service       string
	OriginRequest *OriginRequest
}

// GetTunnelToken 获取隧道运行 Token
func (c *Client) GetTunnelToken(ctx context.Context, tunnelID string) (string, error) {
	token, err := c.api.ZeroTrust.Tunnels.Cloudflared.Token.Get(ctx, tunnelID, zero_trust.TunnelCloudflaredTokenGetParams{
		AccountID: cf.F(c.accountID),
	})
	if err != nil {
		return "", fmt.Errorf("获取隧道 Token 失败: %w", err)
	}
	if token == nil {
		return "", fmt.Errorf("获取隧道 Token 失败: 响应为空")
	}
	return *token, nil
}

// TunnelConnection 表示一条**活动**的隧道连接（一个 cloudflared 到边缘的 connIndex）。
type TunnelConnection struct {
	ColoName string    // 接入的 Cloudflare 数据中心，如 lax13
	OpenedAt time.Time // 该连接建立时间
}

// GetTunnelConnections 查询指定隧道当前活动的连接列表。
//
// 关键语义（供上层判断健康度）：
//   - 返回 nil error 且空切片 ⇒ API 可达，但隧道**没有任何连接**（stalled）。
//   - 返回 error ⇒ API 本身不可达（网络阻断 / DNS / 鉴权），
//     无法据此判断隧道好坏，上层需用边缘连通性进一步区分 blocked 与 stalled。
//
// Cloudflare 在连接断开后仍会短期保留记录（IsPendingReconnect=true），
// 这些不计入活动连接，否则会把"已断但未过期"误判成健康。
func (c *Client) GetTunnelConnections(ctx context.Context, tunnelID string) ([]TunnelConnection, error) {
	page, err := c.api.ZeroTrust.Tunnels.Cloudflared.Connections.Get(ctx, tunnelID,
		zero_trust.TunnelCloudflaredConnectionGetParams{
			AccountID: cf.F(c.accountID),
		})
	if err != nil {
		return nil, fmt.Errorf("查询隧道连接失败: %w", err)
	}

	out := make([]TunnelConnection, 0, len(page.Result))
	for _, client := range page.Result {
		for _, conn := range client.Conns {
			if conn.IsPendingReconnect {
				continue
			}
			out = append(out, TunnelConnection{
				ColoName: conn.ColoName,
				OpenedAt: conn.OpenedAt,
			})
		}
	}
	return out, nil
}
