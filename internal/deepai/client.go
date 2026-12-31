package deepai

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"

	"wild-view/internal/auth"
)

// Client 是 DeepAI Code 渠道的上游客户端（查看器只有查询面，没有流式对话）。
type Client struct {
	Origin string
	HTTP   *http.Client

	// started 进程内起点（beacon 的 `up=` 用）；零值按「刚启动」处理。
	started time.Time
	// states 单账号的签到 / 余额 / 转发状态（进程内，见 checkin.go）。
	states states
	// exhaust 计量模型额度耗尽短路表（见 shortcircuit.go）。
	exhaust exhausts
}

// New 按默认超时构造客户端（`upstream.timeout_seconds` 的接线在 main 装配处）。
func New() *Client { return NewWithTimeout(defaultRequestTimeout) }

// NewWithTimeout 显式指定非流式总超时。
func NewWithTimeout(requestTimeout time.Duration) *Client {
	if requestTimeout <= 0 {
		requestTimeout = defaultRequestTimeout
	}
	cl := &Client{
		Origin: DefaultOrigin,
		HTTP: &http.Client{
			Transport: baseTransport(),
			Timeout:   requestTimeout,
			// 上游鉴权失败时是 302 跳到登录页：跟随只会把「凭据失效」伪装成 200 的 HTML。
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		started: time.Now(),
	}
	cl.states.m = make(map[string]*acctState)
	cl.exhaust.m = make(map[string]time.Time)
	return cl
}

// baseTransport 建标准连接池（与其它渠道同口径）。
func baseTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
	}
}

// newRequest 组装一次出站请求（头族见 applyHeaders）。
//
// GET 也带 `Content-Type: application/json`（与桌面端一致，见 constants.go 的注释）。
func (c *Client) newRequest(ctx context.Context, method, path string, a *auth.Auth, body []byte, affinity string) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Origin+path, rd)
	if err != nil {
		return nil, err
	}
	applyHeaders(req, a, affinity)
	return req, nil
}

// do 发一次请求并读错误体：状态码 ≥300 时返回 (nil, status, body, nil)，
// 由调用方（或 handler 的 Classify）决定处置——上游 ≥400 一律原样透传（不变量 8）。
//
// 门槛取 **300** 而不是 400：本渠道用 `ErrUseLastResponse` 拦住了跳转（见 New），
// 而上游在 Key 失效时的实际形态是 **302 跳登录页**——不把 3xx 当失败就会把一个
// HTML 登录页当成功响应解析（表现为「空目录 ⇒ 静默退回快照」，凭据失效彻底不可见）。
func (c *Client) do(req *http.Request, client *http.Client) (io.ReadCloser, int, []byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		return nil, resp.StatusCode, errBody, nil
	}
	return resp.Body, resp.StatusCode, nil, nil
}

// RefreshToken 空实现：本渠道凭据是一枚**不会轮换**的 API Key（无 refresh 端点）。
//
// 需要它是因为 `provider.Upstream` 要求；返回 nil 让「到期前刷新」这条路径安静通过。
// 凭据失效（401 / 3xx）走 `ErrSessionDead`，用户重新粘贴 Key 或重新登录即可自愈（R76）。
func (c *Client) RefreshToken(*auth.Auth) error { return nil }
