package app

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"wild-view/internal/auth"
	"wild-view/internal/config"
	"wild-view/internal/login"
	logintrae "wild-view/internal/login_trae"
	"wild-view/internal/pool"
	"wild-view/internal/provider"
	"wild-view/internal/scheduler"
	"wild-view/internal/upstream"
)

func TestWorkBuddyCreditRenewal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		transient bool
	}{{"轮换并保存", false}, {"临时拒绝仍能查余额", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var refresh, reads atomic.Int32
			now := time.Now()
			claims := fmt.Sprintf(`{"iat":%d,"exp":%d}`, now.Add(-20*24*time.Hour).Unix(), now.Add(8*24*time.Hour).Unix())
			old := "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v2/plugin/auth/token/refresh":
					refresh.Add(1)
					if tc.transient {
						w.WriteHeader(503)
						io.WriteString(w, `{"code":12153}`)
						return
					}
					io.WriteString(w, `{"code":0,"data":{"accessToken":"new","refreshToken":"rotated","expiresIn":2419200}}`)
				case "/v2/billing/meter/get-user-resource":
					reads.Add(1)
					want := "new"
					if tc.transient {
						want = old
					}
					if r.Header.Get("Authorization") != "Bearer "+want || r.Header.Get("X-Refresh-Token") != "" {
						t.Error("余额请求凭据错误")
					}
					io.WriteString(w, `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"PackageName":"test","CapacityRemain":321}]}}}}`)
				default:
					t.Errorf("未预期的接口 %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
			a, p := newTestApp(t, provider.WorkBuddy, up, "wb-test")
			acct := p.AuthByUID("wb-test")
			acct.AccessToken, acct.Domain, acct.ExpiresAt = old, "", now.Add(8*24*time.Hour).Unix()
			acct.FilePath = filepath.Join(a.cfg.AuthDir, "workbuddy-test.json")
			if err := acct.SaveAtomic(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			a.StartCreditAutoRefresh(ctx, []provider.Kind{provider.WorkBuddy}, time.Hour)
			cancel()
			a.bgRefresh.Wait()
			if st, _ := p.Status(acct.UID); st.Credits != 321 || st.Disabled {
				t.Errorf("自动查询后余额 %d，停用 %t", st.Credits, st.Disabled)
			}
			if got, err := a.RefreshCredits(acct.UID); err != nil || got != 321 {
				t.Errorf("手动查询结果 %d %v", got, err)
			}
			if reads.Load() != 2 || refresh.Load() != 1 {
				t.Errorf("查询 %d 次，续期 %d 次", reads.Load(), refresh.Load())
			}
			raw, err := os.ReadFile(acct.FilePath)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := auth.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if tc.transient {
				if saved.AccessToken != old || saved.RefreshToken != "r" {
					t.Error("失败时持久化凭据发生变化")
				}
			} else if saved.AccessToken != "new" || saved.RefreshToken != "rotated" {
				t.Error("轮换未持久化")
			}
		})
	}
}

func TestLateUnauthorizedReusesNewCredential(t *testing.T) {
	up := &fakeUpstream{}
	a, p := newTestApp(t, provider.WorkBuddy, up, "late")
	acct := p.AuthByUID("late")
	old := acct.AccessTokenValue()
	acct.AccessToken = "new"
	err := &provider.Error{Kind: provider.ErrSessionDead, Status: http.StatusUnauthorized}
	if !a.refreshIfSessionDead(a.runtime(provider.WorkBuddy), acct, old, err) || up.refreshCalls.Load() != 0 {
		t.Fatal("收到旧令牌的延迟 401 后应直接使用新令牌重试")
	}
}

// fakeUpstream 只实现 UserResource / RefreshToken，其余为空实现。
type fakeUpstream struct {
	resourceCalls atomic.Int32
	checkinCalls  atomic.Int32
	remain        int64
	failResource  atomic.Bool
	// sessionDead 为 true 时 UserResourceDetail 先报一次 401（模拟本地 token 已失效），
	// 刷新后恢复——用于验证「401 自愈」。
	sessionDead  atomic.Bool
	refreshCalls atomic.Int32
}

func (f *fakeUpstream) RefreshToken(a *auth.Auth) error {
	f.refreshCalls.Add(1)
	f.sessionDead.Store(false) // 刷新即恢复
	return nil
}

func (f *fakeUpstream) FetchModels(a *auth.Auth) ([]provider.ModelInfo, error) { return nil, nil }

