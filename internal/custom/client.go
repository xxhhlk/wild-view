package custom

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"wild-view/internal/auth"
	"wild-view/internal/provider"
)

// Client 是自定义渠道的查询客户端。
//
// 查看器不转发对话：模型目录**完全来自配置**（配什么就展示什么），运行期不向上游
// 拉 /models；只有面板上用户主动点「导入模型」时才探一次（见 ProbeModels）。
type Client struct {
	cfg  ChannelConfig
	HTTP *http.Client
}

// New 构造客户端（默认 60s 总超时）。
func New(cfg ChannelConfig) *Client { return NewWithTimeout(cfg, 0) }

// NewWithTimeout 注入非流式请求总超时。
func NewWithTimeout(cfg ChannelConfig, requestTimeout time.Duration) *Client {
	if requestTimeout <= 0 {
		requestTimeout = 60 * time.Second
	}
	return &Client{
		cfg:  cfg,
		HTTP: &http.Client{Timeout: requestTimeout},
	}
}

// Config 返回该渠道的配置副本。
func (c *Client) Config() ChannelConfig { return c.cfg }

// RefreshToken 空实现：自定义渠道的凭据是用户填的 API Key，不轮换。
func (c *Client) RefreshToken(*auth.Auth) error { return nil }

// FetchModels 返回配置里的模型列表（运行期绝不向上游拉取）。
func (c *Client) FetchModels(*auth.Auth) ([]provider.ModelInfo, error) { return c.StaticModels(), nil }

// FetchModelPricing 自定义渠道没有费率端点。
func (c *Client) FetchModelPricing(*auth.Auth) ([]provider.ModelPricing, error) { return nil, nil }

// UserResource 没有余额端点：返回 (0, nil) 而不是错误（面板据此显示「不适用」）。
func (c *Client) UserResource(*auth.Auth) (int64, error) { return 0, nil }

// UserResourceDetail 同上。
func (c *Client) UserResourceDetail(*auth.Auth) (int64, []provider.ResourceItem, error) {
	return 0, nil, nil
}

// DailyCheckin 自定义渠道没有签到活动。
func (c *Client) DailyCheckin(*auth.Auth) error { return nil }

// Classify 只做保守分类：4xx 归客户端错误，5xx 归上游故障，其余不罚账号。
func (c *Client) Classify(status int, _ string) provider.ErrKind {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return provider.ErrSessionDead
	case status == http.StatusTooManyRequests:
		return provider.ErrSoftRate
	case status >= 500:
		return provider.ErrServer
	case status >= 400:
		return provider.ErrClient
	}
	return provider.ErrNone
}

// StaticModels 返回用户配置的模型信息（配什么返回什么，字段如实映射）。
func (c *Client) StaticModels() []provider.ModelInfo {
	out := make([]provider.ModelInfo, 0, len(c.cfg.Models))
	for _, m := range c.cfg.Models {
		if m.ID == "" {
			continue
		}
		efforts := provider.CleanEfforts(m.ReasoningEfforts)
		hasReasoning := m.SupportsReasoning || len(efforts) > 0 || m.DefaultReasoningEffort != ""
		out = append(out, provider.ModelInfo{
			ID:                     m.ID,
			Name:                   m.ID,
			ContextWindow:          m.ContextWindow,
			MaxTokens:              m.MaxTokens,
			SupportsImages:         m.SupportsImages,
			SupportsReasoning:      hasReasoning,
			ReasoningEfforts:       efforts,
			DefaultReasoningEffort: m.DefaultReasoningEffort,
			SupportsTools:          m.ToolsEnabled(),
			// 上下文的来源按 CapSource 如实上报，避免把「未探测」冒充成上游声明。
			ContextFromAPI:  m.CapFromAPI(),
			ContextFromUser: m.CapFromUser(),
		})
	}
	return out
}

// ProbeModels 向 base_url 的 /models 探一次，返回上游声明的模型 ID 列表。
//
// 只在用户主动点「导入模型」时调用；失败时返回错误原文，供面板展示。
func ProbeModels(ctx context.Context, base, apiKey string, requestTimeout time.Duration) ([]string, error) {
	norm := NormalizeBaseURL(base)
	if norm == "" {
		return nil, fmt.Errorf("base_url 不能为空")
	}
	client := &http.Client{Timeout: requestTimeout}
	if client.Timeout <= 0 {
		client.Timeout = 30 * time.Second
	}
	var lastErr error
	for _, cand := range BaseCandidates(norm) {
		ids, err := probeOne(ctx, client, strings.TrimRight(cand, "/")+"/models", apiKey)
		if err == nil {
			return ids, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有可尝试的接入点")
	}
	return nil, lastErr
}

func probeOne(ctx context.Context, client *http.Client, url, apiKey string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if k := strings.TrimSpace(apiKey); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s 返回 HTTP %d：%s", url, resp.StatusCode, truncate(string(raw), 200))
	}
	var env struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("解析 /models 响应失败：%w", err)
	}
	ids := make([]string, 0, len(env.Data))
	for _, d := range env.Data {
		if id := strings.TrimSpace(d.ID); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("上游 /models 没有返回任何模型")
	}
	return ids, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
