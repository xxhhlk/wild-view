package loomy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"wild-view/internal/auth"
	"wild-view/internal/provider"
)

const (
	dailyAvailable = `{"success":true,"data":{"dailyCheckIn":{"status":"available","amount":2000,"businessDate":"2026-12-29"}}}`
	dailyClaimed   = `{"success":true,"data":{"dailyCheckIn":{"status":"claimed","amount":1800,"businessDate":"2026-12-29"}}}`
	verification   = `{"success":false,"code":"FREE_REWARD_VERIFICATION_REQUIRED"}`
)

func TestWorkspaceCheckin(t *testing.T) {
	for _, tc := range []struct {
		name             string
		summary, receipt string
		httpStatus       int
		status           provider.CheckinStatus
		amount           int64
		message          string
		dead             bool
	}{
		{"回执金额优先", dailyAvailable, dailyClaimed, 200, provider.CheckinClaimed, 1800, "1800", false},
		{"缺金额沿用状态", dailyAvailable, `{"success":true,"data":{"dailyCheckIn":{"status":"claimed","businessDate":"2026-12-29"}}}`, 200, provider.CheckinClaimed, 2000, "2000", false},
		{"零分不推算", dailyAvailable, strings.Replace(dailyClaimed, "1800", "0", 1), 200, provider.CheckinClaimed, 0, "", false},
		{"已领", dailyClaimed, "", 200, provider.CheckinAlready, 0, "1800", false},
		{"无活动", `{"success":true,"data":{}}`, "", 200, provider.CheckinNoCampaign, 0, "", false},
		{"团队账号", strings.Replace(dailyAvailable, `"dailyCheckIn":`, `"teamId":"team","dailyCheckIn":`, 1), "", 200, provider.CheckinNoCampaign, 0, "", false},
		{"未开启", strings.Replace(dailyAvailable, "available", "inactive", 1), "", 200, provider.CheckinNoCampaign, 0, "", false},
		{"未知状态", strings.Replace(dailyAvailable, "available", "new", 1), "", 200, provider.CheckinNoCampaign, 0, "", false},
		{"无业务日", strings.Replace(dailyAvailable, "2026-12-29", " ", 1), "", 200, provider.CheckinError, 0, "业务日", false},
		{"读失败", `{"success":false,"error":"secret-session"}`, "", 200, provider.CheckinError, 0, "", false},
		{"读非 JSON", `secret-session`, "", 502, provider.CheckinError, 0, "", false},
		{"读取会话失效", `{"success":false,"code":100002}`, "", 200, provider.CheckinError, 0, "", true},
		{"认证失败", `{}`, "", 401, provider.CheckinError, 0, "", true},
		{"领取会话失效", dailyAvailable, `{"success":false,"code":"100002"}`, 200, provider.CheckinError, 0, "", true},
		{"需验证", dailyAvailable, verification, 200, provider.CheckinError, 0, "安全验证", false},
		{"403 需验证", dailyAvailable, verification, 403, provider.CheckinError, 0, "安全验证", false},
		{"错误业务日", dailyAvailable, strings.Replace(dailyClaimed, "12-29", "12-30", 1), 200, provider.CheckinError, 0, "", false},
		{"未确认", dailyAvailable, dailyAvailable, 200, provider.CheckinError, 0, "", false},
		{"空回执", dailyAvailable, `{"success":true,"data":{}}`, 200, provider.CheckinError, 0, "", false},
		{"非成功 HTTP", dailyAvailable, dailyClaimed, 503, provider.CheckinError, 0, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("token") != "secret-session" || r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "" || r.Header.Get("traceparent") != "" || r.Header.Get("loomy-version") != "" {
					t.Error("工作区请求头错误")
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /api/workspace/auth/points-summary":
					reads.Add(1)
					if tc.receipt == "" {
						w.WriteHeader(tc.httpStatus)
					}
					io.WriteString(w, tc.summary)
				case "POST /api/workspace/points/daily-check-in":
					writes.Add(1)
					body, _ := io.ReadAll(r.Body)
					if string(body) != `{"businessDate":"2026-12-29"}` || r.Header.Get("Content-Type") != "application/json" {
						t.Errorf("领取参数错误 %s", body)
					}
					w.WriteHeader(tc.httpStatus)
					io.WriteString(w, tc.receipt)
				default:
					t.Errorf("非预期请求 %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			c := &Client{HTTP: srv.Client(), WorkspaceBase: srv.URL, Base: "http://127.0.0.1:0"}
			rep, err := c.ClaimDailyCheckIn(&auth.Auth{UID: "u", AccessToken: "secret-session"})
			var pe *provider.Error
			dead := errors.As(err, &pe) && pe.Kind == provider.ErrSessionDead
			if rep.Status != tc.status || rep.Amount != tc.amount || !strings.Contains(rep.Msg, tc.message) || dead != tc.dead || (err != nil) != (tc.status == provider.CheckinError) {
				t.Fatalf("结果 %+v err=%v", rep, err)
			}
			if strings.Contains(rep.Msg, "secret-session") || err != nil && strings.Contains(err.Error(), "secret-session") {
				t.Error("返回了服务端回显的会话信息")
			}
			var wantWrites int32
			if tc.receipt != "" {
				wantWrites = 1
			}
			if reads.Load() != 1 || writes.Load() != wantWrites {
				t.Fatalf("读取 %d 次，领取 %d 次", reads.Load(), writes.Load())
			}
		})
	}
}

func TestIndependentLoomyRewards(t *testing.T) {
	const petGrant = `{"code":"000000","data":{"granted":true,"grantedPoints":100}}`
	const petMiss = `{"code":"000000","data":{"granted":false}}`
	for _, tc := range []struct {
		name, summary, reward string
		status                provider.CheckinStatus
		amount                int64
		petCalls              int32
	}{
		{"各自业务日", dailyAvailable, petGrant, provider.CheckinClaimed, 1900, 2},
		{"打工未达标", dailyAvailable, petMiss, provider.CheckinClaimed, 1800, 2},
		{"已签且打工未达标", dailyClaimed, petMiss, provider.CheckinAlready, 0, 2},
		{"已签仍可领打工", dailyClaimed, petGrant, provider.CheckinClaimed, 100, 2},
		{"每日签到读失败", `{"success":false}`, petGrant, provider.CheckinClaimed, 100, 2},
		{"无每日活动", `{"success":true,"data":{}}`, petMiss, provider.CheckinError, 0, 2},
		{"登录失效", `{"success":false,"code":"100002"}`, "", provider.CheckinError, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			workspace := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case EpPointsSummary:
					io.WriteString(w, tc.summary)
				case EpDailyCheckIn:
					if tc.summary != dailyAvailable {
						t.Error("重复领取")
					}
					io.WriteString(w, dailyClaimed)
				default:
					t.Errorf("工作区路径错误 %s", r.URL.Path)
				}
			}))
			defer workspace.Close()
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch r.URL.Path {
				case EpPetWork:
					io.WriteString(w, snapJSON)
				case EpPetWorkRewards:
					b, _ := io.ReadAll(r.Body)
					if !strings.Contains(string(b), `"businessDate":"2026-10-17"`) {
						t.Errorf("打工业务日错误 %s", b)
					}
					io.WriteString(w, tc.reward)
				default:
					t.Errorf("网关路径错误 %s", r.URL.Path)
				}
			}))
			defer gateway.Close()
			c := &Client{HTTP: gateway.Client(), WorkspaceBase: workspace.URL, Base: gateway.URL}
			rep, err := c.DailyCheckinReport(&auth.Auth{UID: "u", AccessToken: "session"})
			if rep.Status != tc.status || rep.Amount != tc.amount || (err != nil) != (tc.status == provider.CheckinError) || calls.Load() != tc.petCalls {
				t.Fatalf("结果 %+v err=%v 宠物请求 %d 次", rep, err, calls.Load())
			}
			if tc.reward == petMiss && !strings.Contains(rep.Msg, "档位") {
				t.Fatalf("未显示宠物打工结果 %s", rep.Msg)
			}
		})
	}
}

