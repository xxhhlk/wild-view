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

type refreshFailure struct {
	token   [32]byte
	err     error
	delay   time.Duration
	retryAt time.Time
}

// 按同一份续期凭据退避，重新登录后立即放行。
func (c *Client) refreshData(uid string, req *http.Request) (json.RawMessage, error) {
	key := sha256.Sum256([]byte(req.Header.Get("X-Refresh-Token")))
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
	lower := strings.ToLower(string(raw))
	kind, msg := ErrClient, "WorkBuddy 续期未成功，稍后重试"
	switch {
	case strings.Contains(lower, "invalid_grant"), strings.Contains(lower, "offline user session not found"),
		strings.Contains(lower, "revoked") && (status == http.StatusUnauthorized || code == "12153" || provider.CodeMarker(lower, "12153")):
		kind, msg = ErrSessionDead, "WorkBuddy 登录已失效，请重新登录"
	case status == http.StatusTooManyRequests:
		kind, msg = ErrSoftRate, "WorkBuddy 续期被限流"
	case status >= 500 || status == http.StatusRequestTimeout:
		kind, msg = ErrServer, "WorkBuddy 续期服务暂不可用"
	}
	return nil, &Error{Kind: kind, Status: status, Msg: msg}
}