func (f *fakeUpstream) FetchModelPricing(a *auth.Auth) ([]provider.ModelPricing, error) {
	return nil, nil
}

func (f *fakeUpstream) UserResource(a *auth.Auth) (int64, error) {
	f.resourceCalls.Add(1)
	if f.failResource.Load() {
		return 0, io.ErrUnexpectedEOF
	}
	return f.remain, nil
}

// UserResourceDetail 与 UserResource 同源：remain 即可用余额，unusable 固定 0。
// 计入 resourceCalls，因为生产代码的刷新路径只走 Detail（不再调 UserResource）。
func (f *fakeUpstream) UserResourceDetail(a *auth.Auth) (int64, []provider.ResourceItem, error) {
	f.resourceCalls.Add(1)
	if f.sessionDead.Load() {
		return 0, nil, &provider.Error{Kind: provider.ErrSessionDead, Status: 401, Msg: "token invalid"}
	}
	if f.failResource.Load() {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return f.remain, []provider.ResourceItem{{Name: "套餐", Remain: f.remain, Usable: true}}, nil
}

func (f *fakeUpstream) DailyCheckin(a *auth.Auth) error {
	f.checkinCalls.Add(1)
	return nil
}

// newTestApp 构造仅含单个渠道的最小 App。
func newTestApp(t *testing.T, kind provider.Kind, up provider.Upstream, uid string) (*App, *pool.Pool) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateFile = filepath.Join(dir, "state.json")
	cfg.AuthDir = dir

	p := pool.New(filepath.Join(dir, "state-"+kind.String()+".json"))
	p.Add(&auth.Auth{Kind: kind.String(), UID: uid, AccessToken: "t", RefreshToken: "r", Domain: "www.workbuddy.ai"})

	a, err := New(Options{
		ConfigPath: filepath.Join(dir, "config.json"),
		Config:     cfg,
		Runtimes: map[provider.Kind]*Runtime{
			kind: {Kind: kind, Pool: p, Upstream: up},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(a.Close)
	return a, p
}

func TestLoginCheckinRespectsSwitchAndRefreshesCredits(t *testing.T) {
	for _, kind := range []provider.Kind{provider.WorkBuddy, provider.TraeWork} {
		for _, enabled := range []bool{false, true} {
			name := kind.String() + "/disabled"
			if enabled {
				name = kind.String() + "/enabled"
			}
			t.Run(name, func(t *testing.T) {
				const uid = "login-test"
				up := &fakeUpstream{remain: 347}
				a, p := newTestApp(t, kind, up, uid)
				rt := a.runtime(kind)
				rt.Scheduler = scheduler.New(scheduler.Config{Pool: p, Upstream: up})
				if err := a.SetCheckinEnabled(enabled); err != nil {
					t.Fatalf("设置签到开关: %v", err)
				}
				if kind == provider.WorkBuddy {
					a.completeLogin(login.Result{UID: uid, AccessToken: "token", RefreshToken: "refresh", ExpiresIn: 86400})
				} else {
					a.completeTraeLogin(logintrae.Result{UID: uid, AccessToken: "token", RefreshToken: "refresh", ExpiresAt: time.Now().Add(24 * time.Hour).Unix()})
				}

				// 开启时签到本身会查询余额，还要等登录后的独立余额刷新完成。
				wantResources := int32(1)
				wantCheckins := int32(0)
				if enabled {
					wantResources = 2
					wantCheckins = 1
				}
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					st, ok := p.Status(uid)
					if ok && st.Credits == 347 && up.resourceCalls.Load() >= wantResources {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if st, ok := p.Status(uid); !ok || st.Credits != 347 {
					t.Errorf("登录后余额未刷新: ok=%v credits=%d", ok, st.Credits)
				}
				if got := up.resourceCalls.Load(); got < wantResources {
					t.Errorf("余额查询次数=%d，至少需要 %d 次", got, wantResources)
				}
				if got := up.checkinCalls.Load(); got != wantCheckins {
					t.Errorf("签到调用次数=%d，期望 %d", got, wantCheckins)
				}
			})
		}
	}
}

// TestCreditAutoRefreshRunsImmediatelyAndPeriodically 启动即刷一次，之后按间隔重复。
func TestCreditAutoRefreshRunsImmediatelyAndPeriodically(t *testing.T) {
	up := &fakeUpstream{remain: 347}
	a, p := newTestApp(t, provider.WorkBuddyAI, up, "uid-1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.StartCreditAutoRefresh(ctx, []provider.Kind{provider.WorkBuddyAI}, 120*time.Millisecond)

	// 启动即刷：等待首次写入
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := p.Status("uid-1"); ok && st.Credits == 347 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st, _ := p.Status("uid-1"); st.Credits != 347 {
		t.Fatalf("启动未自动刷新积分，credits=%d", st.Credits)
	}

	// 周期性：等待至少再来一次
	first := up.resourceCalls.Load()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if up.resourceCalls.Load() > first {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if up.resourceCalls.Load() <= first {
		t.Fatalf("未按间隔重复刷新（calls=%d）", up.resourceCalls.Load())
	}
}

// TestCreditAutoRefreshScopedToKinds 未传入的渠道不应被刷新（保护国内版行为）。
func TestCreditAutoRefreshScopedToKinds(t *testing.T) {
	wba := &fakeUpstream{remain: 100}
	wb := &fakeUpstream{remain: 999}
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateFile = filepath.Join(dir, "state.json")
	cfg.AuthDir = dir

	pA := pool.New(filepath.Join(dir, "state-a.json"))
	pA.Add(&auth.Auth{Kind: "workbuddyai", UID: "a", AccessToken: "t", RefreshToken: "r"})
	pB := pool.New(filepath.Join(dir, "state-b.json"))
	pB.Add(&auth.Auth{Kind: "workbuddy", UID: "b", AccessToken: "t", RefreshToken: "r"})

	a, err := New(Options{
		ConfigPath: filepath.Join(dir, "config.json"),
		Config:     cfg,
		Runtimes: map[provider.Kind]*Runtime{
			provider.WorkBuddyAI: {Kind: provider.WorkBuddyAI, Pool: pA, Upstream: wba},
			provider.WorkBuddy:   {Kind: provider.WorkBuddy, Pool: pB, Upstream: wb},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(a.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.StartCreditAutoRefresh(ctx, []provider.Kind{provider.WorkBuddyAI}, 80*time.Millisecond)
	time.Sleep(500 * time.Millisecond)

	if wba.resourceCalls.Load() == 0 {
		t.Errorf("workbuddyai 应被刷新")
	}
	if n := wb.resourceCalls.Load(); n != 0 {
		t.Errorf("workbuddy（国内版）不应被此循环刷新，却调用了 %d 次", n)
	}
	if st, _ := pB.Status("b"); st.Credits != 0 {
		t.Errorf("国内版积分被改动：%d", st.Credits)
	}
}

// TestCreditAutoRefreshSurvivesFailure 单账号失败不应中断循环。
func TestCreditAutoRefreshSurvivesFailure(t *testing.T) {
	up := &fakeUpstream{remain: 50}
	up.failResource.Store(true)
	a, p := newTestApp(t, provider.WorkBuddyAI, up, "uid-x")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.StartCreditAutoRefresh(ctx, []provider.Kind{provider.WorkBuddyAI}, 60*time.Millisecond)
	// 等「至少跑过一轮失败」再放开，不用固定墙钟：全量并发（-parallel 13）下本机调度能把
	// 300ms 拖到秒级，旧写法出现过假失败。
	warm := time.Now().Add(3 * time.Second)
	for up.resourceCalls.Load() == 0 && time.Now().Before(warm) {
		time.Sleep(10 * time.Millisecond)
	}

	// 放开失败，循环应继续并在下个周期成功（预算同样给宽，只验「不死循环不退出」这一语义）
	up.failResource.Store(false)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := p.Status("uid-x"); ok && st.Credits == 50 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("失败后未恢复刷新，calls=%d", up.resourceCalls.Load())
}

// TestCreditAutoRefreshCancels 取消 ctx 后应停止刷新。
func TestCreditAutoRefreshCancels(t *testing.T) {
	up := &fakeUpstream{remain: 10}
	a, _ := newTestApp(t, provider.WorkBuddyAI, up, "uid-c")

	ctx, cancel := context.WithCancel(context.Background())
	a.StartCreditAutoRefresh(ctx, []provider.Kind{provider.WorkBuddyAI}, 50*time.Millisecond)
	// 先确认真的跑过一轮（否则「从来没刷新」也会让后面的断言空转变绿）
	warm := time.Now().Add(3 * time.Second)
	for up.resourceCalls.Load() == 0 && time.Now().Before(warm) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	// 基线必须在 cancel **之后**取：取消时可能正好有一个请求在途，它结束后会计一次，
	// 旧写法在 in-flight 期间取基线 ⇒ 全量并发下假红（实测 0.90s 那一轮）。
	time.Sleep(500 * time.Millisecond)
	after := up.resourceCalls.Load()
	time.Sleep(1200 * time.Millisecond) // 足够走 20+ 个 50ms 周期
	if up.resourceCalls.Load() != after {
		t.Errorf("取消后仍在刷新：%d → %d", after, up.resourceCalls.Load())
	}
}

// ---------------------------------------------------------------------------
// 模型列表 ⊕ 费率 的合并逻辑
// ---------------------------------------------------------------------------

// TestBuildFeesChannels 以 models 列表为基准，逐行配费率；
// 无对应费率条目的模型标记 Priced=false（前端显示 unknown）。
func TestBuildFeesChannels(t *testing.T) {
	models := map[provider.Kind][]provider.ModelInfo{
		provider.WorkBuddyAI: {
			{ID: "hy3", ContextWindow: 192000},                  // 有费率且免费
			{ID: "glm-5.2", ContextWindow: 1000000},             // 有费率且付费
			{ID: "deepseek-v4.1-flash", ContextWindow: 1000000}, // 硬编码，无费率
		},
	}
	pricing := []provider.ModelPricing{
		{Channel: "workbuddyai", Model: "hy3", Rate: 0, Note: "Free now"},
		{Channel: "workbuddyai", Model: "glm-5.2", Rate: 0.79},
		// 上游多返回一个 models 列表里没有的模型 → 不应出现在结果中
		{Channel: "workbuddyai", Model: "ghost-model", Rate: 9.99},
	}

	got := buildFeesChannels(models, pricing, []provider.Kind{provider.WorkBuddyAI})
	if len(got) != 1 {
		t.Fatalf("want 1 channel, got %d", len(got))
	}
	rows := got[0].Models
	if len(rows) != 3 {
		t.Fatalf("want 3 rows (只按 models 列表), got %d: %+v", len(rows), rows)
	}
	byID := map[string]feesModelRow{}
	for _, r := range rows {
		byID[r.Model] = r
	}
	if r := byID["hy3"]; !r.Priced || !r.Free || r.Rate != 0 || r.Note != "Free now" {
		t.Errorf("hy3 应为已定价且免费: %+v", r)
	}
	if r := byID["glm-5.2"]; !r.Priced || r.Free || r.Rate != 0.79 {
		t.Errorf("glm-5.2 应为已定价付费: %+v", r)
	}
	if r := byID["deepseek-v4.1-flash"]; r.Priced {
		t.Errorf("硬编码模型应标记为未定价（unknown）: %+v", r)
	}
	if _, ok := byID["ghost-model"]; ok {
		t.Errorf("费率接口中多余、且不在 models 列表的模型不应展示")
	}
	// 排序：免费在前，付费次之，未定价置后
	if rows[0].Model != "hy3" || rows[1].Model != "glm-5.2" || rows[2].Model != "deepseek-v4.1-flash" {
		t.Errorf("排序应为 免费→付费→未定价，实得 %s,%s,%s", rows[0].Model, rows[1].Model, rows[2].Model)
	}
}

// TestBuildFeesChannelsNoPricing 无费率数据时全部为 unknown，不应丢失模型。
// TestFeeChannelOrderCoversAllKinds：费率面板的渠道清单必须覆盖**全部已实现渠道**。
//
// 为什么必须锁（2026-10-12 实测踩坑）：buildFeesChannels 只遍历 feeChannelOrder，
// 没在表里的渠道**永远不会出现在面板**，而 /v1/models 与 CachedChannelModels 都有它
// ⇒ 表现为「接口能调、模型列表里有、但费率面板没这个 tab」。cline 渠道接入时漏登此表，
// 症状持续到手动排查才发现（与 R34「声明了没接线」同族：不报错、不崩溃、纯静默）。
// 本测试直接以 provider.Kind 常量全集为准，新增渠道若不登记就会失败。
//
// 例外：旧 Qoder（QoderWork）已从界面下线（路由保留供存量账号用），故显式豁免。
func TestFeeChannelOrderCoversAllKinds(t *testing.T) {
	all := []provider.Kind{
		provider.WorkBuddy, provider.WorkBuddyAI, provider.TraeWork, provider.TraeCode,
		provider.QoderCN, provider.QoderCOM, provider.QwenWork, provider.GLM,
		provider.MonkeyCode, provider.Raccoon, provider.Loomy,
		provider.Qoder, // 已下线，仅存量路由保留
	}
	inOrder := map[provider.Kind]bool{}
	for _, k := range feeChannelOrder {
		inOrder[k] = true
	}
	for _, k := range all {
		if k == provider.Qoder {
			continue // 旧 Qoder 已下线，不应出现在面板
		}
		if !inOrder[k] {
			t.Errorf("渠道 %s 未登记进 feeChannelOrder ⇒ 费率面板不会出现该渠道 tab", k)
		}
	}
	if inOrder[provider.Qoder] {
		t.Error("旧 Qoder 已从界面下线，不应再登记进 feeChannelOrder")
	}
}

// TestBuildFeesChannelsHandMeasured：本工具**手工实测**的上下文也要能在面板展示
// （has_context=true），但必须同时带 hand_measured 标记让前端如实标注来源。
//
// 手工实测的上下文不得冒充上游官方值。
func TestBuildFeesChannelsHandMeasured(t *testing.T) {
	models := map[provider.Kind][]provider.ModelInfo{
		provider.TraeWork: {
			{ID: "cline-free/step-5-preview", ContextWindow: 1_000_000, HandMeasured: true},
			{ID: "cline-free/unknown-new", ContextWindow: 0}, // 无实测数据
		},
	}
	got := buildFeesChannels(models, nil, []provider.Kind{provider.TraeWork})
	if len(got) != 1 {
		t.Fatalf("want 1 channel, got %d", len(got))
	}
	byID := map[string]feesModelRow{}
	for _, r := range got[0].Models {
		byID[r.Model] = r
	}
	step := byID["cline-free/step-5-preview"]
	if !step.HasContext || step.ContextWindow != 1_000_000 {
		t.Errorf("实测上下文应可展示（has_context=true, ctx=1M）：%+v", step)
	}
	if !step.HandMeasured {
		t.Error("实测值必须带 hand_measured 标记，否则前端无从区分、会把它当上游官方值")
	}
	if newm := byID["cline-free/unknown-new"]; newm.HasContext || newm.HandMeasured {
		t.Errorf("无实测数据的模型不得展示上下文：%+v", newm)
	}
}

func TestBuildFeesChannelsNoPricing(t *testing.T) {
	models := map[provider.Kind][]provider.ModelInfo{
		provider.TraeWork: {{ID: "glm-5.2"}, {ID: "kimi-k2.7"}},
	}
	got := buildFeesChannels(models, nil, []provider.Kind{provider.TraeWork})
	if len(got) != 1 || len(got[0].Models) != 2 {
		t.Fatalf("模型不应因缺费率而消失: %+v", got)
	}
	for _, r := range got[0].Models {
		if r.Priced {
			t.Errorf("%s 应标记未定价", r.Model)
		}
	}
}

// TestBuildFeesChannelsAbsentCreditsIsNotFree CN 的 auto 调度器无 credits 字段：
// 「缺失→0」不得被当作免费（应显示 unknown）。
func TestBuildFeesChannelsAbsentCreditsIsNotFree(t *testing.T) {
	explicitFalse := false
	explicitTrue := true
	models := map[provider.Kind][]provider.ModelInfo{
		provider.WorkBuddy: {{ID: "auto"}, {ID: "hy4-preview"}, {ID: "glm-5.2"}},
	}
	pricing := []provider.ModelPricing{
		{Channel: "workbuddy", Model: "auto", Rate: 0, Explicit: &explicitFalse},                         // 无 credits 字段
		{Channel: "workbuddy", Model: "hy4-preview", Rate: 0, Note: "Free now", Explicit: &explicitTrue}, // 显式 x0.00
		{Channel: "workbuddy", Model: "glm-5.2", Rate: 0.79, Explicit: &explicitTrue},
	}
	rows := buildFeesChannels(models, pricing, []provider.Kind{provider.WorkBuddy})[0].Models
	byID := map[string]feesModelRow{}
	for _, r := range rows {
		byID[r.Model] = r
	}
	if r := byID["auto"]; r.Priced || r.Free {
		t.Errorf("auto 无 credits 字段，应为 unknown（非免费）: %+v", r)
	}
	if r := byID["hy4-preview"]; !r.Priced || !r.Free {
		t.Errorf("显式 x0.00 应标为免费: %+v", r)
	}
	if r := byID["glm-5.2"]; !r.Priced || r.Free {
		t.Errorf("付费模型不应标免费: %+v", r)
	}
}

// TestModelPricingIsExplicit 零值兼容：未设置 Explicit 视为显式（保持旧行为）。
func TestModelPricingIsExplicit(t *testing.T) {
	if !(provider.ModelPricing{Rate: 0}).IsExplicit() {
		t.Error("未设置 Explicit 应视为显式（兼容旧缓存）")
	}
	f := false
	if (provider.ModelPricing{Explicit: &f}).IsExplicit() {
		t.Error("Explicit=false 应报告非显式")
	}
}

// TestBuildFeesChannelsContextFlag 只有上游接口返回的上下文才带 has_context=true。
func TestBuildFeesChannelsContextFlag(t *testing.T) {
	models := map[provider.Kind][]provider.ModelInfo{
		provider.WorkBuddyAI: {
			{ID: "hy3", ContextWindow: 192000, MaxTokens: 64000, ContextFromAPI: true},
			{ID: "deepseek-v4.1-flash", ContextWindow: 1000000, MaxTokens: 128000, ContextFromAPI: false},
		},
	}
	rows := buildFeesChannels(models, nil, []provider.Kind{provider.WorkBuddyAI})[0].Models
	byID := map[string]feesModelRow{}
	for _, r := range rows {
		byID[r.Model] = r
	}
	if r := byID["hy3"]; !r.HasContext || r.ContextWindow != 192000 {
		t.Errorf("接口返回的上下文应标记 has_context: %+v", r)
	}
	if r := byID["deepseek-v4.1-flash"]; r.HasContext {
		t.Errorf("硬编码估算的上下文不应标记 has_context: %+v", r)
	}
}

// 档位与 /v1/models 同源：有档位能力的渠道透出，TraeWork 不透出。
// 注：旧 Qoder 渠道已从面板下线，buildFeesChannels 会跳过它，故此处用 QoderCN 代表
// 「有档位能力的渠道」（三个 Qoder 渠道的档位投影同源）。
func TestBuildFeesChannelsEfforts(t *testing.T) {
	models := map[provider.Kind][]provider.ModelInfo{
		provider.QoderCN: {
			{ID: "glm-5.3", SupportsReasoning: true,
				SupportedEfforts: []string{"low", "high", "max"}, DefaultEffort: "max"},
		},
		provider.TraeWork: {
			{ID: "deepseek-v4-pro", SupportsReasoning: true,
				SupportedEfforts: []string{"low", "high"}},
		},
	}
	channels := buildFeesChannels(models, nil, []provider.Kind{provider.QoderCN, provider.TraeWork})
	byCh := map[string][]feesModelRow{}
	for _, ch := range channels {
		byCh[ch.Channel] = ch.Models
	}
	if r := byCh["qodercn"][0]; len(r.SupportedEfforts) != 3 || r.DefaultEffort != "max" {
		t.Errorf("QoderCN 应透出档位：%+v", r)
	}
	if r := byCh["traework"][0]; len(r.SupportedEfforts) != 0 || r.DefaultEffort != "" {
		t.Errorf("TraeWork 协议无档位字段，不应透出：%+v", r)
	}
}

// TestBuildFeesChannelsCarriesColor 促销标签颜色应透传到前端行。
func TestBuildFeesChannelsCarriesColor(t *testing.T) {
	explicitTrue := true
	models := map[provider.Kind][]provider.ModelInfo{
		provider.WorkBuddy: {{ID: "deepseek-v4.1-flash", ContextFromAPI: true, ContextWindow: 192000}},
	}
	pricing := []provider.ModelPricing{
		{Channel: "workbuddy", Model: "deepseek-v4.1-flash", Rate: 0.03, Note: "独家优惠", Color: "#FF0000", Explicit: &explicitTrue},
	}
	rows := buildFeesChannels(models, pricing, []provider.Kind{provider.WorkBuddy})[0].Models
	if len(rows) != 1 {
		t.Fatalf("want 1 row, got %d", len(rows))
	}
	if rows[0].Note != "独家优惠" || rows[0].Color != "#FF0000" {
		t.Errorf("颜色未正确透传: note=%q color=%q", rows[0].Note, rows[0].Color)
	}
}

// TestCreditRefreshSelfHealsSessionDead 本地 token 已失效（上游 401）时，
// 刷新路径必须自动 refresh + 重试，而不是把积分永久记成 0。
// 背景：NeedsRefresh 只比本地 expiresAt，token 在别处被轮换或上次未落盘时
// 本地仍显示有效 → 不重试就永久卡死（面板恒为 0、明细恒为空）。
func TestCreditRefreshSelfHealsSessionDead(t *testing.T) {
	up := &fakeUpstream{remain: 1828}
	up.sessionDead.Store(true)
	a, p := newTestApp(t, provider.TraeWork, up, "uid-dead")

	// 先确保池里账号带 refresh token（否则不会尝试刷新）
	if au := p.AuthByUID("uid-dead"); au != nil {
		au.RefreshToken = "rt"
	}

	got, err := a.RefreshCredits("uid-dead")
	if err != nil {
		t.Fatalf("RefreshCredits 应自愈，却报错: %v", err)
	}
	if got != 1828 {
		t.Errorf("remain=%d want 1828（刷新后应拿到真实余额）", got)
	}
	if up.refreshCalls.Load() == 0 {
		t.Error("未尝试 refresh，说明 401 未被识别为 session dead")
	}
	if st, _ := p.Status("uid-dead"); st.Credits != 1828 {
		t.Errorf("池内积分=%d want 1828", st.Credits)
	}
}

// TestResourceDetailSelfHealsSessionDead 明细接口同样要能自愈，
// 否则前端 hover 永远拿不到 items（tooltip 不显示）。
func TestResourceDetailSelfHealsSessionDead(t *testing.T) {
	up := &fakeUpstream{remain: 4400}
	up.sessionDead.Store(true)
	a, p := newTestApp(t, provider.TraeWork, up, "uid-tip")
	if au := p.AuthByUID("uid-tip"); au != nil {
		au.RefreshToken = "rt"
	}

	remain, items, _, _, err := a.ResourceDetail("uid-tip")
	if err != nil {
		t.Fatalf("ResourceDetail 应自愈，却报错: %v", err)
	}
	if remain != 4400 || len(items) == 0 {
		t.Errorf("remain=%d items=%d，刷新后应拿到真实明细", remain, len(items))
	}
}

// TestResourceDetailNoRefreshTokenStillErrors 没有 refresh token 时不假装成功，
// 仍返回错误让前端提示——避免静默显示错误的 0。
func TestResourceDetailNoRefreshTokenStillErrors(t *testing.T) {
	up := &fakeUpstream{remain: 100}
	up.sessionDead.Store(true)
	a, p := newTestApp(t, provider.TraeWork, up, "uid-nort")
	if au := p.AuthByUID("uid-nort"); au != nil {
		au.RefreshToken = ""
	}

	if _, _, _, _, err := a.ResourceDetail("uid-nort"); err == nil {
		t.Error("无 refresh token 时应报错，而不是静默返回空")
	}
	if up.refreshCalls.Load() != 0 {
		t.Error("无 refresh token 时不应尝试刷新")
	}
}

// TestResourceDetailWritesBackPoolSnapshot 同源修复的守门：ResourceDetail 成功后
// pool 快照必须更新为同一响应的值。否则卡片顶层停留在上次刷新事件的旧值，
// 面板出现「同屏两个数字对不上」（实测为时差，非上游口径问题）。
func TestResourceDetailWritesBackPoolSnapshot(t *testing.T) {
	up := &fakeUpstream{remain: 1234}
	a, p := newTestApp(t, provider.Loomy, up, "uid-rd")

	// 先置旧快照，模拟「上次刷新事件之后又发生了消耗」。
	p.SetCreditDetail("uid-rd", 9999, 0, 0, time.Time{})

	remain, items, expiring, unusable, err := a.ResourceDetail("uid-rd")
	if err != nil {
		t.Fatalf("ResourceDetail: %v", err)
	}
	if remain != 1234 || len(items) != 1 {
		t.Fatalf("remain=%d items=%d, want 1234/1", remain, len(items))
	}
	if expiring != 0 || unusable != 0 {
		t.Fatalf("expiring=%d unusable=%d, want 0/0", expiring, unusable)
	}
	if st, ok := p.Status("uid-rd"); !ok || st.Credits != 1234 {
		t.Fatalf("pool 快照未回写: ok=%v credits=%d, want 1234", ok, st.Credits)
	}
}