func TestDailyVerificationDoesNotRetrySameBusinessDay(t *testing.T) {
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writes.Add(1)
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, verification)
			return
		}
		if r.Header.Get("token") == "tomorrow" {
			io.WriteString(w, strings.Replace(dailyAvailable, "12-29", "12-30", 1))
			return
		}
		io.WriteString(w, dailyAvailable)
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), WorkspaceBase: srv.URL}
	for _, tc := range []struct {
		uid, session string
		want         int32
	}{
		{"one", "today", 1}, {"one", "today", 1}, {"two", "today", 2}, {"one", "tomorrow", 3},
	} {
		r, err := c.ClaimDailyCheckIn(&auth.Auth{UID: tc.uid, AccessToken: tc.session})
		if !errors.Is(err, errDailyCheckInVerification) || !strings.Contains(r.Msg, "主窗口") || writes.Load() != tc.want {
			t.Fatalf("%s %s 返回 %+v，领取 %d 次", tc.uid, tc.session, r, writes.Load())
		}
	}
}

func TestLoomyCheckinMissingSession(t *testing.T) {
	for _, a := range []*auth.Auth{nil, {AccessToken: " "}} {
		rep, err := (&Client{WorkspaceBase: ":", Base: ":"}).DailyCheckinReport(a)
		if err != nil || rep.Status != provider.CheckinNoToken {
			t.Fatalf("%+v err=%v", rep, err)
		}
	}
}
