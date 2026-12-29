package upstream

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"wild-view/internal/auth"
	"wild-view/internal/provider"
)

func TestWorkBuddyRenewalWindow(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Now()
	for _, tc := range []struct {
		name       string
		life, left time.Duration
		want       bool
	}{
		{"28天剩8天", 28 * day, 8 * day, true},
		{"20天临界", 20 * day, 10 * day, true},
		{"刚签发", 28 * day, 28 * day, false},
		{"短期", 19 * day, 2 * day, false},
		{"短期临期", time.Hour, 5 * time.Minute, true},
		{"非JWT", 0, time.Hour, false},
		{"非JWT临期", 0, 5 * time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp := now.Add(tc.left).Unix()
			token := "opaque"
			if tc.life > 0 {
				claims := fmt.Sprintf(`{"iat":%d,"exp":%d}`, now.Add(tc.left-tc.life).Unix(), exp)
				token = "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
			}
			a := &auth.Auth{Kind: "workbuddy", AccessToken: token, RefreshToken: "rt", ExpiresAt: exp}
			if got := provider.NeedsRenewal(a, New(), 10*time.Minute); got != tc.want {
				t.Fatalf("续期判定 %t", got)
			}
			if provider.NeedsRenewal(a, nil, 10*time.Minute) != a.NeedsRefresh(10*time.Minute) {
				t.Error("影响了其他渠道的提前量")
			}
		})
	}
}

func TestWorkBuddyRefreshRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		kind   provider.ErrKind
	}{
		{"OAuth", 400, `{"error":"invalid_grant"}`, ErrSessionDead},
		{"已失效", 401, `{"code":12153,"msg":"Offline user session not found"}`, ErrSessionDead},
		{"明确撤销", 401, `{"msg":"token revoked"}`, ErrSessionDead},
		{"HTTP 200 业务拒绝", 200, `{"code":12153,"msg":"refresh token revoked"}`, ErrSessionDead},
		{"字符串业务码", 200, `{"code":"12153","msg":"refresh token revoked"}`, ErrSessionDead},
		{"长消息", 400, `{"msg":"` + strings.Repeat("x", 220) + ` invalid_grant"}`, ErrSessionDead},
		{"非吊销业务码", 400, `{"code":121530,"msg":"revoked"}`, ErrClient},
		{"裸401", 401, ``, ErrClient},
		{"临时拒绝", 401, `{"code":12153,"msg":"backend error"}`, ErrClient},
		{"服务故障", 502, `{"code":12153,"msg":"bad gateway"}`, ErrServer},
		{"限流", 429, `{"code":12153}`, ErrSoftRate},
		{"凭据回显", 400, `{"msg":"failed secret-session"}`, ErrClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New()
			c.HTTP.Transport = rtFunc(func(*http.Request) (*http.Response, error) { return jsonResp(tc.status, tc.body), nil })
			a := &auth.Auth{AccessToken: "secret-session", RefreshToken: "rt", ExpiresAt: 123}
			err := c.RefreshToken(a)
			var ue *Error
			if !errors.As(err, &ue) || ue.Kind != tc.kind || ue.Status != tc.status {
				t.Fatalf("续期分类不符 %v", err)
			}
			if strings.Contains(err.Error(), "secret-session") {
				t.Error("错误信息中含有凭据")
			}
			if a.AccessToken != "secret-session" || a.RefreshToken != "rt" || a.ExpiresAt != 123 {
				t.Error("失败改写了凭据")
			}
		})
	}
}

