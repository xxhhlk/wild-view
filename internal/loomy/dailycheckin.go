package loomy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"wild-view/internal/auth"
	"wild-view/internal/provider"
)

type dailyCheckIn struct {
	Status       string `json:"status"`
	Amount       *int64 `json:"amount"`
	BusinessDate string `json:"businessDate"`
}

type dailyClaim struct {
	mu              sync.Mutex
	verificationDay string
}

var errDailyCheckInVerification = errors.New("每日签到需要完成安全验证，请在 Loomy 主窗口中领取")

func (c *Client) workspaceCheckin(token, date string) (dailyCheckIn, error) {
	method, path := http.MethodGet, EpPointsSummary
	var body io.Reader
	if date != "" {
		method, path = http.MethodPost, EpDailyCheckIn
		payload, _ := json.Marshal(map[string]string{"businessDate": date})
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, c.workspaceBaseURL()+path, body)
	if err != nil {
		return dailyCheckIn{}, err
	}
	req.Header.Set("token", token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Go 会把自定义 token 头复制到重定向请求。
	client := *c.httpClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return dailyCheckIn{}, err
	}
	defer resp.Body.Close()
	var env struct {
		Success bool            `json:"success"`
		Code    json.RawMessage `json:"code"`
		Data    struct {
			TeamID  string       `json:"teamId"`
			Checkin dailyCheckIn `json:"dailyCheckIn"`
		} `json:"data"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return dailyCheckIn{}, err
	}
	decodeErr := json.Unmarshal(raw, &env)
	status := resp.StatusCode
	code := strings.Trim(string(env.Code), `"`)
	switch {
	case code == "FREE_REWARD_VERIFICATION_REQUIRED":
		return dailyCheckIn{}, errDailyCheckInVerification
	case status == http.StatusUnauthorized || code == "100002" || code == "020002":
		return dailyCheckIn{}, &provider.Error{Kind: provider.ErrSessionDead, Status: status, Msg: "Loomy 登录已失效，请重新登录"}
	case status == http.StatusTooManyRequests:
		return dailyCheckIn{}, &provider.Error{Kind: provider.ErrSoftRate, Status: status, Msg: "每日签到被限流"}
	case status < 200 || status >= 300:
		return dailyCheckIn{}, fmt.Errorf("每日签到请求失败（HTTP %d）", status)
	case decodeErr != nil || !env.Success:
		return dailyCheckIn{}, errors.New("每日签到未收到有效的工作区响应")
	case env.Data.TeamID != "":
		return dailyCheckIn{}, nil
	}
	d := env.Data.Checkin
	d.BusinessDate = strings.TrimSpace(d.BusinessDate)
	return d, nil
}

func (c *Client) ClaimDailyCheckIn(a *auth.Auth) (provider.CheckinReport, error) {
	token := session(a)
	if token == "" {
		return provider.CheckinReport{Status: provider.CheckinNoToken, Msg: "账号缺少 session，请重新登录或导入"}, nil
	}
	// 手动和自动签到可能同时开始，两次读状态之间要等前一次领取结束。
	value, _ := c.dailyClaims.LoadOrStore(a.UID, &dailyClaim{})
	claim := value.(*dailyClaim)
	claim.mu.Lock()
	defer claim.mu.Unlock()
	failed := func(err error) (provider.CheckinReport, error) {
		return provider.CheckinReport{Status: provider.CheckinError, Msg: err.Error()}, err
	}
	state, err := c.workspaceCheckin(token, "")
	if err != nil {
		return failed(fmt.Errorf("读取每日签到状态失败：%w", err))
	}
	switch state.Status {
	case "claimed":
		msg := "每日签到今日已领取"
		if state.Amount != nil {
			msg += fmt.Sprintf("（%d 分）", *state.Amount)
		}
		return provider.CheckinReport{Status: provider.CheckinAlready, Msg: msg}, nil
	case "available":
		if state.BusinessDate == "" {
			return failed(errors.New("每日签到缺少服务端业务日，已跳过领取"))
		}
	default:
		return provider.CheckinReport{Status: provider.CheckinNoCampaign, Msg: "每日签到活动未开启"}, nil
	}
	if claim.verificationDay == state.BusinessDate {
		return failed(errDailyCheckInVerification)
	}
	grant, err := c.workspaceCheckin(token, state.BusinessDate)
	if err != nil {
		if errors.Is(err, errDailyCheckInVerification) {
			claim.verificationDay = state.BusinessDate
		}
		return failed(err)
	}
	if grant.Status != "claimed" || grant.BusinessDate != state.BusinessDate {
		return failed(errors.New("每日签到回执未确认当日领取"))
	}
	if grant.Amount == nil {
		grant.Amount = state.Amount
	}
	report := provider.CheckinReport{Status: provider.CheckinClaimed, Msg: "每日签到成功"}
	if grant.Amount != nil && *grant.Amount > 0 {
		report.Amount = *grant.Amount
		report.Msg = fmt.Sprintf("每日签到 +%d 分", report.Amount)
	}
	return report, nil
}
