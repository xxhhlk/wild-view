package upstream

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"wild-view/internal/auth"
	"wild-view/internal/provider"
)

func (c *Client) RefreshLead(a *auth.Auth) time.Duration {
	if a == nil || strings.TrimSpace(a.RefreshTokenValue()) == "" {
		return 0
	}
	issued, expires := a.JWTWindow()
	if issued > 0 && expires-issued >= 20*24*60*60 {
		return 10 * 24 * time.Hour
	}
	return 0
}

// workbuddyAgedRenewal 官方客户端在上次续期满一天后再次续期；
// 不等快过期才续，避免 refresh token 自然到期前没有被滚动（magpie 0.2.92 同口径）。
const workbuddyAgedRenewal = 24 * time.Hour

// AgedRefresh 实现 provider.AgedRefreshProvider：只看长寿命 sign-in 的
// access token 签发时间。非 JWT / 短寿命 token 不因年龄触发续期。
func (c *Client) AgedRefresh(a *auth.Auth) bool {
	if a == nil || strings.TrimSpace(a.RefreshTokenValue()) == "" {
		return false
	}
	iat, exp := a.JWTWindow()
	if iat <= 0 || exp <= iat {
		return false
	}
	if time.Duration(exp-iat)*time.Second < 20*24*time.Hour {
		return false
	}
	return time.Since(time.Unix(iat, 0)) >= workbuddyAgedRenewal
}

var _ provider.AgedRefreshProvider = (*Client)(nil)

// sessionGone 判断一个上游响应是否明确表示 sign-in 已回不来：
// invalid_grant / invalid_token / Offline user session not found，
// 或 revoked 且（HTTP 401 / code 12153）。
//
// 12153 单独出现不算：它是「本次刷新失败」的通用码，正文可能是任何后端
// 服务的答复（magpie 0.2.92 实测）。裸 401 也不算：APISIX 对健康 sign-in
// 的某些路径也会回裸 401（签到路径），那是前台/WAF/限流拒绝。
func sessionGone(status int, body string) bool {
	lower := strings.ToLower(body)
	gone := strings.Contains(lower, "invalid_grant") ||
		strings.Contains(lower, "invalid_token") ||
		strings.Contains(lower, "offline user session not found")
	if !gone && strings.Contains(lower, "revoked") {
		gone = status == http.StatusUnauthorized || provider.CodeMarker(lower, "12153")
	}
	return gone
}

type refreshFailure struct {
	token   [32]byte
	err     error
	delay   time.Duration
	retryAt time.Time
}

// renewedToken 是一次成功续期的结果，按旧 refresh token 缓存 60 秒。
// 同一账号的多个 401 自愈可能先后进入（不是并发），后到的若拿旧 token 再花一次，
// WorkBuddy 会把整个 sign-in 吊销（12153 refresh token revoked）。
type renewedToken struct {
	access    string
	refresh   string
	domain    string
	expiresAt int64
	at        time.Time
}

const renewedKeep = 60 * time.Second

func (c *Client) renewedToken(key [32]byte) (renewedToken, bool) {
	value, ok := c.renewed.Load(key)
	if !ok {
		return renewedToken{}, false
	}
	t := value.(renewedToken)
	if time.Since(t.at) >= renewedKeep {
		c.renewed.Delete(key)
		return renewedToken{}, false
	}
	return t, true
}

func (c *Client) rememberRenewed(key [32]byte, a *auth.Auth) {
	t := renewedToken{access: a.AccessToken, refresh: a.RefreshToken, domain: a.Domain, expiresAt: a.ExpiresAt, at: time.Now()}
	c.renewed.Store(key, t)
	if a.RefreshToken != "" {
		c.renewed.Store(sha256.Sum256([]byte(a.RefreshToken)), t)
	}
	// 清理过期项，避免长跑进程随轮换次数无限增长。
	c.renewed.Range(func(k, v any) bool {
		if time.Since(v.(renewedToken).at) >= renewedKeep {
			c.renewed.Delete(k)
		}
		return true
	})
}

func refreshTokenKey(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

// 按同一份续期凭据退避，重新登录后立即放行。
func (c *Client) refreshData(uid string, req *http.Request) (json.RawMessage, error) {
	key := refreshTokenKey(req.Header.Get("X-Refresh-Token"))
	delay := time.Minute
	if value, ok := c.refreshFailures.Load(uid); ok {
		last := value.(refreshFailure)
		if last.token == key {
			if last.retryAt.IsZero() || time.Now().Before(last.retryAt) {
				return nil, last.err
			}
			delay = min(2*last.delay, 30*time.Minute)
		}
	}
	data, err := c.requestRefresh(req)
	if err == nil {
		c.refreshFailures.Delete(uid)
		return data, nil
	}
	failure := refreshFailure{token: key, err: err, delay: delay}
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.Kind != ErrSessionDead {
		failure.retryAt = time.Now().Add(delay)
	}
	c.refreshFailures.Store(uid, failure)
	return nil, err
}

func (c *Client) requestRefresh(req *http.Request) (json.RawMessage, error) {
	client := *c.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var env struct {
		Code json.RawMessage `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	decodeErr := json.Unmarshal(raw, &env)
	code := strings.Trim(string(env.Code), `"`)
	status := resp.StatusCode
	if status >= 200 && status < 300 && decodeErr == nil && (code == "" || code == "0") && len(env.Data) > 0 && string(env.Data) != "null" {
		return env.Data, nil
	}
	// 12153 也是临时故障的包装码。分类要先看完整响应，错误信息中不回显原文。
	kind, msg := ErrClient, "WorkBuddy 续期未成功，稍后重试"
	switch {
	case sessionGone(status, string(raw)):
		kind, msg = ErrSessionDead, "WorkBuddy 登录已失效，请重新登录"
	case status == http.StatusTooManyRequests:
		kind, msg = ErrSoftRate, "WorkBuddy 续期被限流"
	case status >= 500 || status == http.StatusRequestTimeout:
		kind, msg = ErrServer, "WorkBuddy 续期服务暂不可用"
	}
	return nil, &Error{Kind: kind, Status: status, Msg: msg}
}