func TestWorkBuddyRefreshBackoff(t *testing.T) {
	c := New()
	calls := 0
	c.HTTP.Transport = rtFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("X-Refresh-Token") == "relogin" {
			return jsonResp(200, `{"code":0,"data":{"accessToken":"new"}}`), nil
		}
		return jsonResp(401, `{"code":12153,"msg":"backend busy"}`), nil
	})
	a := &auth.Auth{UID: "u", RefreshToken: "first", AccessToken: "old", ExpiresAt: 123}
	for range 3 {
		if err := c.RefreshToken(a); err == nil {
			t.Fatal("应返回临时拒绝")
		}
	}
	if calls != 1 {
		t.Fatalf("退避期间发了 %d 次续期请求", calls)
	}
	for _, delay := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		v, _ := c.refreshFailures.Load(a.UID)
		last := v.(refreshFailure)
		if last.delay != delay*time.Minute {
			t.Fatalf("退避时间 %v", last.delay)
		}
		last.retryAt = time.Now().Add(-time.Second)
		c.refreshFailures.Store(a.UID, last)
		if err := c.RefreshToken(a); err == nil {
			t.Fatal("应再次收到拒绝")
		}
	}
	a.RefreshToken = "relogin"
	if err := c.RefreshToken(a); err != nil || a.AccessToken != "new" || a.RefreshToken != "relogin" || a.ExpiresAt != 123 {
		t.Fatalf("重新登录后未恢复，err=%v", err)
	}
	if _, ok := c.refreshFailures.Load(a.UID); ok {
		t.Error("续期成功后仍在退避")
	}
}

func TestAgedRefresh(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	cases := []struct {
		name string
		iat  time.Time
		life time.Duration
		want bool
	}{
		{"长寿命满 25 小时", now.Add(-25 * time.Hour), 28 * day, true},
		{"长寿命未满 23 小时", now.Add(-23 * time.Hour), 28 * day, false},
		{"短寿命满 25 小时", now.Add(-25 * time.Hour), time.Hour, false},
	}
	c := New()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims := fmt.Sprintf(`{"iat":%d,"exp":%d}`, tc.iat.Unix(), tc.iat.Add(tc.life).Unix())
			token := "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
			a := &auth.Auth{Kind: "workbuddy", AccessToken: token, RefreshToken: "rt"}
			if got := c.AgedRefresh(a); got != tc.want {
				t.Fatalf("AgedRefresh = %v, want %v", got, tc.want)
			}
		})
	}
	if c.AgedRefresh(nil) || c.AgedRefresh(&auth.Auth{AccessToken: "opaque", RefreshToken: "rt"}) {
		t.Fatal("nil / 非 JWT 不应因年龄触发续期")
	}
}

func TestWorkBuddyRefreshRequest(t *testing.T) {
	for _, tc := range []struct{ name, domain, tenant, wantDomain string }{
		{"个人", "", "", "copilot.tencent.com"},
		{"企业", "tenant.example", "enterprise-1", "tenant.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New()
			c.HTTP.Transport = rtFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.Path != "/v2/plugin/auth/token/refresh" {
					t.Fatal("续期请求路径或方法错误")
				}
				for key, want := range map[string]string{"X-Domain": tc.wantDomain, "X-Tenant-Id": tc.tenant, "X-Enterprise-Id": tc.tenant, "X-Auth-Refresh-Source": "plugin", "X-Refresh-Token": "rt", "Authorization": ""} {
					if r.Header.Get(key) != want {
						t.Errorf("请求头 %s 错误", key)
					}
				}
				if r.Body == nil {
					t.Fatal("续期缺少 JSON 请求体")
				}
				body, _ := io.ReadAll(r.Body)
				if string(body) != "{}" {
					t.Error("续期请求体错误")
				}
				return jsonResp(200, `{"code":0,"data":{"accessToken":"new","refreshToken":"next","expiresIn":3600}}`), nil
			})
			a := &auth.Auth{Domain: tc.domain, EnterpriseID: tc.tenant, AccessToken: "old", RefreshToken: "rt"}
			if err := c.RefreshToken(a); err != nil {
				t.Fatal(err)
			}
			if a.AccessToken != "new" || a.RefreshToken != "next" || a.NeedsRefresh(50*time.Minute) {
				t.Fatal("续期未正确轮换")
			}
		})
	}
}
