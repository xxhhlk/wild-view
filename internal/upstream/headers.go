// Package headers 构造上游 API 请求头（common / billing / checkin / model / refresh）。
// 规则来自 magpie 0.2.92 的实测取证（2026-12-20）：
//
//	UA           = "WorkBuddy/<app> WorkBuddy/<app> CLI/<cli>"
//	X-IDE-Version= <app>（桌面版本）
//	X-Product    = product.json 的 deploymentType（SaaS）
//
// WorkBuddy 5.13.2（内嵌 @genie/agent-cli 2.185.0）是国内版更新源当时的最新构建；
// 旧值 5.8.3 / 2.161.0 已落后多个版本，登录、续期、账单、模型目录都带同一套旧身份，
// 容易被上游按过期客户端处理。
package upstream

import (
	"net/http"
	"runtime"

	"wild-view/internal/auth"
)

const (
	clientUA         = "WorkBuddy/5.13.2 WorkBuddy/5.13.2 CLI/2.185.0"
	defaultClientVer = "5.13.2"
	apiHostCN        = "copilot.tencent.com"
	apiHostGlobal    = "www.workbuddy.ai"
)

// apiHostFor 返回请求实际使用的 API host；账号自带 domain（企业/云托管）时优先。
// magpie 的 domainOf 也是这个口径：个人账号发的是 API host，不是占位头。
func apiHostFor(a *auth.Auth) string {
	if a != nil && a.Domain != "" {
		return a.Domain
	}
	if a != nil && a.Region() == "global" {
		return apiHostGlobal
	}
	return apiHostCN
}

// CommonHeaders 设置所有 API 共享的请求头。
func CommonHeaders(req *http.Request, a *auth.Auth) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("User-Agent", clientUA)
	req.Header.Set("Accept-Language", acceptLanguageFor(a))
}

// BillingHeaders billing 接口请求头。
//
// 旧实现只带 Authorization/UID/Domain，没有 User-Agent，Go 会补默认的
// Go-http-client/1.1；magpie 的账单请求带 WorkBuddy/<app> + X-Product +
// X-IDE-Type + Accept-Language，缺失这些会把余额/签到请求暴露成非客户端流量。
func BillingHeaders(req *http.Request, a *auth.Auth) {
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "WorkBuddy/"+defaultClientVer)
	req.Header.Set("X-Product", "SaaS")
	req.Header.Set("X-IDE-Type", "WorkBuddy")
	req.Header.Set("Accept-Language", acceptLanguageFor(a))
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
	if a.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		req.Header.Set("X-Tenant-Id", a.EnterpriseID)
	}
	req.Header.Set("X-Domain", apiHostFor(a))
}

// CheckinHeaders 签到接口专用头：5.12.0 起桌面端签到走 Electron 自身 UA，
// 不是余额查询的 WorkBuddy/<app>。沿用 BillingHeaders 的鉴权与归属头，只换 UA。
func CheckinHeaders(req *http.Request, a *auth.Auth) {
	BillingHeaders(req, a)
	req.Header.Set("User-Agent", checkinAgent())
}

// ModelHeaders 模型目录 / 费率接口头，与 magpie 的 liveModels 同形：
// 完整 CLI UA + 鉴权 + 归属头，但不像 chat 那样带会话头族与 X-Private-Data。
func ModelHeaders(req *http.Request, a *auth.Auth) {
	CommonHeaders(req, a)
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
	req.Header.Set("X-Domain", apiHostFor(a))
	if a.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		req.Header.Set("X-Tenant-Id", a.EnterpriseID)
	}
	req.Header.Set("X-Product", "SaaS")
	req.Header.Set("X-IDE-Type", "WorkBuddy")
	req.Header.Set("X-IDE-Name", "WorkBuddy")
	req.Header.Set("X-IDE-Version", defaultClientVer)
	req.Header.Set("X-Agent-Intent", "craft")
	req.Header.Set("X-Agent-Purpose", "conversation")
}

func checkinAgent() string {
	osPart := "Windows NT 10.0; Win64; x64"
	if runtime.GOOS == "darwin" {
		osPart = "Macintosh; Intel Mac OS X 10_15_7"
	}
	return "Mozilla/5.0 (" + osPart + ") AppleWebKit/537.36 (KHTML, like Gecko) WorkBuddy/" +
		defaultClientVer + " Chrome/138.0.7204.251 Electron/37.10.3 Safari/537.36"
}

// RefreshHeaders refresh 端点专属头（X-Refresh-Token 只允许出现在这里）。
// **调用方必须持有 a.Lock()**（本函数直接读 a.RefreshToken，不加锁——
// 若调用方未持锁，与 keepalive 刷新写回构成数据竞争）。
//
// 头集合与官方客户端（及其插件）发往 /v2/plugin/auth/token/refresh 的一致：
//   - X-Domain：账号 domain；个人账号发实际 API host（magpie 同口径）。
//   - X-Enterprise-Id + X-Tenant-Id：企业账号两个都发（官方 auth interceptor
//     对所有请求同值双写；缺 Tenant-Id 时上游按个人账号处理）。
//   - X-Auth-Refresh-Source: plugin：声明这次续期来自插件。
func RefreshHeaders(req *http.Request, a *auth.Auth) {
	CommonHeaders(req, a)
	req.Header.Set("X-Refresh-Token", a.RefreshToken)
	req.Header.Set("X-Domain", apiHostFor(a))
	if a.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		req.Header.Set("X-Tenant-Id", a.EnterpriseID)
	}
	req.Header.Set("X-Auth-Refresh-Source", "plugin")
}

func acceptLanguageFor(a *auth.Auth) string {
	if a != nil && a.Region() == "global" {
		return "en-US"
	}
	return "zh-CN"
}
