package lingxi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"wild-view/internal/auth"
	"wild-view/internal/provider"
)

// Client 实现 provider.QueryClient + 签到上报。
//
// 与 comate 同为「粘贴型」渠道：凭据是 wps_sid Cookie（面板粘贴，见
// app.SubmitLingxiSID），Cookie 不轮换 ⇒ 无 RefreshToken、无保活；
// 但灵犀有每日签到（领智点）与余额端点。
type Client struct {
	HTTP *http.Client
	// Base 网关基址（默认 APIBase）；测试注入 httptest 假上游用，生产不设。
	Base string

	knownMu  sync.RWMutex
	knownIDs map[string]string // 上游完整 ID → 展示名（目录缓存 + ChatStream 本地校验集）
}

// New 构造客户端（120s 总超时）。
func New() *Client {
	tr := newTransport()
	return &Client{
		HTTP:        &http.Client{Timeout: 120 * time.Second, Transport: tr},
		Base:        defaultBaseURL,
		knownIDs:    map[string]string{},
	}
}

// newTransport 出厂 Transport：与 comate 同款（禁 h2 + ResponseHeaderTimeout 兜底）。
func newTransport() *http.Transport {
	return &http.Transport{
		DisableKeepAlives:     false,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 90 * time.Second,
		DisableCompression:    false,
	}
}

func (c *Client) base() string {
	if c.Base != "" {
		return strings.TrimRight(c.Base, "/")
	}
	return defaultBaseURL
}

// applyHeaders 注入基础凭据头（Cookie-only，Bearer 实测无效，与 comate 一致）。
func applyHeaders(req *http.Request, sid string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if sid != "" {
		req.Header.Set("Cookie", CookieName+"="+sid)
	}
}

// sidOf 从 Auth 取凭据（wps_sid 存于 AccessToken）。
func sidOf(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	return strings.TrimSpace(a.AccessTokenValue())
}

// getJSON 发 GET 并返回原始 body（信封校验在调用方）。
func (c *Client) getJSON(a *auth.Auth, path string) (json.RawMessage, error) {
	req, err := http.NewRequest(http.MethodGet, c.base()+path, nil)
	if err != nil {
		return nil, err
	}
	applyHeaders(req, sidOf(a))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lingxi: %s HTTP %d: %s", path, resp.StatusCode, truncate(string(raw), 512))
	}
	return raw, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// ---------------------------------------------------------------------------
// ValidateSID：面板添加账号入口（零智点消耗）
// ---------------------------------------------------------------------------

// ValidateSID 校验 wps_sid 并取回身份（面板添加账号入口，见 app.SubmitLingxiSID）。
//
// 只调 GET /api/aioffice/v1/sessions/plans —— **零智点消耗、零副作用**，避免
// 「添加账号即烧积分」。sid 无效时上游回 HTTP 401（balance 端点同款形态）。
// uid 用 sid 的 sha256 前 16 位：上游不回传任何身份字段，但 uid 只需稳定
// 且不含明文 —— 与 comate 的 hash 兜底同款。
func ValidateSID(sid string) (uid string, err error) {
	cli := New()
	return cli.validateSID(sid)
}

// validateSID 是 ValidateSID 的可注入版本（测试用 httptest 假上游替换 Base）。
func (c *Client) validateSID(sid string) (uid string, err error) {
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return "", fmt.Errorf("wps_sid 不能为空")
	}
	// 兼容整段 Cookie 粘贴（wps_sid=V02… 形态）：**大小写不敏感**提取等号后的值。
	// 2026-10-29 审查 S-3 修复：原实现 ToLower 只用于匹配、TrimPrefix 仍作用于
	// 原串 ⇒ 粘贴大写 WPS_SID=… 时判定通过却剥不掉前缀；同时改为按分号切分，
	// 一并兼容 wps_sid 混在多 Cookie 串中间的形态（other=1; wps_sid=V02…; path=/）。
	for _, part := range strings.Split(sid, ";") {
		part = strings.TrimSpace(part)
		eq := strings.Index(part, "=")
		if eq == len(CookieName) && strings.EqualFold(part[:eq], CookieName) {
			sid = strings.TrimSpace(part[eq+1:])
			break
		}
	}
	req, err := http.NewRequest(http.MethodGet, c.base()+EpPlans, nil)
	if err != nil {
		return "", err
	}
	applyHeaders(req, sid)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("校验 wps_sid 失败 HTTP %d：%s", resp.StatusCode, truncate(strings.TrimSpace(string(raw)), 256))
		}
		// 200：再验信封（plans 的权威信封是 data 节点 + result/v7code）。
		var env struct {
			Result string `json:"result"`
			Data   struct {
				Models []json.RawMessage `json:"models"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return "", fmt.Errorf("wps_sid 校验响应解析失败：%w", err)
		}
		if env.Result == "UserUnauthorized" {
			return "", fmt.Errorf("wps_sid 无效或已过期：请重新从浏览器复制")
		}
		// uid 必须带**渠道前缀**：同一 wps_sid 在 comate 渠道也会入库，若两渠道
		// 用同一 "sid-<hash>" 生成 uid，面板所有按 uid 定位账号的操作（签到/刷新积分/
		// 移除/禁用/改昵称/明细）会随机命中 map 遍历到的先一个渠道——实测表现为
		// 点「刷新」灵犀账号，日志却是 platform=comate（2026-10-29 t8 真机验收发现）。
		return "lxsid-" + sha256Sum(sid)[:16], nil
	}
	return "", fmt.Errorf("wps_sid 无效或已过期（HTTP %d）：请重新从浏览器复制", resp.StatusCode)
}

// sha256Sum 返回 hex 摘要（uid 生成用）。
func sha256Sum(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ---------------------------------------------------------------------------
// Upstream 其余方法
// ---------------------------------------------------------------------------

// RefreshToken 空实现：wps_sid Cookie **不轮换**。
// ExpiresAt 由 SubmitLingxiSID 置 FarFutureExpiry，NeedsRefresh 恒假。
func (c *Client) RefreshToken(a *auth.Auth) error { return nil }

// FetchModelPricing 上游无费率端点；单价只在 multiplier 文案里（～0.12x），
// 由 models.go 记进 ModelInfo.Name，不进费率表。返回空不报错。
func (c *Client) FetchModelPricing(a *auth.Auth) ([]provider.ModelPricing, error) {
	return nil, nil
}

// Classify 实现 provider.Upstream。
func (c *Client) Classify(status int, body string) provider.ErrKind { return Classify(status, body) }

// 确认实现接口（编译期断言，与 comate 同款）。
var _ provider.Upstream = (*Client)(nil)
