package teleagent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"wild-view/internal/auth"
	"wild-view/internal/provider"
)

// Client 是 TeleAgent 上游客户端。HTTP 用于业务接口（有总超时）。
type Client struct {
	BaseURL string
	HTTP    *http.Client

	now   func() time.Time
	nonce func() string

	mu      sync.Mutex
	models  []provider.ModelInfo
	pricing []provider.ModelPricing
	modelAt time.Time
}

var _ provider.Upstream = (*Client)(nil)
var _ provider.CheckinReporter = (*Client)(nil)

// SupportsAccessTokenRefresh 声明本渠道没有独立 refresh token，
// 续期靠轮换 access token 自身（见 RefreshToken）。
func (c *Client) SupportsAccessTokenRefresh() bool { return true }

// New 返回生产默认客户端（等响应头下限 180s，流中空闲 90s）。
func New() *Client { return NewWithTimeout(defaultRequestTimeout) }

// NewWithTimeout 以非流式总超时为输入构造客户端：
//   - HTTP.Timeout = timeout（非流式总兜底，由 upstream.timeout_seconds 驱动）；
//   - StreamHTTP 不设 Timeout（R35）；
//   - 两者共用 Transport，其 ResponseHeaderTimeout = max(180s, timeout)（R110/R118）。
func NewWithTimeout(timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if tr.ResponseHeaderTimeout < minHeaderTimeout || timeout > tr.ResponseHeaderTimeout {
		tr.ResponseHeaderTimeout = headerTimeout(timeout)
	}
	return &Client{
		BaseURL: DefaultBaseURL,
		HTTP:    &http.Client{Timeout: timeout, Transport: tr},
	}
}

func headerTimeout(timeout time.Duration) time.Duration {
	if timeout < minHeaderTimeout {
		return minHeaderTimeout
	}
	return timeout
}

func (c *Client) base() string {
	if c == nil || strings.TrimSpace(c.BaseURL) == "" {
		return DefaultBaseURL
	}
	return strings.TrimRight(c.BaseURL, "/")
}

func (c *Client) nowTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) newNonce() string {
	if c != nil && c.nonce != nil {
		return c.nonce()
	}
	return newUUID()
}

// installIDOf 取签名用的 installId：优先 auth.Extra（导入时从本机 device-meta.json
// 抄来），缺失时从 token 稳定派生——绝不每次请求现生成，否则同一账号的签名
// installId 会漂移，上游会话/风控视图里就是「每次都是新设备」。
func installIDOf(a *auth.Auth) string {
	if a != nil && a.Extra != nil {
		if v := strings.TrimSpace(a.Extra[ExtraInstallID]); v != "" {
			return v
		}
	}
	token := ""
	if a != nil {
		token = a.AccessTokenValue()
	}
	sum := sha256.Sum256([]byte("teleagent-install-id/" + token))
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// deviceIDOf 取官方客户端 deviceId；空表示「不知道」——此时**不发**该头。
// 实测风控 40105 与「Device-Id 与本地桌面端文件不一致」相关，宁可少发不伪造。
func deviceIDOf(a *auth.Auth) string {
	if a != nil && a.Extra != nil {
		return strings.TrimSpace(a.Extra[ExtraDeviceID])
	}
	return ""
}

func appVersionOf(a *auth.Auth) string {
	if a != nil && a.Extra != nil {
		if v := strings.TrimSpace(a.Extra[ExtraAppVersion]); v != "" {
			return v
		}
	}
	return DefaultAppVersion
}

// apiHeaders 业务接口头（实测：只要 X-Token + 时间戳/nonce + 版本/OS，无签名）。
func (c *Client) apiHeaders(a *auth.Auth) http.Header {
	h := http.Header{}
	h.Set("X-Token", a.AccessTokenValue())
	h.Set("X-Timestamp", strconv.FormatInt(c.nowTime().Unix(), 10))
	h.Set("X-Nonce", c.newNonce())
	h.Set("X-App-Version", appVersionOf(a))
	h.Set("X-OS-Type", DefaultOS)
	return h
}

// getData 调业务 GET 并拆信封，返回 `data` 原文。
func (c *Client) getData(a *auth.Auth, path string) (json.RawMessage, error) {
	req, err := http.NewRequest(http.MethodGet, c.base()+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header = c.apiHeaders(a)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
	if resp.StatusCode >= 400 {
		return nil, apiError(resp.StatusCode, raw)
	}
	return unwrapData(raw)
}

// unwrapData 兼容两种形态：包了信封（code/responseCode + data）或裸对象。
func unwrapData(raw []byte) (json.RawMessage, error) {
	var env struct {
		Code         json.RawMessage `json:"code"`
		ResponseCode json.RawMessage `json:"responseCode"`
		Data         json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return raw, nil
	}
	code := env.Code
	if len(code) == 0 {
		code = env.ResponseCode
	}
	if len(code) == 0 {
		return raw, nil // 无信封：整个 body 就是数据
	}
	if !successCode(code) {
		return nil, apiError(http.StatusOK, raw)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return json.RawMessage("null"), nil
	}
	return env.Data, nil
}

func successCode(raw json.RawMessage) bool {
	s := strings.Trim(strings.TrimSpace(string(raw)), "\"")
	switch s {
	case "", "0", "200", "null", "success", "SUCCESS":
		return true
	default:
		return false
	}
}

// Classify 实现 provider.Upstream。
func (c *Client) Classify(status int, body string) provider.ErrKind {
	return Classify(status, body)
}
