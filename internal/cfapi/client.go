package cfapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	cf "github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/cloudflare/cloudflare-go/v6/zones"
)

type Client struct {
	api       *cf.Client
	apiToken  string
	accountID string
}

func New(apiToken, accountID string) *Client {
	token := strings.TrimSpace(apiToken)
	account := strings.TrimSpace(accountID)
	httpClient := &http.Client{Timeout: 30 * time.Second}
	return &Client{
		api: cf.NewClient(
			option.WithAPIToken(token),
			option.WithHTTPClient(httpClient),
		),
		apiToken:  token,
		accountID: account,
	}
}

func (c *Client) AccountID() string { return c.accountID }
func (c *Client) API() *cf.Client   { return c.api }

// ZoneInfo 简化的 Zone 信息
type ZoneInfo struct {
	ID   string
	Name string
}

// ListZones 列出账户下所有域名
func (c *Client) ListZones(ctx context.Context) ([]zones.Zone, error) {
	pager := c.api.Zones.ListAutoPaging(ctx, zones.ZoneListParams{})
	var result []zones.Zone
	for pager.Next() {
		result = append(result, pager.Current())
	}
	if err := pager.Err(); err != nil {
		return nil, fmt.Errorf("获取域名列表失败: %w", err)
	}
	return result, nil
}

// FindZoneByDomain 根据域名查找 Zone
func (c *Client) FindZoneByDomain(ctx context.Context, domain string) (*zones.Zone, error) {
	page, err := c.api.Zones.List(ctx, zones.ZoneListParams{
		Name: cf.F(domain),
	})
	if err != nil {
		return nil, fmt.Errorf("查找域名失败: %w", err)
	}
	if len(page.Result) == 0 {
		return nil, fmt.Errorf("未找到域名 %s", domain)
	}
	return &page.Result[0], nil
}
