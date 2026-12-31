// Package app 业务编排层：HTTP 管理 API + 托盘动作 + 登录编排 + 日志。
// 由 daemon 入口（cmd/wild-view）装配，替代旧版 wails 绑定层。
package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"wild-view/internal/auth"
	"wild-view/internal/chatgpt"
	"wild-view/internal/cline"
	"wild-view/internal/comate"
	"wild-view/internal/config"
	"wild-view/internal/custom"
	"wild-view/internal/deepai"
	"wild-view/internal/doubao"
	"wild-view/internal/ledger"
	"wild-view/internal/lingxi"
	"wild-view/internal/login"
	logincodearts "wild-view/internal/login_codearts"
	logindoubao "wild-view/internal/login_doubao"
	logingemini "wild-view/internal/login_gemini"
	"wild-view/internal/login_glm"
	loginlobsterai "wild-view/internal/login_lobsterai"
	loginloomy "wild-view/internal/login_loomy"
	loginminimax "wild-view/internal/login_minimax"
	loginqoder "wild-view/internal/login_qoder"
	loginqodercn "wild-view/internal/login_qodercn"
	loginqodercom "wild-view/internal/login_qodercom"
	loginqwenwork "wild-view/internal/login_qwenwork"
	loginraccoon "wild-view/internal/login_raccoon"
	logintrae "wild-view/internal/login_trae"
	"wild-view/internal/login_wbai"
	loginzcode "wild-view/internal/login_zcode"
	"wild-view/internal/modelscope"
	"wild-view/internal/officeace"
	"wild-view/internal/platform"
	"wild-view/internal/pool"
	"wild-view/internal/provider"
	"wild-view/internal/qoder"
	"wild-view/internal/qodercn"
	"wild-view/internal/qodercom"
	"wild-view/internal/qwenwork"
	"wild-view/internal/raccoon"
	"wild-view/internal/reasoning"
	"wild-view/internal/scheduler"
	statsEngine "wild-view/internal/stats"
	"wild-view/internal/systray"
	"wild-view/internal/teleagent"
)

// Version 版本号。
// Version 面板与产物里展示的版本号。
//
// ⚠️ 这是**唯一**来源：发版时先把这里改掉再打 tag，否则面板顶栏、macOS 的
// CFBundleShortVersionString 与 dmg 文件名都会停在旧版本（历史上就出现过
// tag 是 v2.10.0、面板却显示 0.1.0 的情况）。
const Version = "2.13.7"

const (
	loginTimeout   = 5 * time.Minute
	loginPollEvery = 2 * time.Second
)

// Runtime 一个渠道的运行时资源。
type Runtime struct {
	Kind      provider.Kind
	Pool      *pool.Pool
	Upstream  provider.Upstream
	Scheduler *scheduler.Scheduler

	// StaticModels 渠道静态模型兜底（上游目录不可用时仍可展示已知模型）。
	StaticModels []provider.ModelInfo

	// Custom 标记该运行时来自「面板自定义渠道」配置（保存时整体重建，见 UpdateCustomRuntimes）。
	Custom bool

	// Alias 标记该渠道与另一渠道共用同一账号池（如 TraeCode 复用 TraeWork 的 trPool）。
	// 有别于上游/路由独立性，账号聚合类操作（状态列表、账号计数、批量签到/刷新、
	// uid → 账号反查）必须跳过别名渠道，否则同一账号会被计入两次（见 issue #36）。
	// 别名渠道仍保留独立的模型/费率抓取（各自 upstream 的 function 不同）。
	Alias bool
}

// Options 构建 App 的依赖。
type Options struct {
	ConfigPath string
	Config     *config.Config
	Runtimes   map[provider.Kind]*Runtime
	// Ledger 流水记账器（main 装配时创建，与 scheduler 共用同一实例）；nil 时 App 自建。
	Ledger *ledger.Ledger
}

// App 应用编排。
type App struct {
	cfgPath string
	cfg     *config.Config
	// runtimes 渠道运行时表。启动时装配完成，此后仅在「面板保存自定义渠道」时
	// 经 UpdateCustomRuntimes 增删（R66）——这是唯一一处 post-init 写。
	// 读写一律经 runtimesMu 保护：后台统计喂入器（30s ticker）与 /api/state 轮询
	// 都会遍历此表，若不加锁，与保存操作重叠时即 Go 的
	// `fatal error: concurrent map read and map write`（不可 recover，daemon 直接死）。
	runtimes   map[provider.Kind]*Runtime
	runtimesMu sync.RWMutex
	stats      *statsEngine.Stats // 运行统计引擎（data/stats.json）；nil = 未启用
	statsStop  chan struct{}
	httpRoot   http.Handler // 对外暴露的根 handler，可能为外层兼容层 mux（见 SetRootHandler）

	mu         sync.Mutex // 保护 httpSrv / cfg 修改
	httpSrv    *http.Server
	listenAddr string // 当前监听地址；同地址重复 serve 直接复用，避免自撞端口

	muLogin     sync.Mutex
	loginBusy   bool
	loginCtx    context.Context
	loginCancel context.CancelFunc
	loginClient *http.Client
	// loginLabel 用户在登录弹窗里填的「账号标识」（可选，2026-10-17 新增）。
	// 上游不提供稳定身份字段的渠道（当前是 CodeArts）靠它区分「同一账号重新登录」与
	// 「新增第二个账号」——否则方案 B 的复用逻辑会把第二个账号覆盖到第一条上（用户实测报告）。
	loginLabel string
	// loginBackendOpened 本次登录的授权页是否已由本工具（无痕窗口）拉起。
	// 前端据此**不再** window.open —— 否则会在日常浏览器里再开一个带登录态的标签页，
	// 无痕的努力就白费了（授权页照样会复用已登录的华为云账号）。
	loginBackendOpened bool
	// loginOpenMode 本次登录的授权页由谁打开："" = 前端 window.open（绝大多数渠道）、
	// "incognito" = 无痕窗口、"self" = 渠道自带浏览器、"system" = 无痕启动失败后的退回。
	// 前端据此选文案；非空串时**不再** window.open。
	loginOpenMode string
	// loginStartedAt 本次登录流程的发起时刻，用于「已有登录进行中」的提示里说明已等多久。
	loginStartedAt time.Time
	loginStateFP   string
	loginKind      provider.Kind
	// loginErr 上一次登录流程的终态错误（成功/取消/超时为空串）。
	// 面板的登录轮询只看 login_busy 就宣告「登录完成」，于是失败也会显示成功——
	// 必须把真实结果带出去（否则用户只看到「登录完成」但账号没加进来）。
	loginErr  string
	pricingFP string

	// 智谱清言自动登录会话（独立于通用 OAuth 登录流程：
	// 它不轮询 state 文件，而是经 CDP 从浏览器 Cookie 捕获凭据）。
	muGLMLogin sync.Mutex
	glmLogin   *loginglm.AutoSession

	// customSyncer 自定义渠道配置保存后的热更新回调（由 main 注入：重建运行时）。
	customSyncer func([]custom.ChannelConfig)

	// 豆包扫码登录会话（纯 HTTP 申请二维码，手机确认后服务端自己收 Cookie）。
	muDoubaoLogin sync.Mutex
	doubaoLogin   *logindoubao.QRSession

	muOALogin sync.Mutex
	oaLogin   *officeace.LoginSession

	// auth 管理面板会话（cookie）；详见 session.go
	auth *authState

	logFile *os.File

	refreshMu  sync.Mutex // 防并发刷新积分
	refreshing bool

	// ledger 用量/积分双流水（data/ledger/）；锦上添花统计，nil = 未启用
	ledger     *ledger.Ledger
	ledgerStop chan struct{}
	// bgRefresh 跟踪后台刷新循环（额度/目录）。Close 先等它们退出再关 ledger，
	// 否则循环可能正在写流水而 Close 已把句柄关掉——Windows 上表现为临时目录
	// 删不掉（测试）与日志半截（生产）。
	bgRefresh sync.WaitGroup

	// catalog 模型目录与倍率的账号作用域缓存（见 catalog.go）。
	catalog *catalog

	pricingMu      sync.Mutex
	pricingCache   []provider.ModelPricing // 旧版渠道级缓存，仅用于兼容读取
	pricingFetched time.Time
	pricingErr     string // 最近一次拉取错误
	pricingBusy    bool   // 是否有刷新任务在跑（含排队后的续跑）

	// 刷新任务号：让前端能确认「自己这次点击」真的跑完，而不是读到旧缓存就当新数据。
	pricingSeq  uint64 // 最近分配的任务号
	pricingDone uint64 // 最近完成的任务号
	// 排队槽位只留一个：自动刷新进行中时，手动强制刷新不再被单飞锁静默丢弃，
	// 而是合并成紧随其后的一轮（多次点击无需各跑一遍）。
	pricingPending      uint64
	pricingPendingForce bool

	// refreshFn 执行一轮抓取；测试注入用，生产为 catalogRefreshOnce。
	refreshFn func(force bool)
}

// New 构建 App 并接管全局日志（写文件 + 环形缓冲）。
func New(opts Options) (*App, error) {
	a := &App{
		cfgPath:  opts.ConfigPath,
		cfg:      opts.Config,
		runtimes: opts.Runtimes,
		auth:     newAuthState(),
	}
	a.loginStateFP = filepath.Join(filepath.Dir(opts.Config.StateFile), "login-state.json")
	a.pricingFP = filepath.Join(filepath.Dir(opts.Config.StateFile), "pricing-cache.json")
	a.catalog = newCatalog(filepath.Join(filepath.Dir(opts.Config.StateFile), "catalog-cache.json"))

	// 用量/积分双流水（data/ledger/）：优先复用 main 装配的实例
	if opts.Ledger != nil {
		a.ledger = opts.Ledger
	} else if lg, err := ledger.New(filepath.Join(filepath.Dir(opts.Config.StateFile), "ledger")); err == nil {
		a.ledger = lg
	} else {
		log.Printf("ledger init failed（统计功能不可用）: %v", err)
	}
	if a.ledger != nil {
		a.ledgerStop = make(chan struct{})
		go a.ledger.AutoFlush(a.ledgerStop)
	}

	// 运行统计引擎（data/stats.json）：初始化失败不致命——端点回 disabled、插桩/喂入全判 nil
	if st, err := statsEngine.New(filepath.Dir(opts.Config.StateFile), log.Printf); err == nil {
		a.stats = st
		a.statsStop = make(chan struct{})
		go st.RunFlusher(a.statsStop)
	} else {
		log.Printf("stats init failed（运行统计不可用）: %v", err)
	}

	// 日志文件 data/app.log
	logFP := filepath.Join(filepath.Dir(opts.Config.StateFile), "app.log")
	if err := os.MkdirAll(filepath.Dir(logFP), 0o755); err == nil {
		f, err := os.OpenFile(logFP, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			a.logFile = f
		}
	}
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.SetOutput(&logWriter{app: a})
	a.loadPricingCache()
	a.healRaccoonProtocol()
	// Loomy 凭据历史估算 expiresAt 归一化（无 refresh 端点时短期值只会触发必失败刷新）。
	a.healLoomyExpiry()
	return a, nil
}

// Stats 返回运行统计引擎（nil = 未启用）。
func (a *App) Stats() *statsEngine.Stats { return a.stats }

// stateDir 数据目录（loginStateFP / pricingFP 都在这里）。
func (a *App) stateDir() string { return filepath.Dir(a.cfg.StateFile) }

// healRaccoonProtocol 启动自愈：小浣熊授权登录会在 data/ 留一份注册表备份，
// 正常结束时会自行删除。若启动时它还在，说明上次登录中途退出/崩溃/被强杀，
// 此时立刻把 office-raccoon 注册表恢复原状，避免协议长期指向本程序。
func (a *App) healRaccoonProtocol() {
	dir := a.stateDir()
	if !raccoon.HasPendingHijack(dir) {
		return
	}
	restored, err := raccoon.RestoreProtocol(raccoon.BackupPath(dir))
	switch {
	case err != nil:
		log.Printf("启动自愈：小浣熊协议注册表恢复失败：%v（可手动检查 HKCU\\%s）", err, raccoon.ProtocolKeyPath)
	case restored:
		log.Printf("启动自愈：检测到上次登录残留的协议注册改写，已恢复 %s 注册表", raccoon.ProtocolScheme)
	default:
		log.Printf("启动自愈：残留备份存在但注册表已被官方客户端重写，仅清理备份文件")
	}
	_ = raccoon.ClearCallback(dir)
}

// Close 关闭日志文件。
func (a *App) Close() {
	// 先等后台刷新循环退出（有上限，避免上游卡住拖住退出），再关 ledger。
	waited := make(chan struct{})
	go func() {
		a.bgRefresh.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		log.Printf("close: 后台刷新未在 3s 内退出，继续关闭")
	}
	// 停 ledger 自动落盘并冲刷句柄（丢最后几秒流水可接受，但不能一直丢）
	if a.ledgerStop != nil {
		select {
		case <-a.ledgerStop:
		default:
			close(a.ledgerStop)
		}
	}
	if a.ledger != nil {
		a.ledger.Close()
	}
	if a.logFile != nil {
		_ = a.logFile.Close()
		a.logFile = nil
	}
}

// Ledger 返回流水记账器（未启用时 nil；供 main 装配传给 server handler）。
func (a *App) Ledger() *ledger.Ledger { return a.ledger }

func (a *App) runtime(kind provider.Kind) *Runtime {
	a.runtimesMu.RLock()
	defer a.runtimesMu.RUnlock()
	if a.runtimes == nil {
		return nil
	}
	return a.runtimes[kind]
}

// runtimesSnapshot 返回运行时表的浅拷贝（调用方据此遍历，期间不受热更新影响）。
// 热更新只增删 map 键、不修改 Runtime 本体，故拷贝元素指针安全。
func (a *App) runtimesSnapshot() []*Runtime {
	a.runtimesMu.RLock()
	defer a.runtimesMu.RUnlock()
	out := make([]*Runtime, 0, len(a.runtimes))
	for _, rt := range a.runtimes {
		out = append(out, rt)
	}
	return out
}

func (a *App) firstRuntime() *Runtime {
	// 顺序即展示优先级：新渠道追加在末尾。
	for _, k := range []provider.Kind{provider.WorkBuddy, provider.WorkBuddyAI, provider.TraeWork, provider.Qoder, provider.QoderCN, provider.QoderCOM, provider.QwenWork, provider.GLM, provider.Raccoon, provider.Loomy, provider.MonkeyCode, provider.Minimax, provider.LobsterAI, provider.ZCode, provider.Gemini, provider.CodeArts, provider.ModelScope, provider.ModelScopeAI} {
		if rt := a.runtime(k); rt != nil {
			return rt
		}
	}
	return nil
}

// uniqueRuntimes 返回「账号维度」去重后的运行时列表（按渠道固定序，见 channelRank）。
//
// TraeWork 与 TraeCode 共用同一个账号池（同一上游账号体系，见 cmd/wild-view 装配，
// 目的是避免 refresh_token 轮换冲突）。因此凡是按账号统计/展示的地方都必须按池去重，
// 否则同一账号会被列两次（面板上出现两个 traework，账号总数虚高，刷新全部时同账号被刷两遍）。
//
// 注意：模型/费率等「渠道维度」的遍历不走此函数——TraeCode 有独立 Upstream
// （function=solo_agent）与独立模型集，需各自拉取。
func (a *App) uniqueRuntimes() []*Runtime {
	snap := a.runtimesSnapshot()
	out := make([]*Runtime, 0, len(snap))
	for _, rt := range snap {
		if rt == nil || rt.Pool == nil || rt.Alias {
			continue
		}
		out = append(out, rt)
	}
	// 必须**先排序、后去重**：TraeWork 与 TraeCode 共用同一个池，谁先被遍历到
	// 谁就代表该池。若在排序前按 map 遍历顺序去重，归属渠道会随 Go 的随机
	// map 顺序漂移（面板上同一个池时而叫 TraeWork、时而叫 TraeCode），
	// 且 TestUniqueRuntimesDedupesSharedPool 会随机失败。
	sort.SliceStable(out, func(i, j int) bool { return channelRank(out[i].Kind) < channelRank(out[j].Kind) })
	seen := map[*pool.Pool]bool{}
	deduped := out[:0]
	for _, rt := range out {
		if seen[rt.Pool] {
			continue
		}
		seen[rt.Pool] = true
		deduped = append(deduped, rt)
	}
	return deduped
}

func (a *App) totalAccounts() int {
	n := 0
	for _, rt := range a.uniqueRuntimes() {
		n += len(rt.Pool.List())
	}
	return n
}

func (a *App) allStatuses() []pool.Status {
	out := []pool.Status{}
	for _, rt := range a.uniqueRuntimes() {
		out = append(out, rt.Pool.List()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out
}

// channelOrder 渠道固定展示顺序（面板账号卡片/费率表/设置代理列表统一用此序）。
// 旧 Qoder 已下线不列；未出现在表中的渠道排最后（按字母序）。
var channelOrder = map[provider.Kind]int{
	provider.WorkBuddy: 0, provider.WorkBuddyAI: 1,
	provider.QoderCN: 2, provider.QoderCOM: 3, provider.TraeWork: 4, provider.QwenWork: 5,
	provider.GLM:          6,
	provider.OfficeAce:    7,
	provider.Minimax:      9,
	provider.LobsterAI:    10,
	provider.ZCode:        11,
	provider.Gemini:       12,
	provider.CodeArts:     13,
	provider.ModelScope:   14,
	provider.ModelScopeAI: 15,
	provider.Cline:        16,
	provider.Doubao:       17,
	provider.Comate:       18,
	provider.Lingxi:       19,
	provider.TeleAgent:    20,
	provider.DeepAI:       21,
	provider.ChatGPT:      22,
}

// feeChannelOrder 「模型列表和费率」面板的渠道分组顺序。
// 与 channelOrder 分开维护：本表只列查看器当前接入的渠道，
// 且含 TraeCode（与 TraeWork 共账号但模型集不同，需独立成组）。
var feeChannelOrder = []provider.Kind{
	provider.WorkBuddy, provider.WorkBuddyAI, provider.QoderCN,
	provider.QoderCOM, provider.TraeWork, provider.TraeCode, provider.QwenWork, provider.GLM,
	provider.MonkeyCode,
	provider.Raccoon,
	provider.Loomy,
	provider.Minimax,
	provider.LobsterAI,
	provider.ZCode,
	provider.Gemini,
	provider.CodeArts,
	provider.OfficeAce,
	provider.ModelScope,
	provider.ModelScopeAI,
}

// channelRank 渠道排序键：未知渠道排最后。
func channelRank(k provider.Kind) int {
	if r, ok := channelOrder[k]; ok {
		return r
	}
	return 100
}

// sortChannelsByOrder 按 channelOrder 固定顺序稳定排序渠道条目（泛型，复用于各展示处）。
func sortChannelsByOrder[T any](items []T, kindOf func(T) provider.Kind) {
	sort.SliceStable(items, func(i, j int) bool { return channelRank(kindOf(items[i])) < channelRank(kindOf(items[j])) })
}

// creditsNAKind 判定该渠道的「积分」概念是否不适用（面板显示「不适用」而不是 0）。
//
// 两种成因不同，但 UI 处理一致：
//   - oczen / kilo：已移除渠道，历史数据里没有账号/余额概念；
//   - cline：上游**确无余额端点**（/credits /usage /billing /quota /me 等 12 个候选实测全 404），
//     属于「查不到」。把这种情况显示成 0 会被误读成「额度已用光」，故同样走 NA。
//   - 自定义渠道（R66）：无积分与额度接口，同样走 NA。
//
// 注意：**ZCode 不走这里**（尽管它的额度也不是积分）——它有真实的 token 桶要展示，
// 走 creditsUnit="token" 的「Token 计数」面板，而不是「不适用」（见 creditsUnit）。
func (a *App) creditsNAKind(group string) bool {
	if a.isCustomChannel(group) {
		return true // 自定义渠道没有余额接口
	}
	return group == "kilo" || group == "oczen" || group == "cline" || group == "chatgpt" // 已移除渠道 / 上游确无余额端点
}

// creditsUnit 该渠道「额度」的计量单位：空串 = 积分（credits，默认），`"token"` = Token 计数。
//
// 为什么做成渠道级：面板的**卡片与汇总条**按渠道渲染，它们只知道渠道名，需要先知道
// 「这个渠道的数字是什么单位」才能选对文案与合计口径（token 绝不并入积分合计）；
// 条目级的单位见 provider.ResourceItem.Unit（弹层逐条显示用）。
//
// ⚠️ 这是**单一来源**：前端不维护渠道名单，全靠本函数下发的 credits_unit 字段 ——
// 以后新增以 token 计量的渠道，只在这里加一行即可（用户 2026-10-17 的明确要求）。
func (a *App) creditsUnit(group string) string {
	if group == provider.ZCode.String() {
		return "token"
	}
	return "" // 积分（credits）
}

func noExplicitCheckin(k provider.Kind) bool {
	// GLM 的每日签到必须先发一轮最小对话（keepaliveChat），属于查看器明确移除的
	// 聊天保活，故不提供手动/批量入口。
	// Qoder 的 DailyCheckin 直接返回「暂无签到活动」（internal/qoder/client.go），
	// 与面板 NO_EXPLICIT_CHECKIN 必须同口径 —— 否则按钮亮着但点了必失败。
	return k == provider.WorkBuddyAI || k == provider.GLM || k == provider.QwenWork ||
		k == provider.ZCode || k == provider.Gemini || k == provider.Qoder || k == provider.Comate ||
		k == provider.DeepAI || k == provider.ChatGPT
}

func (a *App) noExplicitCheckinKind(k provider.Kind) bool {
	return noExplicitCheckin(k) || a.isCustomChannel(k.String())
}

func (a *App) findRuntimeAuth(uid string) (*Runtime, *auth.Auth) {
	for _, rt := range a.runtimesSnapshot() {
		// 跳过别名渠道：map 遍历无序，若命中 TraeCode 会拿到错误 upstream（function=solo_agent），
		// 且 accountGroup 会误报 traecode；账号级操作一律归主渠道（TraeWork）。
		if rt == nil || rt.Pool == nil || rt.Alias {
			continue
		}
		if au := rt.Pool.AuthByUID(uid); au != nil {
			return rt, au
		}
	}
	return nil, nil
}

func (a *App) checkinTimes() []string {
	if rt := a.firstRuntime(); rt != nil && rt.Scheduler != nil {
		return rt.Scheduler.CheckinTimes()
	}
	return nil
}

func (a *App) keepaliveHours() []int {
	if rt := a.firstRuntime(); rt != nil && rt.Scheduler != nil {
		return rt.Scheduler.KeepaliveHours()
	}
	return nil
}

func (a *App) nextFire() time.Time {
	if rt := a.firstRuntime(); rt != nil && rt.Scheduler != nil {
		return rt.Scheduler.NextFire()
	}
	return time.Time{}
}

// SetHandler 注入对外服务的根 handler（查看器只有静态面板 + 管理 API）。
func (a *App) SetHandler(h http.Handler) {
	a.httpRoot = h
}

// PanelAuthEnabled 管理面板是否启用密码鉴权（供启动提示使用）。
func (a *App) PanelAuthEnabled() bool { return a.panelAuthEnabled() }

// AdminPassIsWeak 管理员密码是否过弱（< 8 位）：仅用于启动告警，不阻断。
func (a *App) AdminPassIsWeak() bool {
	p := a.adminPass()
	return p != "" && len(p) < 8
}

// SetRootHandler 注入对外服务的根 handler（通常是「兼容层 mux + 内层 handler」的组合）。
// httpRoot 为 nil 时回退到内层 handler。
func (a *App) SetRootHandler(h http.Handler) { a.httpRoot = h }

// ---------------------------------------------------------------------------
// HTTP 服务
// ---------------------------------------------------------------------------

// serveHandler 返回实际对外服务的 handler（优先外层组合，其次内层）。
func (a *App) serveHandler() http.Handler {
	// 最外层统一加 Host 校验（未启用管理密码时只接受环回 Host，防 DNS rebinding 读写面板）；
	// 挂在最外层而非只挂 /api/：面板静态页面与 /v1/* 同样不该被跨站域名访问。
	if a.httpRoot != nil {
		return a.hostGuard(a.httpRoot)
	}
	// 未注入根 handler（单测/嵌入式使用）：只暴露管理 API，绝不回落为转发入口。
	fallback := http.NewServeMux()
	a.HandleAPI(fallback)
	return a.hostGuard(fallback)
}

// StartServer 按当前配置启动 HTTP 服务。
func (a *App) StartServer() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.serveLocked(a.cfg.Listen.Addr())
}

// serveLocked 在 newAddr 上启动新服务并切换；调用方需持有 a.mu。
func (a *App) serveLocked(addr string) error {
	// 地址未变时直接复用现有 listener：否则「先 Listen 再 Shutdown 旧」在同端口上
	// 会撞自身（Only one usage of each socket address），导致面板保存映射/密钥时报 400。
	// 注意必须用等价比较而非字符串比较：host 为空（旧版配置 ":7863"、或
	// WILDVIEW_LISTEN=":7777"）与面板回显后回传的 "0.0.0.0:7863" 是同一个监听地址，
	// 字符串不等会让「不改端口只保存」也走重绑分支，Windows 上就报「端口已被占用」。
	if a.httpSrv != nil && config.SameAddr(a.listenAddr, addr) {
		return nil
	}
	// 先停旧服务再绑新地址：避免同端口切换时新旧 listener 短暂重叠报「端口被占用」。
	if old := a.httpSrv; old != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = old.Shutdown(shutdownCtx)
		cancel()
		a.httpSrv = nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           a.serveHandler(),
		ReadHeaderTimeout: 30 * time.Second,
	}
	a.httpSrv = srv
	a.listenAddr = addr
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("http serve %s: %v", addr, err)
		}
	}()
	return nil
}

// Stop 停止 HTTP 服务（退出时调用）。
func (a *App) Stop() {
	a.mu.Lock()
	srv := a.httpSrv
	a.httpSrv = nil
	a.listenAddr = ""
	a.mu.Unlock()
	if srv != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}
	a.Close()
}

// Quit 退出整个程序（Web UI“退出”按钮调用）。
func (a *App) Quit() {
	// 先摘托盘图标：回收发生在托盘消息循环里，放在停机之后会被 Close 关掉日志、
	// 也可能被 os.Exit 抢在前面，Windows 任务栏就会留下幽灵图标。
	systray.Quit(3 * time.Second)
	a.Stop()
	os.Exit(0)
}

// ---------------------------------------------------------------------------
// 渠道登录能力：单一来源表
// ---------------------------------------------------------------------------
//
// 为什么需要这张表（2026-10-18 深档排障，H3/H9 的根因）：
// 改造前「渠道 → 登录能力」被复制成了 5-7 份手工维护的表，全在同一条登录链路上：
//
//	A 表 app.go:634   准入判定（混了 5 种语义：真编排 / 导入型拒绝 / 匿名拒绝 /
//	                  只给链接不轮询 / 两步流程指路）
//	B 表 app.go:683   loginClient 工厂
//	C 表 app.go:719   Start() 调用
//	CancelLogin     6 个 `if kind == provider.X`（各自 Shutdown）
//	pollLogin       13 个 `if kind == provider.X`（各自 Poll + 收尾）+ defer 里 5 个 Shutdown
//
// 同一渠道要在这 5-7 处各登记一次，全靠注释约定「必须与前端对齐」。事故已发生 3 次：
// officeace 只加前端没加后端（死按钮）、7 渠道只加后端没加前端（无 ⟳ 入口）、
// Loomy 的 Shutdown 被误插进 Raccoon 的 if 块（取消 Loomy 时不关引导页）。
// 前两次的「修复」都是再手工对齐一遍 —— 这就是架构问题，不是细心问题。
//
// 本表把「一个渠道的登录能力」收成一条记录。新增渠道 = 加一行；
// 少写一项 = 该字段为 nil，行为由 loginFlows 的调用点统一兜底，不会静默失效。
type loginFlow struct {
	// Start 发起登录并**立即**返回可展示的授权页地址。
	// nil 表示本渠道不通过本表发起（见 noFlowReason）。
	Start func(c *http.Client, statePath string) (string, error)

	// Poll 单次查询授权结果，unfinished 表示「还没完成」（各包用自己的 ErrPending）。
	// done 负责把结果落成账号（即原来的 complete*Login）。
	// nil 表示本渠道不需要轮询（如 GLM 只给链接）。
	Poll func(c *http.Client, statePath string) (done func(*App) error, unfinished bool, err error)

	// Shutdown 释放登录期间占用的本机资源（浏览器 / 回调监听端口）。幂等，可为 nil。
	Shutdown func()

	// clientFactory 创建本渠道的 HTTP 客户端；nil 表示用 login.NewClient()。
	// 改造前这是一整张 switch（B 表），实际上除默认 client 外并无差异。
	clientFactory func() *http.Client

	// openIncognito 表示授权页必须由本工具用**无痕窗口**拉起，而不是交给前端的
	// window.open()。适用面：授权页会复用日常浏览器里已登录会话的渠道——
	// 否则「想添加第二个账号，却总被授权成已登录的那个」（2026-10-17 用户实测）。
	openIncognito bool

	// opensBrowser 表示本渠道的 Start 自己会拉起浏览器（小浣熊的独立 profile + CDP 捕获）。
	// 置 true 时后端**不能**再用系统默认浏览器 OpenURL，否则会多开一个日常标签页，
	// 而那个标签页没有调试端口、捕获不到凭据。
	opensBrowser bool

	// pollTimeout 轮询登录结果的超时上限；零值 = 用通用 loginTimeout。
	//
	// 为什么需要：部分渠道的本机回调存活时间比通用 5m 长——CodeArts 是 flowTTL（10m）。
	// 以较短者为上限会在用户还在授权页时先放弃并关掉回调口，浏览器随后跳回
	// 127.0.0.1:<port> 只会得到「连接被拒」（2026-10-18 真机实测）。
	//
	// 该特例原先写在 pollLogin 里当成一个 `if a.loginKind == provider.CodeArts`，
	// 属表外第二来源；现收进本表，保持「一个渠道一条记录」的约束。
	pollTimeout func() time.Duration

	// OnlyForRegion 非空时仅在该 region 生效（目前无人使用，留给地区差异渠道）。
	OnlyForRegion string

	// noFlowReason 非空表示本渠道**不通过本表发起登录**，字符串即给用户的说明。
	// 用于统一表达改造前 A 表的四种「拒绝/特例」语义：
	//   - 导入型渠道（凭据来自本机客户端）
	//   - 匿名/免密渠道（无账号可登）
	//   - 两步流程渠道（走专属入口）
	noFlowReason string

	// DisplayURL 非空表示「只把用户引到某个页面，不发起轮询」。
	// 这是 GLM 的形态：凭据由用户从浏览器 Cookie 取出后粘贴（SubmitGLMToken）。
	// 与 Start 的区别是**不置 loginBusy、不起 pollLogin** —— 改造前它靠「返回非空 URL」
	// 伪装成正常登录，前端据此启动了轮询，而轮询见 loginBusy=false 便提示
	// 「登录完成，正在同步账号…」，实际什么都没发生（H9 假成功）。
	DisplayURL string
}

// loginFlows 渠道登录能力的唯一来源。
//
// 约定：每条记录要么有 Start（真发起登录），要么有 DisplayURL（只引导不轮询），
// 要么有 noFlowReason（明确拒绝并说明原因）。三者至少有一，由 init 校验。
var loginFlows = map[provider.Kind]*loginFlow{}

// newClient 各渠道创建 HTTP 客户端的方式。改造前是一整张 switch，
// 实际上只有 Raccoon 不用 client、其它都是 NewClient()，故用 nil 表示「用默认 client」。
func newLoginClient(k provider.Kind) *http.Client {
	f, ok := loginFlows[k]
	if !ok || f.clientFactory == nil {
		return login.NewClient()
	}
	return f.clientFactory()
}

func init() {
	// —— 走标准 HTTP 授权流（Start + Poll），签名与 login_* 包一一对应 ——
	loginFlows[provider.WorkBuddy] = &loginFlow{
		Start: func(c *http.Client, sp string) (string, error) {
			ep := login.EndpointsForRegion(regionForLogin)
			url, err := login.Start(c, sp, ep)
			if err != nil {
				return "", err
			}
			if resolved, rerr := login.ResolveAuthURL(c, url, ep); rerr == nil && resolved != "" {
				url = resolved
			}
			return url, nil
		},
		Poll: func(c *http.Client, sp string) (func(*App) error, bool, error) {
			r, err := login.Poll(c, sp, login.EndpointsForRegion(regionForLogin))
			if err != nil {
				if errors.Is(err, login.ErrPending) {
					return nil, true, nil
				}
				return nil, false, err
			}
			return func(a *App) error { a.completeLogin(r); return nil }, false, nil
		},
	}
	loginFlows[provider.TraeWork] = &loginFlow{
		Start: logintrae.Start,
		Poll:  wrapPoll(logintrae.Poll, logintrae.ErrPending, func(a *App, r logintrae.Result) error { a.completeTraeLogin(r); return nil }),
	}
	loginFlows[provider.Qoder] = &loginFlow{
		Start: loginqoder.Start,
		Poll:  wrapPoll(loginqoder.Poll, loginqoder.ErrPending, func(a *App, r loginqoder.Result) error { a.completeQoderLogin(r); return nil }),
	}
	loginFlows[provider.QoderCN] = &loginFlow{
		Start: loginqodercn.Start,
		Poll:  wrapPoll(loginqodercn.Poll, loginqodercn.ErrPending, func(a *App, r loginqodercn.Result) error { a.completeQoderCNLogin(r); return nil }),
	}
	loginFlows[provider.QoderCOM] = &loginFlow{
		Start: loginqodercom.Start,
		Poll:  wrapPoll(loginqodercom.Poll, loginqodercom.ErrPending, func(a *App, r loginqodercom.Result) error { a.completeQoderCOMLogin(r); return nil }),
	}
	loginFlows[provider.WorkBuddyAI] = &loginFlow{
		Start: loginwbai.Start,
		Poll:  wrapPoll(loginwbai.Poll, loginwbai.ErrPending, func(a *App, r loginwbai.Result) error { a.completeWbaiLogin(r); return nil }),
	}
	loginFlows[provider.QwenWork] = &loginFlow{
		Start:    loginqwenwork.Start,
		Poll:     wrapPoll(loginqwenwork.Poll, loginqwenwork.ErrPending, func(a *App, r loginqwenwork.Result) error { a.completeQwenWorkLogin(r); return nil }),
		Shutdown: loginqwenwork.Shutdown,
	}
	loginFlows[provider.Minimax] = &loginFlow{
		Start: loginminimax.Start,
		Poll:  wrapPoll(loginminimax.Poll, loginminimax.ErrPending, func(a *App, r loginminimax.Result) error { a.completeMinimaxLogin(r); return nil }),
	}
	loginFlows[provider.LobsterAI] = &loginFlow{
		// LobsterAI 回调端口可固定（config.login.lobsterai_callback_port）：portal 只认
		// http://127.0.0.1:<port>/auth/callback，固定端口才能让「浏览器所在机器」预先
		// 建一条端口转发（ssh -L），从而在局域网/远程访问面板时也自动完成回调（R97）。
		// 由 StartLoginFor 在发起前写入（与 regionForLogin 同款模式，避免改表函数签名）。
		Start: func(c *http.Client, sp string) (string, error) {
			return loginlobsterai.StartWithPort(c, sp, lobsterAICallbackPort)
		},
		Poll:     wrapPoll(loginlobsterai.Poll, loginlobsterai.ErrPending, func(a *App, r loginlobsterai.Result) error { a.completeLobsterAILogin(r); return nil }),
		Shutdown: loginlobsterai.Shutdown,
		// R97：本机回调口存活 flowTTL（10m）也比通用 loginTimeout（5m）长，同款问题
		// （用户还在授权页就先放弃并关掉回调口），超时上限同样收进表。
		pollTimeout: loginlobsterai.FlowTTL,
	}
	loginFlows[provider.ZCode] = &loginFlow{
		Start: loginzcode.Start,
		Poll:  wrapPoll(loginzcode.Poll, loginzcode.ErrPending, func(a *App, r loginzcode.Result) error { a.completeZCodeLogin(r); return nil }),
	}
	loginFlows[provider.Gemini] = &loginFlow{
		Start:    logingemini.Start,
		Poll:     wrapPoll(logingemini.Poll, logingemini.ErrPending, func(a *App, r logingemini.Result) error { a.completeGeminiLogin(r); return nil }),
		Shutdown: logingemini.Shutdown,
	}
	loginFlows[provider.CodeArts] = &loginFlow{
		Start:    logincodearts.Start,
		Poll:     wrapPoll(logincodearts.Poll, logincodearts.ErrPending, func(a *App, r logincodearts.Result) error { a.completeCodeArtsLogin(r); return nil }),
		Shutdown: logincodearts.Shutdown,
		// 授权页会复用日常浏览器里已登录的华为云会话 ⇒ 必须用无痕窗口拉起，
		// 否则「想添加第二个账号却总被授权成已登录的那个」。
		openIncognito: true,
		// 本机回调存活 10m（flowTTL）比通用 loginTimeout（5m）长；超时上限对齐该包，
		// 否则用户还在授权页时就被放弃、回调口已关，浏览器跳回只会「连接被拒」。
		pollTimeout: logincodearts.FlowTTL,
	}
	// Loomy：本机引导页 + 短信验证码，持有 127.0.0.1 监听端口。
	loginFlows[provider.Loomy] = &loginFlow{
		Start:    loginloomy.Start,
		Poll:     wrapPoll(loginloomy.Poll, loginloomy.ErrPending, func(a *App, r loginloomy.Result) error { a.completeLoomyLogin(r); return nil }),
		Shutdown: loginloomy.Shutdown,
	}
	// Raccoon：网页版 CDP 捕获，签名与其它包同构（两个参数用不上）。
	// clientFactory 为 nil 表示用默认 client（它根本不发 HTTP 轮询）。
	loginFlows[provider.Raccoon] = &loginFlow{
		Start:        loginraccoon.Start,
		Poll:         wrapPoll(loginraccoon.Poll, loginraccoon.ErrPending, func(a *App, r loginraccoon.Result) error { a.completeRaccoonLogin(r); return nil }),
		Shutdown:     loginraccoon.Shutdown,
		opensBrowser: true,
	}

	// —— 不通过本表发起的渠道（改造前 A 表的四种语义，现统一为说明文字）——
	loginFlows[provider.MonkeyCode] = &loginFlow{
		noFlowReason: "MonkeyCode 渠道无需登录：请在面板点「从本机客户端导入」（复用本机已登录的官方客户端凭据）",
	}
	// GLM：无编程式登录，只把用户引到页面，凭据由粘贴 Cookie 获得（见 DisplayURL 注释）。
	loginFlows[provider.GLM] = &loginFlow{
		DisplayURL: loginglm.LoginURL,
	}
	loginFlows[provider.OfficeAce] = &loginFlow{
		noFlowReason: "OfficeAce 登录是两步流程（华为云授权码 + 云端轮询捕获），请用面板的「浏览器登录」入口",
	}

	// 自检：每条记录必须恰好表达一种「发起方式」，防止将来加渠道时漏填。
	for k, f := range loginFlows {
		n := 0
		if f.Start != nil {
			n++
		}
		if f.DisplayURL != "" {
			n++
		}
		if f.noFlowReason != "" {
			n++
		}
		if n != 1 {
			panic(fmt.Sprintf("loginFlows[%s] 必须恰好表达一种发起方式（Start / DisplayURL / noFlowReason），实际 %d 种", k, n))
		}
	}
}

// wrapPoll 把「各包各形的 Poll + complete」适配成表中统一的形状。
// 各包的 Result 类型互不相同，只能在这里用泛型收口，避免 13 份重复的
// 「err == nil / ErrPending / 不报错就 continue」样板。
func wrapPoll[R any](
	poll func(*http.Client, string) (R, error),
	pending error,
	done func(*App, R) error,
) func(*http.Client, string) (func(*App) error, bool, error) {
	return func(c *http.Client, sp string) (func(*App) error, bool, error) {
		r, err := poll(c, sp)
		if err != nil {
			if errors.Is(err, pending) {
				return nil, true, nil
			}
			return nil, false, err
		}
		return func(a *App) error { return done(a, r) }, false, nil
	}
}

// regionForLogin 登录时使用的地区（workbuddy 系授权端点分地区）。
// 由 App 在发起登录前写入，避免把 region 塞进每张表的函数签名。
var regionForLogin = "cn"

// lobsterAICallbackPort LobsterAI 回调端口（0=随机）；由 App 发起登录前写入。
// 写入点与 regionForLogin 同款（见 loginFlows[provider.LobsterAI] 的 Start）。
var lobsterAICallbackPort int

// lookupLoginFlow 取某渠道的登录能力；不存在时返回 nil（调用方报「未知渠道」）。
func lookupLoginFlow(kind string) (*loginFlow, bool) {
	f, ok := loginFlows[provider.Kind(kind)]
	return f, ok
}

// needsPollFor 该渠道发起登录后是否需要前端轮询结果。
//
// 判据只有一条且来自单一来源表：**只给链接、不跑流程**的渠道（DisplayURL 形态，如 GLM）
// 不需要轮询；其余真发起登录流程的渠道都需要。
// 这是 H9（GLM 假成功）的唯一判定处——改造前前端靠「auth_url 是否非空」猜，
// 而 GLM 恰恰返回了非空 URL，于是轮询读不到 login_busy 便谎报「登录完成」。
//
// 未知渠道返回 false：既然连登录能力都没登记，本就不该进入轮询。
func (a *App) needsPollFor(kind string) bool {
	f, ok := loginFlows[provider.Kind(kind)]
	if !ok {
		return false
	}
	return f.DisplayURL == "" && f.Start != nil
}

// ---------------------------------------------------------------------------
// 账号操作
// ---------------------------------------------------------------------------

// manualCallbackKind 报告该渠道的授权回调是否**写死回环地址**，因而需要一条
// 「把浏览器地址栏 URL 粘回来」的人工兜底通道。
//
// 为什么要有这个单一来源：/api/login/start 用它决定 `manual_callback`（前端显隐输入行），
// /api/login/callback 用它决定是否接受提交。两处各写一份条件，漏改一处就是
// 「输入框显示了、提交却 400」或「后端支持、前端没入口」的半接线状态。
//
// 判据（不是所有渠道都需要）：portal 侧只能把浏览器跳回 `http://127.0.0.1:<port>/…`
// 的，才是「浏览器必须与网关同机」——
//   - CodeArts：授权页只接受 `port` 参数，跳转目标由 portal 写死（见 internal/login_codearts）；
//   - LobsterAI：`redirect_uri` 由本工具给出，但回调口绝不监听非环回（见 internal/login_lobsterai）；
//   - TraeWork：回调写死 `http://127.0.0.1:<随机端口>/authorize`，且监听只有 5 分钟寿命，
//     局域网/超时场景下凭证都到不了网关（见 internal/login_trae，issue #98）；
//   - QwenWork：官方客户端的回调白名单已收紧，改用动态注册的 public client + 本机回环，
//     浏览器与网关同机时自动回调，异地面板仍靠粘贴；
//   - Gemini：installed-app 政策限 redirect host 为 localhost（不可改，见 internal/login_gemini）。
//
// 其余渠道的回调**不是**这种形状：有的由网关侧轮询/捕获（glm、小浣熊、OfficeAce），
// 有的是本机引导页（Loomy），有的是纯服务端轮询无回调环节（workbuddy/qoder/zcode/minimax 系），
// 不接受也不知道怎么消费用户粘回来的 URL，故一律为 false。
func manualCallbackKind(kind provider.Kind) bool {
	switch kind {
	case provider.CodeArts, provider.LobsterAI, provider.TraeWork, provider.Gemini:
		return true
	}
	return false
}

// StartLoginFor 发起指定渠道登录：workbuddy / workbuddyai / traework / qoder / qodercn。
func (a *App) StartLoginFor(kind string) (string, error) {
	k := provider.Kind(strings.TrimSpace(kind))
	if k == "" {
		k = provider.WorkBuddy
	}

	// 准入与形态判定：全部来自 loginFlows 这一张表。
	flow, known := loginFlows[k]
	if !known {
		return "", fmt.Errorf("unknown login provider %s", kind)
	}
	// 不通过本表发起的渠道：统一用 noFlowReason 说明原因（改造前是 4 个手写 case）。
	if flow.noFlowReason != "" {
		return "", errors.New(flow.noFlowReason)
	}
	// 只引导不轮询的渠道（GLM）：返回地址但**不置 loginBusy、不起 pollLogin**。
	// 前端据 /api/state 下发的 capabilities 判定「是否需要轮询」，
	// 不再靠「返回值非空」猜（改造前正是这个猜法导致 H9 假成功）。
	if flow.DisplayURL != "" {
		return flow.DisplayURL, nil
	}
	regionForLogin = a.cfg.Region
	a.muLogin.Lock()
	if a.loginBusy {
		running, started := a.loginKind, a.loginStartedAt
		a.muLogin.Unlock()
		waited := time.Since(started).Round(time.Second)
		return "", fmt.Errorf("%s 的登录流程已在进行中（已等待 %s），请先在弹窗里完成，或点「取消登录」后重试", running, waited)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.loginCtx, a.loginCancel = ctx, cancel
	a.loginKind = k
	// B 表已并入 loginFlows：Raccoon 不发 HTTP 轮询，clientFactory 为 nil 时
	// 仍给一个默认 client（它用不到，但保持非 nil 可避免各处 nil 判断）。
	a.loginClient = newLoginClient(k)
	a.loginBusy = true
	a.loginStartedAt = time.Now()
	a.loginOpenMode = ""
	a.muLogin.Unlock()

	// C 表已并入 loginFlows：一条记录一个 Start，结构上不可能再出现
	// 「两行挤进同一个 case、前者被覆盖」（H2）或「case 只有注释」（H1）。
	// LobsterAI 的回调端口配置在发起前写入（R97：portal 只认 127.0.0.1:<port>，
	// 固定端口才能让浏览器侧预建 ssh -L 转发实现全自动回调）。
	lobsterAICallbackPort = a.cfg.Login.LobsterAICallbackPort
	authURL, err := flow.Start(a.loginClient, a.loginStateFP)

	if err != nil {
		a.finishLogin()
		return "", err
	}
	// 授权页由谁打开，统一在这里决定（前端只认后端下发的 open_mode）：
	//   - 无痕渠道（CodeArts）：必须避开日常浏览器的已登录会话，由本工具拉无痕窗口；
	//   - 自带浏览器的渠道（小浣熊 CDP 独立 profile）：Start 内部已经拉起，不能再开；
	//   - 其余渠道：由本工具用**系统默认浏览器**打开。
	//     交给前端 window.open 不可靠——那行代码跑在 `await` 之后，已脱离用户手势，
	//     Chrome/Edge 会按弹窗拦截（2026-10-30 用户实测：千问办公点了没反应，
	//     5 分钟后超时），能不能开还取决于用户有没有给过本站弹出权限。
	//     OpenURL 失败不判登录失败：前端仍会显示可点的兜底链接。
	a.openAuthURLFor(k, flow, authURL)
	go a.pollLogin(ctx)
	log.Printf("%s 登录流程已发起", k)
	return authURL, nil
}

// openAuthURLIncognito 用无痕窗口打开授权页（用于必须避开日常浏览器登录态的渠道）。
//
// 成功时置 loginBackendOpened，让前端**不再** window.open —— 否则会在日常浏览器里再开一个
// 带登录态的标签页，无痕那一步就白做了。
// 探测不到支持无痕的浏览器 / 启动失败时**退回系统默认打开**：可用性优先于隔离性，
// 并在日志里说明原因，便于排查「为什么还是登录成了老账号」。
func (a *App) openAuthURLIncognito(url string) {
	exe, flag, ok := platform.DefaultBrowserIncognito()
	if !ok {
		log.Printf("登录：未探测到支持无痕的默认浏览器，退回系统默认打开（可能带上已有登录态）")
		a.markLoginOpen("system")
		_ = platform.OpenURL(url)
		return
	}
	if err := platform.LaunchIncognito(exe, flag, url); err != nil {
		log.Printf("登录：无痕窗口启动失败（%v），退回系统默认打开", err)
		a.markLoginOpen("system")
		_ = platform.OpenURL(url)
		return
	}
	a.markLoginOpen("incognito")
	log.Printf("登录：已用无痕窗口打开授权页（避免复用日常浏览器的登录态）")
}

// openAuthURLFor 决定「授权页由谁打开」并记录下来，返回前端要用的 open_mode：
//
//	"incognito" = 无痕窗口（授权页会复用日常浏览器已登录会话的渠道，如 CodeArts）
//	"self"      = 渠道 Start 自己拉起的独立 profile 浏览器（小浣熊 CDP）
//	"system"    = 上面两种情况的启动失败退回（见 openAuthURLIncognito）
//	""          = 交给前端 window.open —— 绝大多数渠道走这条，历史验证可用
//
// 交给后端的只有需要隔离登录态的两条：本工具可能和浏览器不在同一台机器上
// （面板经局域网访问），后端擅自 OpenURL 会把授权页开到**服务器**的浏览器里。
func (a *App) openAuthURLFor(_ provider.Kind, flow *loginFlow, authURL string) string {
	switch {
	case flow.openIncognito:
		a.openAuthURLIncognito(authURL)
	case flow.opensBrowser:
		a.markLoginOpen("self")
	default:
		return ""
	}
	a.muLogin.Lock()
	defer a.muLogin.Unlock()
	return a.loginOpenMode
}

// markLoginOpen 记录「授权页由谁打开」，前端据此选文案并决定是否还要自己 window.open。
func (a *App) markLoginOpen(mode string) {
	a.muLogin.Lock()
	a.loginOpenMode, a.loginBackendOpened = mode, true
	a.muLogin.Unlock()
}

// CancelLogin 取消当前登录流程。
func (a *App) CancelLogin() error {
	a.muLogin.Lock()
	cancel := a.loginCancel
	kind := a.loginKind
	a.muLogin.Unlock()
	if cancel == nil {
		return errors.New("没有进行中的登录")
	}
	cancel()
	_ = os.Remove(a.loginStateFP)
	// 释放本机资源（浏览器 / 127.0.0.1 回调监听端口）：由 loginFlows 的 Shutdown 统一表达。
	// 改造前这里是 6 个平铺的 `if kind == provider.X`，且注释记载「Loomy 的 Shutdown 曾被
	// 误插进 Raccoon 的 if 块里，取消 Loomy 时引导页不关」—— 同一个坑的第三次复发。
	a.shutdownLoginFlow(provider.Kind(kind))
	log.Printf("登录已取消")
	return nil
}

// shutdownLoginFlow 释放某渠道登录期间占用的本机资源（幂等，未登记或无 Shutdown 则无操作）。
// 取代了改造前散落在 CancelLogin 与 pollLogin defer 里的 11 个手工 if 分支
// （两处各写一遍，且曾因插错层级而漏关）。
func (a *App) shutdownLoginFlow(k provider.Kind) {
	if f, ok := loginFlows[k]; ok && f.Shutdown != nil {
		f.Shutdown()
	}
}

// pollLogin 后台轮询登录结果，写日志。
func (a *App) pollLogin(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("login poll panic: %v", r)
		}
		// 释放本机资源：由 loginFlows 的 Shutdown 统一表达（幂等）。
		// 改造前这里是 5 个平铺的逐渠道 if，且与 CancelLogin 里那 6 个各写一遍 ——
		// 两处不一致就会漏关（Loomy 引导页就漏过一次）。
		a.shutdownLoginFlow(a.loginKind)
		a.finishLogin()
	}()
	// 超时上限由 loginFlows 的 pollTimeout 决定（零值用通用 loginTimeout）。
	// 原先这里是 `if a.loginKind == provider.CodeArts` 的表外特例，现收进表。
	// R97：LobsterAI 的回调口存活 flowTTL（10m）也比通用 loginTimeout（5m）长，
	// 同款问题（用户还在授权页就先放弃并关掉回调口），同样收进表。
	pollBudget := loginTimeout
	if f, ok := loginFlows[a.loginKind]; ok && f.pollTimeout != nil {
		pollBudget = f.pollTimeout()
	}
	deadline := time.Now().Add(pollBudget)
	log.Printf("登录流程已发起，等待浏览器完成…")
	t := time.NewTicker(loginPollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("登录已取消")
			return
		case <-t.C:
		}
		if time.Now().After(deadline) {
			log.Printf("登录超时，请重新发起")
			return
		}
		// 分派：由 loginFlows 表决定，不再逐渠道 if。
		// 改造前这里是 13 个几乎相同的块（每块 5-8 行样板：Poll → 判 err → 判 ErrPending
		// → 不报错就 continue → setLoginError），且块序与 A/B/C 三张表的顺序无关，
		// 新增渠道时极易漏写其中一处（漏了就是「登录永远等超时」）。
		flow, known := loginFlows[a.loginKind]
		if !known || flow.Poll == nil {
			// 表里没登记 Poll：DisplayURL / noFlowReason 的渠道已在 StartLoginFor 提前返回，
			// 走不到这里。兜底成「立即失败」而不是死循环等超时。
			a.setLoginError("登录失败：该渠道未提供轮询能力")
			return
		}
		done, unfinished, perr := flow.Poll(a.loginClient, a.loginStateFP)
		// 分派契约（loginFlow.Poll / wrapPoll 的三态，2026-10-18 9f8f4a95 回归教训）：
		//   pending  → (nil, true, nil)：继续轮询。**不得**调 done —— 该回归曾写成
		//              `if perr == nil` 就调 done(a)，而 pending 的 done 恒为 nil，
		//              首个 tick（2s）必 nil 闭包 panic；panic 被 recover 吞掉后
		//              finishLogin 清 busy，表现是「所有轮询渠道发起登录 2 秒后静默死亡，
		//              面板无任何响应」。
		//   成功     → (done, false, nil)：落账号收尾。
		//   终态错误 → (nil, false, err)：立即结束轮询（继续只会重复报同一个错）。
		switch {
		case unfinished:
			// 还没完成：下一跳再看。
		case perr == nil:
			if err := done(a); err != nil {
				a.setLoginError("登录失败：" + err.Error())
			}
			return
		default:
			// 终态错误（下发验证码失败 / 引导页起不来 / 未捕获到账号 / 换取令牌失败）：
			// 立即结束轮询，由 defer 释放资源。
			log.Printf("%s login poll failed: %v", a.loginKind, perr)
			a.setLoginError("登录失败：" + perr.Error())
			return
		}
	}
}

// completeRaccoonLogin 小浣熊网页版登录成功：把捕获并换取的 token 落成本工具凭据。
// 凭据形态与「从本机客户端导入」完全一致（两者拿到的是同一个上游账号）：
// uid 取 access_token 的 JWT name claim，domain/apiHost 对齐 internal/raccoon 的调用前缀。
// access_token 约 1h，靠 refresh_token 续期；签到走 setting_info 触发每日积分落账
// （见 internal/raccoon/checkin.go），故登录后立即签到一次，让当日积分马上落账。
func (a *App) completeRaccoonLogin(r loginraccoon.Result) {
	// uid 提取统一走 raccoon.JWTUID：旧版 JWT 取 name，新版（2026-10-15 上游迁站后）
	// 标准 OIDC 无 name claim，回落 sub。与客户会话自愈、导入路径同源，避免多处各自漂移。
	uid := raccoon.JWTUID(r.AccessToken)
	if uid == "" {
		uid = "default"
	}
	expiresAt := r.ExpiresAt
	if expiresAt <= 0 {
		expiresAt = time.Now().Add(time.Hour).Unix() // 实测 access_token 寿命约 1h
	}
	log.Printf("raccoon 登录成功 uid=%s org=%s refresh_token=%t", uid, r.OfficeOrgName, r.RefreshToken != "")
	doc := authDoc{
		Auth: authSection{
			AccessToken:  r.AccessToken,
			RefreshToken: r.RefreshToken,
			ExpiresAt:    expiresAt,
			Domain:       "/api/web/llm/v2",
			ApiHost:      raccoon.MainSite,
		},
		Account: accountSection{
			UID:          uid,
			EnterpriseID: r.OfficeIdentity,
			Nickname:     uid,
		},
	}
	fp, err := a.writeAuthFile("raccoon", uid, doc)
	if err != nil {
		log.Printf("raccoon 登录保存凭证失败 uid=%s err=%v", uid, err)
		return
	}
	log.Printf("raccoon 登录凭证已保存 uid=%s file=%s", uid, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.Raccoon)
	// 首次签到（对齐 workbuddy/traework）：setting_info 触发当日每日积分落账，
	// 不签到的话新账号要等下一个签到时刻才会把当天该给的 300 分记上。
	a.safeGo(func() { a.firstCheckinRaccoon(uid) })
}

// firstCheckinRaccoon 新账号首次签到 + 积分兜底（幂等：已领过时上游返回空 popups）。
func (a *App) firstCheckinRaccoon(uid string) {
	if !a.CheckinEnabled() {
		return
	}
	rt := a.runtime(provider.Raccoon)
	if rt == nil || rt.Scheduler == nil {
		return
	}
	if res, err := rt.Scheduler.CheckinAccount(uid); err != nil {
		log.Printf("raccoon 新账号签到失败 %s: %v", uid, err)
	} else {
		log.Printf("raccoon 新账号签到完成 %s：%s", uid, res.Msg)
	}
	// 积分兜底：签到路径失败（余额查询失败/签到异常）时 pool 内 credits 仍为 0，
	// 独立刷一次保证新账号首屏正确（幂等：多刷无害）。
	if _, err := a.RefreshCredits(uid); err != nil {
		log.Printf("raccoon 新账号积分兜底失败 %s: %v", uid, err)
	}
}

// completeLogin 登录成功：写 auth 文件、重载账号池，异步签到。
// completeLoomyLogin Loomy 浏览器登录（短信验证码）成功后的收尾。
//
// 凭据形态与「从本机客户端导入」（import_local.go 的 importLoomy）**完全一致** ——
// 两者拿到的是同一个上游 session，只是来源不同：
//   - uid 优先取上游 userid，缺失时由 login_loomy 从前缀派生（账号池需要稳定去重标识）；
//   - domain/apiHost 对齐 internal/loomy 的调用前缀；
//   - refreshToken 留空：Loomy **没有任何 refresh 端点**，session 约 14 天到期后
//     只能重新登录（或重新从客户端导入）。留空还能让 scheduler 跳过必然失败的保活。
func (a *App) completeLoomyLogin(r loginloomy.Result) {
	uid := strings.TrimSpace(r.UID)
	if uid == "" {
		// login_loomy 已保证非空（上游缺 userid 时会派生）；这里是防御，
		// 避免把半成品凭据写成 loomy-default.json 污染账号池。
		log.Printf("loomy 登录失败：缺少账号标识（上游未下发 userid）")
		a.finishLogin()
		return
	}
	// LogFields 只含 uid / 脱敏手机号 / 到期时刻，**不含 token**（零 token 落盘红线）。
	log.Printf("loomy 登录成功 %s", r.LogFields())
	doc := authDoc{
		Auth: authSection{
			AccessToken: r.AccessToken,
			// 留空：Loomy 无 refresh 端点（与 importLoomy 同口径）。
			RefreshToken: "",
			ExpiresAt:    r.ExpiresAt,
			Domain:       r.Domain,
			ApiHost:      r.ApiHost,
		},
		Account: accountSection{
			UID:      uid,
			Nickname: r.Nickname,
		},
	}
	fp, err := a.writeAuthFile("loomy", uid, doc)
	if err != nil {
		log.Printf("loomy 登录失败：写凭据出错 uid=%s err=%v", uid, err)
		a.finishLogin()
		return
	}
	log.Printf("loomy 登录成功，凭据已落盘 uid=%s file=%s", uid, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.Loomy)
	a.safeGo(func() { a.firstCheckinLoomy(uid) })
}

func (a *App) firstCheckinLoomy(uid string) {
	if !a.CheckinEnabled() {
		return
	}
	rt := a.runtime(provider.Loomy)
	if rt == nil || rt.Scheduler == nil {
		return
	}
	if res, err := rt.Scheduler.CheckinAccount(uid); err != nil {
		log.Printf("loomy 新账号签到失败 %s: %v", uid, err)
	} else {
		log.Printf("loomy 新账号签到完成 %s：%s", uid, res.Msg)
	}
	// 积分兜底：签到路径失败（余额查询失败/未达档位）时 pool 内 credits 仍为 0，
	// 独立刷一次保证新账号首屏正确（幂等：多刷无害；Loomy 已在积分自动刷新名单里）。
	if _, err := a.RefreshCredits(uid); err != nil {
		log.Printf("loomy 新账号积分兜底失败 %s: %v", uid, err)
	}
}

func (a *App) completeLogin(r login.Result) {
	log.Printf("workbuddy 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	fp, err := login.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("workbuddy 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("workbuddy 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.WorkBuddy)
	a.safeGo(func() {
		rt := a.runtime(provider.WorkBuddy)
		if a.CheckinEnabled() && rt != nil && rt.Scheduler != nil {
			if res, err := rt.Scheduler.CheckinAccount(r.UID); err != nil {
				log.Printf("新账号签到失败 %s: %v", r.Nickname, err)
			} else {
				log.Printf("新账号签到完成 %s：%s", r.Nickname, res.Msg)
			}
		}
		// 积分兜底：签到路径失败（余额查询失败/签到异常）时 pool 内 credits 仍为 0，
		// 独立刷一次保证新账号首屏正确（幂等：多刷无害）。
		if _, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("workbuddy 新账号积分兜底失败 %s: %v", r.Nickname, err)
		}
	})
}

// afterAccountAdded 新账号就绪后的统一收尾：刷新模型列表与费率。
// 原因：模型列表与费率都按「已接入账号」填充，新渠道/新账号加入后，
// 若不主动失效缓存，两处都要等 TTL（1h / 1h）才更新，面板上显示不完整。
// 故每个渠道登录成功后统一调用。
func (a *App) afterAccountAdded(kind provider.Kind) {
	// 立即强制刷新目录与倍率（后台执行，不阻塞登录流程）。
	// 按账号作用域刷新，不需要清空其它渠道的缓存。
	a.RequestCatalogRefresh(true)
	log.Printf("account added platform=%s: models+pricing refresh queued", kind)
}

// completeWbaiLogin 国际版登录成功：写 auth 文件、重载账号池、异步拉取初始积分。
// 不触发签到（国际版无签到活动）；但必须拉一次余额，
// 否则新账号在面板上显示 0 积分，需用户手动点「刷新积分」才正确。
func (a *App) completeWbaiLogin(r loginwbai.Result) {
	log.Printf("workbuddyai 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t",
		r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	if r.UID == "" {
		log.Printf("workbuddyai 登录失败：响应缺 uid")
		a.finishLogin()
		return
	}
	fp, err := loginwbai.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("workbuddyai 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		a.finishLogin()
		return
	}
	log.Printf("workbuddyai 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.WorkBuddyAI)
	// 新账号首次拉取余额（异步，不阻塞登录流程）
	a.safeGo(func() {
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("workbuddyai 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("workbuddyai 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
	})
}

// completeMinimaxLogin MiniMax 设备码登录成功后的收尾。
//
// 刻意**不**像 trae 登录那样顺带签到：MiniMax 是 7 天签到面板，用户在面板点一次即可，
// 少发一次上游请求（AGENTS.md §0.1「验证上游行为最小化请求数」的同源纪律）。
// completeLobsterAILogin LobsterAI 本机回调登录成功后的收尾。
//
// 与 minimax 同样**不**登录即签到：签到是面板上的显式动作，少发一次上游请求
// （AGENTS.md §0.1 的同源纪律）。
// completeZCodeLogin ZCode 设备授权登录成功后的收尾。
//
// 与 minimax / lobsterai 同样**不**登录即签到：ZCode 的积分领取依赖阿里云验证码
// （headful 浏览器），本仓不实现；签到走面板手动或干脆不做，少发一次上游请求。
// completeGeminiLogin Gemini loopback OAuth 登录成功后的收尾。
//
// 与其他渠道一致**不**登录即签到：Gemini 本渠道就没有签到（DailyCheckin 返回「不支持」）。
// completeCodeArtsLogin CodeArts PKCE OAuth 登录成功后的收尾。
//
// 本渠道**有**每日签到（三步、走 HMAC 签名，渠道包实现了 CheckinReporter/CheckinGranter），
// 但与其他渠道一致**不**在登录时顺手签到：定时任务会在签到时间自行领取，少发一次上游请求。
func (a *App) completeCodeArtsLogin(r logincodearts.Result) {
	// 带上用户在登录弹窗里填的「账号标识」：上游不提供稳定身份字段（实测），只能靠它区分账号
	// ——留空 = 覆盖该渠道已有条目（同一账号重新登录）；填写 = 作为独立账号并存。
	// 取完即清，避免污染下一次登录。
	a.muLogin.Lock()
	r.Label = a.loginLabel
	a.loginLabel = ""
	a.muLogin.Unlock()
	log.Printf("codearts 登录成功 uid=%s nickname=%s label=%q expires_at=%d refresh_token=%t", r.UID, r.Nickname, r.Label, r.ExpiresAt, r.RefreshToken != "")
	fp, err := logincodearts.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("codearts 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("codearts 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.CodeArts)
}

func (a *App) completeGeminiLogin(r logingemini.Result) {
	log.Printf("gemini 登录成功 uid=%s nickname=%s expires_at=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresAt, r.RefreshToken != "")
	fp, err := logingemini.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("gemini 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("gemini 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.Gemini)
}

func (a *App) completeZCodeLogin(r loginzcode.Result) {
	log.Printf("zcode 登录成功 uid=%s nickname=%s expires_at=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresAt, r.RefreshToken != "")
	fp, err := loginzcode.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("zcode 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("zcode 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.ZCode)
}

func (a *App) completeLobsterAILogin(r loginlobsterai.Result) {
	log.Printf("lobsterai 登录成功 uid=%s nickname=%s expires_at=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresAt, r.RefreshToken != "")
	fp, err := loginlobsterai.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("lobsterai 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("lobsterai 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.LobsterAI)
}

func (a *App) completeMinimaxLogin(r loginminimax.Result) {
	log.Printf("minimax 登录成功 uid=%s nickname=%s expires_at=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresAt, r.RefreshToken != "")
	fp, err := loginminimax.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("minimax 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("minimax 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.Minimax)
}

func (a *App) completeTraeLogin(r logintrae.Result) {
	log.Printf("traework 登录成功 uid=%s nickname=%s expires_at=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresAt, r.RefreshToken != "")
	fp, err := logintrae.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("traework 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("traework 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.TraeWork)
	a.safeGo(func() {
		rt := a.runtime(provider.TraeWork)
		if a.CheckinEnabled() && rt != nil && rt.Scheduler != nil {
			if res, err := rt.Scheduler.CheckinAccount(r.UID); err != nil {
				log.Printf("TraeWork 新账号签到失败 %s: %v", r.Nickname, err)
			} else {
				log.Printf("TraeWork 新账号签到完成 %s：%s", r.Nickname, res.Msg)
			}
		}
		// 积分兜底（对齐 workbuddy）：签到路径失败时 pool 内 credits 仍为 0
		if _, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("TraeWork 新账号积分兜底失败 %s: %v", r.Nickname, err)
		}
	})
}

// completeQoderLogin 登录成功：生成机器指纹、写 auth 文件、重载账号池。
// Qoder 当前无签到活动，不做首次签到。
func (a *App) completeQoderLogin(r loginqoder.Result) {
	log.Printf("qoder 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	au := &auth.Auth{Kind: "qoder", AccessToken: r.AccessToken, RefreshToken: r.RefreshToken, UID: r.UID, Nickname: r.Nickname}
	qoder.EnsureFingerprint(au)
	fp, err := loginqoder.SaveAuth(a.cfg.AuthDir, r, au.MachineID, au.MachineToken, au.MachineType)
	if err != nil {
		log.Printf("qoder 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("qoder 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.Qoder)
	// 新账号首次拉取余额（对齐 workbuddyai/qwenwork：qoder 登录后无签到流程，
	// 不主动刷则面板显示 0 直到下个 auto-refresh 周期）
	a.safeGo(func() {
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("qoder 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("qoder 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
	})
}

// completeQoderCNLogin 登录成功：生成机器指纹、写 auth 文件、重载账号池、首次签到。
func (a *App) completeQoderCNLogin(r loginqodercn.Result) {
	log.Printf("qodercn 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	au := &auth.Auth{Kind: "qodercn", AccessToken: r.AccessToken, RefreshToken: r.RefreshToken, UID: r.UID, Nickname: r.Nickname}
	qodercn.EnsureFingerprint(au)
	fp, err := loginqodercn.SaveAuth(a.cfg.AuthDir, r, au.MachineID, au.MachineToken, au.MachineType)
	if err != nil {
		log.Printf("qodercn 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	au.FilePath = fp // 回填落盘路径，后续 SaveAtomic（显示名回填）依赖它
	log.Printf("qodercn 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.QoderCN)
	// 新账号首次拉取余额 + 实测 userType + 回填显示名。
	// 设备流响应里无 nickname，显示名（邮箱/昵称）只能从 userinfo 拿：
	// 拉到后写回 au.Nickname 并 SaveAtomic 落盘，面板即显示真实用户名。
	a.safeGo(func() {
		if rt := a.runtime(provider.QoderCN); rt != nil {
			if cu, ok := rt.Upstream.(*qodercn.Client); ok {
				if name, _, err := cu.FetchUserInfo(au); err != nil {
					log.Printf("qodercn 新账号 userType 实测失败 %s: %v", r.UID, err)
				} else if name != "" && au.Nickname == "" {
					au.Nickname = name
					if err := au.SaveAtomic(); err != nil {
						log.Printf("qodercn 显示名回写失败 %s: %v", r.UID, err)
					} else {
						log.Printf("qodercn 显示名已回填 %s: %s", r.UID, name)
						a.reloadAccounts() // 池内 nickname 刷新，面板即时可见
					}
				}
			}
		}
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("qodercn 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("qodercn 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
	})
}

// completeQoderCOMLogin 登录成功：生成机器指纹、写 auth 文件、重载账号池、首次签到（仅 campaigns）。
func (a *App) completeQoderCOMLogin(r loginqodercom.Result) {
	log.Printf("qodercom 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t", r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	au := &auth.Auth{Kind: "qodercom", AccessToken: r.AccessToken, RefreshToken: r.RefreshToken, UID: r.UID, Nickname: r.Nickname}
	qodercom.EnsureFingerprint(au)
	fp, err := loginqodercom.SaveAuth(a.cfg.AuthDir, r, au.MachineID, au.MachineToken, au.MachineType)
	if err != nil {
		log.Printf("qodercom 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	au.FilePath = fp // 回填落盘路径，后续 SaveAtomic（显示名回填）依赖它
	log.Printf("qodercom 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.QoderCOM)
	// 新账号首次拉取余额 + 实测 userType + 回填显示名。
	// 设备流响应里无 nickname，显示名（邮箱/昵称）只能从 userinfo 拿：
	// 拉到后写回 au.Nickname 并 SaveAtomic 落盘，面板即显示真实用户名。
	a.safeGo(func() {
		if rt := a.runtime(provider.QoderCOM); rt != nil {
			if cu, ok := rt.Upstream.(*qodercom.Client); ok {
				if name, _, err := cu.FetchUserInfo(au); err != nil {
					log.Printf("qodercom 新账号 userType 实测失败 %s: %v", r.UID, err)
				} else if name != "" && au.Nickname == "" {
					au.Nickname = name
					if err := au.SaveAtomic(); err != nil {
						log.Printf("qodercom 显示名回写失败 %s: %v", r.UID, err)
					} else {
						log.Printf("qodercom 显示名已回填 %s: %s", r.UID, name)
						a.reloadAccounts() // 池内 nickname 刷新，面板即时可见
					}
				}
			}
		}
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("qodercom 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("qodercom 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
	})
}

// SubmitGLMToken 提交用户粘贴的智谱清言 refresh_token：验证 → 落盘 → 重载账号池。
//
// 这是智谱清言的**手工兜底**入口（自动路径见 StartGLMAutoLogin）。
// 返回保存后的 uid 供面板定位新账号。
func (a *App) SubmitGLMToken(refreshToken string) (string, error) {
	r, err := loginglm.ValidateAndSave(a.cfg.AuthDir, refreshToken)
	if err != nil {
		return "", err
	}
	log.Printf("glm 账号已添加（手工）uid=%s nickname=%s", r.UID, r.Nickname)
	a.reloadAccounts()
	a.afterAccountAdded(provider.GLM)
	return r.UID, nil
}

// RaccoonOnboardingStatus 小浣熊新手任务面板快照（只读本地台账，零上游；按 uid 分桶）。
func (a *App) RaccoonOnboardingStatus(uid string) raccoon.OnboardingStatus {
	return raccoon.OnboardingStatusOf(a.stateDir(), uid)
}

// ClaimRaccoonOnboarding 领取一条新手任务（幂等；granted=false 也算已落定）。
func (a *App) ClaimRaccoonOnboarding(uid, taskKey string) (map[string]any, error) {
	rt := a.runtime(provider.Raccoon)
	if rt == nil || rt.Pool == nil {
		return nil, errors.New("小浣熊渠道未就绪")
	}
	acct := rt.Pool.AuthByUID(uid)
	if acct == nil {
		return nil, fmt.Errorf("未找到小浣熊账号 %s", uid)
	}
	granted, points, row, err := raccoon.New().ClaimOnboardingTask(acct, taskKey, a.stateDir())
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"granted": granted,
		"points":  points,
		"task":    row,
	}, nil
}

// SubmitModelscopeToken 提交用户粘贴的 `ms-` Access Token：校验 → 落盘 → 重载账号池。
// region="ai" 走国际站，其余走国内站；两区 token 不通用，故分别落 modelscope*/modelscopeai*。
func (a *App) SubmitModelscopeToken(token, region string) (string, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", errors.New("请粘贴 ModelScope 的 ms- Access Token")
	}
	kind, prefix := provider.ModelScope, "modelscope"
	if strings.EqualFold(region, "ai") {
		kind, prefix = provider.ModelScopeAI, "modelscopeai"
	}
	// 先用一次额度查询验证 token 有效：无效凭据直接拒绝，不落盘。
	cl := modelscope.New(kind)
	cl.HTTP.Timeout = 30 * time.Second
	if _, err := cl.UserResource(&auth.Auth{Kind: string(kind), AccessToken: token}); err != nil {
		return "", fmt.Errorf("token 校验失败：%v", err)
	}
	sum := sha256.Sum256([]byte(token))
	uid := fmt.Sprintf("%x", sum[:6])
	tail := token
	if len(tail) > 4 {
		tail = tail[len(tail)-4:]
	}
	label := "ModelScope"
	if kind == provider.ModelScopeAI {
		label = "ModelScopeAI"
	}
	au := &auth.Auth{
		Kind:        string(kind),
		AccessToken: token,
		UID:         uid,
		Nickname:    fmt.Sprintf("%s…%s", label, tail),
		FilePath:    filepath.Join(a.cfg.AuthDir, prefix+"-"+uid+".json"),
	}
	if err := au.SaveAtomic(); err != nil {
		return "", err
	}
	log.Printf("%s 账号已添加 uid=%s", prefix, uid)
	a.reloadAccounts()
	a.afterAccountAdded(kind)
	return uid, nil
}

// SubmitClineKey 提交用户粘贴的 Cline 官方 API Key（sk_…）：验证 → 落盘 → 重载账号池。
//
// 验证只调 GET /api/v1/api-keys（零 token 消耗、零副作用），uid 取该端点里
// key_prefix 与本 Key 相符那条的 apk- id。官方配额键名是 …UsageCostUSDPerUser，
// 即上限按 Cline **账号**计 ⇒ 同一账号的多把 Key 共享额度，返回值里的 warn 用于提示。
func (a *App) SubmitClineKey(apiKey string) (string, string, error) {
	res, err := cline.ValidateKey(strings.TrimSpace(apiKey))
	if err != nil {
		return "", "", err
	}
	warn := ""
	if existing, lerr := auth.LoadClineDir(a.cfg.AuthDir); lerr == nil {
		family := append([]string{res.KeyPrefix}, res.SiblingKeys...)
		for _, e := range existing {
			p := e.AccessTokenValue()
			if len(p) > cline.KeyPrefixLen {
				p = p[:cline.KeyPrefixLen]
			}
			if p == "" {
				continue
			}
			for _, kp := range family {
				if kp == p {
					warn = fmt.Sprintf("这把 Key 与已添加的账号 %s 同属一个 Cline 账号，共享同一份额度"+
						"（官方按账号计），不会增加可用额度。请注册独立 Cline 账号并各自建 Key。", e.UID)
					break
				}
			}
			if warn != "" {
				break
			}
		}
	}
	name := res.AccountName
	if name == "" {
		name = "API Key " + res.KeyPrefix
	}
	_ = os.MkdirAll(a.cfg.AuthDir, 0o755)
	ca := &auth.Auth{
		Kind:        "cline",
		UID:         res.UID,
		Nickname:    name,
		AccessToken: strings.TrimSpace(apiKey),
		// Key 不过期：ExpiresAt 必须远期，0 会让 NeedsRefresh 恒真
		ExpiresAt: cline.FarFutureExpiry(),
		FilePath:  filepath.Join(a.cfg.AuthDir, "cline-"+res.UID+".json"),
	}
	if err := ca.SaveAtomic(); err != nil {
		return "", "", fmt.Errorf("保存 Cline 凭据失败：%w", err)
	}
	log.Printf("cline 账号已添加（粘贴 Key）uid=%s name=%s 同账号告警=%v", res.UID, name, warn != "")
	a.reloadAccounts()
	a.afterAccountAdded(provider.Cline)
	return res.UID, warn, nil
}

// ---------- WPS Comate：粘贴 wps_sid ----------

// SubmitComateSID 提交用户粘贴的 wps_sid Cookie：验证 → 落盘 → 重载账号池。
//
// 校验只调 GET /models（零 token 消耗、零副作用）。uid 由 sid 的 sha256 派生。
func (a *App) SubmitComateSID(sid string) (string, string, error) {
	s := comate.NormalizeSID(sid)
	if s == "" {
		return "", "", errors.New("wps_sid 不能为空")
	}
	uid, models, err := comate.ValidateSIDWithModels(s)
	if err != nil {
		return "", "", err
	}

	warn := ""
	prevNick := ""
	if existing, lerr := auth.LoadComateDir(a.cfg.AuthDir); lerr == nil {
		for _, e := range existing {
			if e.AccessTokenValue() == s {
				warn = fmt.Sprintf("这个 wps_sid 与已添加的账号 %s 相同（积分按 WPS 账号计），"+
					"重复添加不会增加可用积分。请换一个 WPS 账号的 wps_sid。", e.UID)
				break
			}
		}
		for _, e := range existing {
			if e.UID == uid {
				prevNick = e.Nickname
				break
			}
		}
	}

	_ = os.MkdirAll(a.cfg.AuthDir, 0o755)
	// 昵称优先用上游真实身份（昵称（企业名）），取不到回退 uid 尾号。
	nick := comateNicknameFor(uid, prevNick, func() (string, error) {
		nickName, company, perr := comate.FetchProfile(s)
		if perr != nil {
			return "", perr
		}
		return comate.DisplayName(nickName, company), nil
	})
	ca := &auth.Auth{
		Kind:        "comate",
		UID:         uid,
		Nickname:    nick,
		AccessToken: s,
		// Cookie 无过期概念：ExpiresAt 必须远期，0 会让 NeedsRefresh 恒真
		ExpiresAt: comate.FarFutureExpiry(),
		FilePath:  filepath.Join(a.cfg.AuthDir, "comate-"+uid+".json"),
	}
	if err := ca.SaveAtomic(); err != nil {
		return "", "", fmt.Errorf("保存 Comate 凭据失败：%w", err)
	}
	// 日志零 token：只打 uid，绝不打完整 sid
	log.Printf("comate 账号已添加（粘贴 wps_sid）uid=%s 模型数=%d 同账号告警=%v", uid, models, warn != "")
	a.reloadAccounts()
	a.afterAccountAdded(provider.Comate)
	if models == 0 {
		// 目录为空 = 这个 WPS 账号在 Comate 侧一个模型都没开通（个人号常见）。
		// 查看器不路由对话，但空目录账号留着同样误导用户，故自动停用并说明原因。
		if rt, _ := a.findRuntimeAuth(uid); rt != nil && rt.Pool != nil {
			rt.Pool.Disable(uid, "该账号没有可用模型（未开通 Comate），已自动停用")
			log.Printf("comate 账号暂无可用模型，已自动停用 uid=%s", uid)
		}
		noModels := "该账号在 Comate 侧没有任何可用模型（多半还没开通 Comate，个人号常见），" +
			"已自动停用；开通后在这个账号上点『启用』即可。"
		if warn == "" {
			warn = noModels
		} else {
			warn += " " + noModels
		}
	}
	return uid, warn, nil
}

// comateNicknamePrefix 占位昵称前缀（旧账号昵称只有这个 + uid 尾号）。
const comateNicknamePrefix = "WPS 账号"

func comateNickname(uid string) string {
	if len(uid) <= 6 {
		return comateNicknamePrefix
	}
	return comateNicknamePrefix + " " + uid[len(uid)-6:]
}

// comateNicknameFor 决定保存凭据时写的昵称：
//  1. 已存在且不是占位昵称的名字优先（用户可能在面板上改过名）；
//  2. 否则取上游真实身份；
//  3. 再不行回退 uid 尾号，绝不让装饰性请求挡住保存凭据。
func comateNicknameFor(uid, prev string, fetch func() (string, error)) string {
	if p := strings.TrimSpace(prev); p != "" && !strings.HasPrefix(p, comateNicknamePrefix) {
		return p
	}
	if fetch != nil {
		if disp, err := fetch(); err == nil {
			if d := strings.TrimSpace(disp); d != "" {
				return d
			}
		}
	}
	return comateNickname(uid)
}

// ---------- WPS 灵犀：粘贴 wps_sid ----------

// SubmitLingxiSID 提交用户粘贴的 wps_sid Cookie：验证 → 落盘 → 重载账号池。
func (a *App) SubmitLingxiSID(sid string) (string, string, error) {
	s := strings.TrimSpace(sid)
	if s == "" {
		return "", "", errors.New("wps_sid 不能为空")
	}
	uid, err := lingxi.ValidateSID(s)
	if err != nil {
		return "", "", err
	}
	warn, err := a.persistLingxiAccount(s, uid)
	if err != nil {
		return "", "", err
	}
	// 日志零 token：只打 uid，绝不打完整 sid
	log.Printf("lingxi 账号已添加（粘贴 wps_sid）uid=%s 同账号告警=%v", uid, warn != "")
	return uid, warn, nil
}

// persistLingxiAccount lingxi 账号入库的唯一路径：同账号检测 → 落盘 → 重载账号池。
func (a *App) persistLingxiAccount(sid string, uid string) (string, error) {
	warn := ""
	if existing, lerr := auth.LoadLingxiDir(a.cfg.AuthDir); lerr == nil {
		for _, e := range existing {
			if e.AccessTokenValue() == sid {
				warn = fmt.Sprintf("这个 wps_sid 与已添加的账号 %s 相同（智点按 WPS 账号计），"+
					"重复添加不会增加可用智点。请换一个 WPS 账号的 wps_sid。", e.UID)
				break
			}
		}
	}

	_ = os.MkdirAll(a.cfg.AuthDir, 0o755)
	nick := "WPS 账号 " + uid
	if len(uid) > 6 {
		nick = "WPS 账号 " + uid[len(uid)-6:]
	}
	la := &auth.Auth{
		Kind:        "lingxi",
		UID:         uid,
		Nickname:    nick,
		AccessToken: sid,
		// Cookie 无过期概念：ExpiresAt 必须远期，0 会让 NeedsRefresh 恒真
		ExpiresAt: lingxi.FarFutureExpiry(),
		FilePath:  filepath.Join(a.cfg.AuthDir, "lingxi-"+uid+".json"),
	}
	if err := la.SaveAtomic(); err != nil {
		return "", fmt.Errorf("保存 Lingxi 凭据失败：%w", err)
	}
	a.reloadAccounts()
	a.afterAccountAdded(provider.Lingxi)
	return warn, nil
}

// ---------- TeleAgent：粘贴 X-Token ----------

// SubmitTeleAgentToken 提交用户粘贴的 X-Token（官方桌面端的 operationToken）。
func (a *App) SubmitTeleAgentToken(token string) (string, error) {
	return a.saveTeleAgentToken(token, "粘贴 X-Token")
}

// saveTeleAgentToken 解析 JWT 取身份 -> 零成本用户中心探针 -> 落盘 -> 重载账号池。
//
// 落盘前把 install_id/device_id 写进 auth.extra：签名覆盖 installId，必须跨重启稳定；
// deviceId 与官方客户端不一致会触发风控 40105，故只抄本机 device-meta.json。
func (a *App) saveTeleAgentToken(token, source string) (string, error) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return "", fmt.Errorf("token 不能为空")
	}
	id, err := teleagent.ParseIdentity(tok)
	if err != nil {
		return "", fmt.Errorf("token 格式不正确：%w", err)
	}
	if !id.ExpiresAt.IsZero() && !id.ExpiresAt.After(time.Now()) {
		return "", fmt.Errorf("token 已于 %s 过期，请重新登录或复制新 token",
			id.ExpiresAt.Format("2006-01-02 15:04:05"))
	}

	extras := teleagent.CredentialExtras()
	name := id.Nickname
	// 重贴凭据不冲掉用户手工改过的展示名；同时保住首次导入时生成的 installId。
	if existing, lerr := auth.LoadTeleAgentDir(a.cfg.AuthDir); lerr == nil {
		for _, e := range existing {
			if e.UID != id.UID {
				continue
			}
			if e.Nickname != "" {
				name = e.Nickname
			}
			if v := e.Extra[teleagent.ExtraInstallID]; v != "" {
				extras[teleagent.ExtraInstallID] = v
			}
			if extras[teleagent.ExtraDeviceID] == "" {
				if v := e.Extra[teleagent.ExtraDeviceID]; v != "" {
					extras[teleagent.ExtraDeviceID] = v
				}
			}
		}
	}
	if name == "" {
		tail := id.UID
		if len(tail) > 6 {
			tail = tail[len(tail)-6:]
		}
		name = "TeleAgent " + tail
	}

	_ = os.MkdirAll(a.cfg.AuthDir, 0o755)
	// UID 来自 token，可能含路径分隔符；文件名必须过滤。
	exp := id.ExpiresAt.Unix()
	if id.ExpiresAt.IsZero() {
		exp = 0
	}
	ca := &auth.Auth{
		Kind:        "teleagent",
		UID:         id.UID,
		Nickname:    name,
		AccessToken: tok,
		ExpiresAt:   exp,
		Extra:       extras,
		FilePath:    filepath.Join(a.cfg.AuthDir, "teleagent-"+sanitizeUID(id.UID)+".json"),
	}
	// 用户中心是只读 GET，零积分消耗、不改变上游任何状态。
	if _, err := teleagent.NewWithTimeout(30 * time.Second).Validate(ca); err != nil {
		return "", fmt.Errorf("验证 TeleAgent token 失败：%w", err)
	}
	if err := ca.SaveAtomic(); err != nil {
		return "", fmt.Errorf("保存 TeleAgent 凭据失败：%w", err)
	}
	log.Printf("teleagent 账号已添加（%s）uid=%s name=%s", source, id.UID, name)
	a.reloadAccounts()
	a.afterAccountAdded(provider.TeleAgent)
	return id.UID, nil
}

// ---------- DeepAI：粘贴 API Key ----------

// SubmitDeepAIKey 提交用户粘贴的 DeepAI API Key：校验（零 token 消耗）-> 落盘 -> 重载账号池。
//
// uid 由 Key 派生（dai- + sha256 前 16 位）；同一枚 Key 重贴只更新自己那条。
func (a *App) SubmitDeepAIKey(apiKey string) (string, string, error) {
	key := deepai.NormalizeKey(apiKey)
	if key == "" {
		return "", "", errors.New("API Key 不能为空")
	}
	client := deepai.New()
	if rt := a.runtime(provider.DeepAI); rt != nil {
		if c, ok := rt.Upstream.(*deepai.Client); ok && c != nil {
			client = c
		}
	}
	uid, err := client.ValidateKey(context.Background(), key)
	if err != nil {
		return "", "", err
	}

	existing, _ := auth.LoadDeepAIDir(a.cfg.AuthDir)
	var prevNick, prevMachine string
	extra := map[string]string{}
	warn := ""
	for _, e := range existing {
		if e.UID == uid {
			prevNick, prevMachine = e.Nickname, e.MachineID
			for k, v := range e.Extra {
				extra[k] = v
			}
			if e.AccessTokenValue() == key {
				warn = "这枚 API Key 与已添加的账号 " + e.UID + " 相同（免费额度按账号/机器发放），" +
					"重复添加不会增加可用额度。请改用另一个 DeepAI 账号。"
			}
		}
	}

	_ = os.MkdirAll(a.cfg.AuthDir, 0o755)
	nick := strings.TrimSpace(prevNick)
	if nick == "" {
		nick = "DeepAI " + uid[len(uid)-4:]
	}
	machine := prevMachine
	if machine == "" {
		machine = deepai.NewUUID()
	}
	ca := &auth.Auth{
		Kind:        provider.DeepAI.String(),
		UID:         uid,
		Nickname:    nick,
		AccessToken: key,
		// Key 无过期概念：ExpiresAt 必须远期，0 会让 NeedsRefresh 恒真
		ExpiresAt: deepai.FarFutureExpiry(),
		MachineID: machine,
		Extra:     extra,
		FilePath:  filepath.Join(a.cfg.AuthDir, "deepai-"+uid+".json"),
	}
	if err := ca.SaveAtomic(); err != nil {
		return "", "", fmt.Errorf("保存 DeepAI 凭据失败：%w", err)
	}
	// 日志零 token：只打 uid，绝不打 Key。
	log.Printf("deepai 账号已保存（uid=%s 同账号告警=%v）", uid, warn != "")
	a.reloadAccounts()
	a.afterAccountAdded(provider.DeepAI)
	return uid, warn, nil
}

// ---------- ChatGPT Web：粘贴两段网页凭据 ----------

// SubmitChatGPTAuth 提交面板粘贴的网页凭据（Cookie 头 + Authorization 头）。
//
// 校验判据是 GET /backend-api/me 能通（零配额端点），不是「Cookie 里有没有 session-token」。
func (a *App) SubmitChatGPTAuth(cookieRaw, authRaw string) (string, string, error) {
	cookies, err := chatgpt.ParseCookieHeader(cookieRaw)
	if err != nil {
		return "", "", err
	}
	token, err := chatgpt.ParseAuthorizationHeader(authRaw)
	if err != nil {
		return "", "", err
	}
	cf, err := a.chatgptClient()
	if err != nil {
		return "", "", err
	}
	probe := &auth.Auth{
		Kind:        "chatgpt",
		AccessToken: token,
		Cookies:     cookies,
		DeviceID:    chatgpt.NewDeviceID(),
	}
	me, err := cf.Me(probe)
	if err != nil {
		return "", "", chatgptAuthError(err)
	}
	uid := chatgptUID(me, token)
	if uid == "" {
		return "", "", errors.New("上游未返回账号 ID，无法确定这是哪个账号：" +
			"请确认粘贴的是**已登录** chatgpt.com 的 Cookie 与 Authorization（两段必须来自同一会话）")
	}
	prev := a.chatgptPrevNickname(uid)
	warn, err := a.persistChatGPTAccount(uid, token, cookies, probe.DeviceID, me, prev)
	if err != nil {
		return "", "", err
	}
	return uid, warn, nil
}

// chatgptClient 取本实例装配的 chatgpt 客户端。
func (a *App) chatgptClient() (*chatgpt.Client, error) {
	rt := a.runtime(provider.ChatGPT)
	if rt == nil || rt.Upstream == nil {
		return nil, errors.New("当前实例没有注册 ChatGPT 渠道（内建渠道未装配）")
	}
	c, ok := rt.Upstream.(*chatgpt.Client)
	if !ok {
		return nil, errors.New("ChatGPT 渠道的客户端类型异常，无法校验凭据")
	}
	return c, nil
}

// persistChatGPTAccount 是 chatgpt 账号入库的唯一路径：同 uid 告警 -> 落盘 -> 重载池。
func (a *App) persistChatGPTAccount(uid, token string, cookies map[string]string, deviceID string,
	me *chatgpt.UserInfo, prev chatgptPrev) (string, error) {
	warn := ""
	if prev.seen {
		warn = fmt.Sprintf("这个 ChatGPT 账号（%s）已经添加过了，本次会用新凭据覆盖它。", chatgptUIDTail(uid))
	}
	aa := a.newChatGPTAuth(uid, token, cookies, deviceID, me, prev)
	if err := os.MkdirAll(a.cfg.AuthDir, 0o755); err != nil {
		return "", fmt.Errorf("创建凭据目录失败：%w", err)
	}
	if err := aa.SaveAtomic(); err != nil {
		return "", fmt.Errorf("保存 ChatGPT 凭据失败：%w", err)
	}
	// 日志零 token：只打 uid 与「是否覆盖」。
	log.Printf("chatgpt 账号已添加（面板粘贴凭据）uid=%s 覆盖已有=%v", uid, prev.seen)
	a.reloadAccounts()
	a.afterAccountAdded(provider.ChatGPT)
	return warn, nil
}

// newChatGPTAuth 把校验通过的凭据组装成待落盘的 auth.Auth。
func (a *App) newChatGPTAuth(uid, token string, cookies map[string]string, deviceID string,
	me *chatgpt.UserInfo, prev chatgptPrev) *auth.Auth {
	return &auth.Auth{
		Kind:        "chatgpt",
		UID:         uid,
		Nickname:    chatgptNickname(me, token, uid, prev.nickname),
		AccessToken: token,
		Cookies:     cookies,
		DeviceID:    deviceID,
		// 真实到期时刻：解 access token 的 JWT exp；解不出来留 0（不臆造远期值）。
		ExpiresAt: chatgpt.JWTExp(token),
		Extra:     chatgptExtra(token, me),
		FilePath:  filepath.Join(a.cfg.AuthDir, "chatgpt-"+uid+".json"),
	}
}

// chatgptAuthError 把校验失败的上游错误翻成可行动的文案。
func chatgptAuthError(err error) error {
	var ue *provider.Error
	if !errors.As(err, &ue) {
		return fmt.Errorf("上游校验凭据失败（网络/代理不可达？本渠道必须能连通 chatgpt.com）：%w", err)
	}
	switch {
	case ue.Kind == provider.ErrSessionDead:
		return fmt.Errorf("上游判定这组凭据未登录：Cookie 与 Authorization 必须来自**同一个已登录会话**，"+
			"请重新从 chatgpt.com 的 DevTools 复制两段后重试（%v）", err)
	case ue.Kind == provider.ErrAccountFault:
		return fmt.Errorf("上游风控判定异常活动，凭据已通过校验但不被采信："+
			"请换出口代理后重试（同一组凭据重复提交只会放大风控命中面）（%v）", err)
	case ue.Status == 403:
		return fmt.Errorf("上游 403：本渠道必须能连通 chatgpt.com，**多半是没配代理**（HTTPS_PROXY / HTTP_PROXY）"+
			"或代理出口被地区限制（%v）", err)
	}
	return fmt.Errorf("上游校验凭据失败：%w", err)
}

// chatgptUID 决定账号 uid：优先上游 /backend-api/me 的 id，退回 access token 里的用户 id。
func chatgptUID(me *chatgpt.UserInfo, token string) string {
	if me != nil && strings.TrimSpace(me.ID) != "" {
		return strings.TrimSpace(me.ID)
	}
	if u := chatgpt.JWTUserID(token); u != "" {
		return u
	}
	return ""
}

// chatgptNickname 决定保存凭据时写的昵称：用户改过的 > 上游身份 > uid 尾号。
func chatgptNickname(me *chatgpt.UserInfo, token, uid, prev string) string {
	def := chatgptDefaultNickname(uid)
	if p := strings.TrimSpace(prev); p != "" && p != def {
		return p
	}
	if me != nil {
		if n := strings.TrimSpace(me.Name); n != "" {
			return n
		}
		if e := strings.TrimSpace(me.Email); e != "" {
			return e
		}
	}
	if n := chatgpt.JWTName(token); n != "" {
		return n
	}
	if email, _, _, _, _ := chatgpt.JWTInfo(token); email != "" {
		return email
	}
	return def
}

// chatgptDefaultNickname 是占位昵称（「ChatGPT Web ab12ef」），同时是「用户没改过名字」的判据。
func chatgptDefaultNickname(uid string) string {
	tail := chatgptUIDTail(uid)
	if tail == "" {
		return "ChatGPT Web"
	}
	return "ChatGPT Web " + tail
}

// chatgptUIDTail 取 uid 尾 6 位。
func chatgptUIDTail(uid string) string {
	s := strings.TrimSpace(uid)
	if len(s) <= 6 {
		return s
	}
	return s[len(s)-6:]
}

// chatgptExtra 组装 Extra 里的身份字段：accountId 决定上游 ChatGPT-Account-Id 头，email 供排障。
func chatgptExtra(token string, me *chatgpt.UserInfo) map[string]string {
	email, _, accID, _, _ := chatgpt.JWTInfo(token)
	extra := map[string]string{}
	if accID != "" {
		extra["accountId"] = accID
	}
	if me != nil {
		if e := strings.TrimSpace(me.Email); e != "" {
			email = e
		}
	}
	if email != "" {
		extra["email"] = email
	}
	return extra
}

// chatgptPrev 是「同 uid 已入库账号」的只读快照。
type chatgptPrev struct {
	seen     bool
	nickname string
}

func (a *App) chatgptPrevNickname(uid string) chatgptPrev {
	existing, err := auth.LoadChatGPTDir(a.cfg.AuthDir)
	if err != nil {
		return chatgptPrev{}
	}
	for _, e := range existing {
		if e != nil && e.UID == uid {
			return chatgptPrev{seen: true, nickname: e.Nickname}
		}
	}
	return chatgptPrev{}
}

// ---------- 自定义模型渠道 ----------

// isCustomChannel 判定该分组是否自定义渠道（运行时标记或配置里存在同名渠道）。
func (a *App) isCustomChannel(group string) bool {
	a.runtimesMu.RLock()
	rt := a.runtimes[provider.Kind(group)]
	a.runtimesMu.RUnlock()
	if rt != nil && rt.Custom {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, cc := range a.cfg.CustomChannels {
		if strings.EqualFold(cc.Name, group) {
			return true
		}
	}
	return false
}

// UpdateCustomRuntimes 以新表替换全部自定义运行时（内建渠道不受影响）。
func (a *App) UpdateCustomRuntimes(customRts map[provider.Kind]*Runtime) {
	a.runtimesMu.Lock()
	defer a.runtimesMu.Unlock()
	for k, rt := range a.runtimes {
		if rt != nil && rt.Custom {
			delete(a.runtimes, k)
		}
	}
	for k, rt := range customRts {
		rt.Custom = true
		a.runtimes[k] = rt
	}
}

// SetCustomChannelsSyncer 注入自定义渠道热更新回调（保存配置后重建运行时）。
func (a *App) SetCustomChannelsSyncer(fn func([]custom.ChannelConfig)) {
	a.mu.Lock()
	a.customSyncer = fn
	a.mu.Unlock()
}

// ListCustomChannels 返回脱敏后的自定义渠道配置（密钥只留头尾，供面板回显）。
func (a *App) ListCustomChannels() []custom.ChannelConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]custom.ChannelConfig, len(a.cfg.CustomChannels))
	copy(out, a.cfg.CustomChannels)
	for i := range out {
		out[i].APIKey = maskCustomKey(out[i].APIKey)
	}
	return out
}

// SetCustomChannels 保存自定义渠道配置：校验 -> 找回脱敏密钥 -> 落盘 -> 热更新运行时。
//
// 脱敏形态（含 …/••）视为「未改动」，按渠道名找回原密钥 —— 否则面板一保存就把真 Key 覆盖成掩码。
func (a *App) SetCustomChannels(in []custom.ChannelConfig) error {
	seen := map[string]bool{}
	for i := range in {
		if isMaskedCustomKey(in[i].APIKey) {
			in[i].APIKey = ""
		}
		if err := in[i].Validate(); err != nil {
			return err
		}
		if seen[in[i].Name] {
			return fmt.Errorf("重复的渠道标识 %q", in[i].Name)
		}
		seen[in[i].Name] = true
	}

	a.mu.Lock()
	prev := map[string]string{}
	for _, cc := range a.cfg.CustomChannels {
		prev[strings.ToLower(cc.Name)] = cc.APIKey
	}
	for i := range in {
		if in[i].APIKey != "" {
			continue
		}
		if k := prev[strings.ToLower(in[i].Name)]; k != "" {
			in[i].APIKey = k
		}
	}
	a.cfg.CustomChannels = in
	syncer := a.customSyncer
	cfg := a.cfg
	a.mu.Unlock()

	if err := config.Save(cfg, a.cfgPath); err != nil {
		return fmt.Errorf("保存配置失败：%w", err)
	}
	if syncer != nil {
		syncer(in)
	}
	log.Printf("自定义渠道配置已更新：共 %d 个渠道", len(in))
	return nil
}

// ProbeCustomModels 向自定义渠道的 /models 探一次（用户主动点「导入模型」时才调）。
func (a *App) ProbeCustomModels(base, apiKey string) ([]string, error) {
	apiKey = strings.TrimSpace(apiKey)
	if isMaskedCustomKey(apiKey) {
		apiKey = "" // 脱敏值不能拿去请求：交给调用方按名字找回真 Key
	}
	return custom.ProbeModels(context.Background(), base, apiKey, 30*time.Second)
}

const maskedCustomMark = "…"

// maskCustomKey 密钥脱敏：短 Key 全遮，长 Key 只露头 8 尾 4。
func maskCustomKey(key string) string {
	r := []rune(strings.TrimSpace(key))
	if len(r) == 0 {
		return ""
	}
	if len(r) <= 12 {
		return maskedCustomMark
	}
	return string(r[:8]) + maskedCustomMark + string(r[len(r)-4:])
}

// isMaskedCustomKey 判定一个值是脱敏形态（保存时视为「未改动」）。
func isMaskedCustomKey(s string) bool {
	return strings.Contains(s, maskedCustomMark) || strings.Contains(s, "••")
}

// ---------- 豆包：扫码登录 ----------

// StartDoubaoQRLogin 发起豆包扫码登录：服务端向 passport 申请二维码，面板用 <img>
// 显示，用户用豆包 App 扫码确认后服务端自己收 Cookie 并落盘。
func (a *App) StartDoubaoQRLogin() error {
	a.muDoubaoLogin.Lock()
	defer a.muDoubaoLogin.Unlock()
	if a.doubaoLogin != nil {
		switch a.doubaoLogin.State() {
		case logindoubao.StatePending, logindoubao.StateScanned:
			return errors.New("已有豆包扫码登录进行中，请在手机上完成确认，或先取消")
		}
	}
	sess, err := logindoubao.Start(func(r logindoubao.Result) error {
		_, _, werr := a.SubmitDoubaoCookie(r.Cookie)
		return werr
	})
	if err != nil {
		return err
	}
	a.doubaoLogin = sess
	return nil
}

// GetDoubaoQRLoginStatus 查询扫码登录状态。
func (a *App) GetDoubaoQRLoginStatus() map[string]any {
	a.muDoubaoLogin.Lock()
	sess := a.doubaoLogin
	a.muDoubaoLogin.Unlock()
	if sess == nil {
		return map[string]any{"state": "idle"}
	}
	return sess.Snapshot()
}

// CancelDoubaoQRLogin 取消扫码登录。
func (a *App) CancelDoubaoQRLogin() error {
	a.muDoubaoLogin.Lock()
	sess := a.doubaoLogin
	a.muDoubaoLogin.Unlock()
	if sess == nil {
		return errors.New("没有进行中的豆包登录")
	}
	sess.Cancel()
	return nil
}

// SubmitDoubaoCookie 校验并保存一份豆包登录 Cookie（扫码与手工粘贴共用）。
//
// 校验判据是额度接口能通（doubao.VerifyCookie），不是「Cookie 里有没有 sessionid」。
func (a *App) SubmitDoubaoCookie(raw string) (string, string, error) {
	cookie := doubao.NormalizeCookie(raw)
	if cookie == "" {
		return "", "", errors.New("Cookie 不能为空")
	}
	if doubao.SessionIDOf(cookie) == "" {
		return "", "", errors.New("Cookie 里没有 sessionid（请从豆包网页登录态里复制完整 Cookie）")
	}
	uid := doubao.UIDOfCookie(cookie)

	warn := ""
	prevNick := ""
	if existing, lerr := auth.LoadDoubaoDir(a.cfg.AuthDir); lerr == nil {
		for _, e := range existing {
			if e.UID == uid {
				warn = fmt.Sprintf("这个豆包账号（%s）已经添加过了，本次会用新 Cookie 更新它。", shortUID(uid))
				prevNick = e.Nickname
				break
			}
		}
	}
	nick := prevNick
	if strings.HasPrefix(nick, doubaoNickPrefix) || nick == "" {
		nick = doubaoNickname(uid)
	}

	if verr := doubao.VerifyCookie(cookie); verr != nil {
		return "", "", fmt.Errorf("豆包登录态校验未通过：%v", verr)
	}

	_ = os.MkdirAll(a.cfg.AuthDir, 0o755)
	// 设备指纹：每次登录生成新的一套（不复用旧身份的风控分），并随凭据持久化。
	devID, webID, fp := doubao.GenerateDeviceParams()
	da := &auth.Auth{
		Kind:        "doubao",
		UID:         uid,
		Nickname:    nick,
		AccessToken: cookie,
		// Cookie 无过期概念：远期值，0 会让 NeedsRefresh 恒真
		ExpiresAt: doubaoFarFutureExpiry(),
		FilePath:  filepath.Join(a.cfg.AuthDir, "doubao-"+uid+".json"),
		Extra: map[string]string{
			doubao.ExtraCookie:   cookie,
			doubao.ExtraDeviceID: devID,
			doubao.ExtraWebID:    webID,
			doubao.ExtraFP:       fp,
		},
	}
	if err := da.SaveAtomic(); err != nil {
		return "", "", fmt.Errorf("保存豆包凭据失败：%w", err)
	}
	// 日志零 token：只打 uid，绝不打 Cookie
	log.Printf("doubao 账号已添加（扫码/粘贴）uid=%s", uid)
	a.reloadAccounts()
	a.afterAccountAdded(provider.Doubao)
	a.safeGo(func() { a.firstCheckinDoubao(uid) })
	return uid, warn, nil
}

// doubaoFarFutureExpiry 远期过期时间（Cookie 无过期概念；0 会让 NeedsRefresh 恒真）。
func doubaoFarFutureExpiry() int64 { return time.Now().AddDate(80, 0, 0).Unix() }

const doubaoNickPrefix = "豆包账号"

func doubaoNickname(uid string) string {
	if len(uid) <= 6 {
		return doubaoNickPrefix
	}
	return doubaoNickPrefix + " " + uid[len(uid)-6:]
}

// firstCheckinDoubao 登录后补一次签到（异步，失败只记日志不阻塞）。
func (a *App) firstCheckinDoubao(uid string) {
	if !a.CheckinEnabled() {
		return
	}
	rt := a.runtime(provider.Doubao)
	if rt == nil || rt.Pool == nil {
		return
	}
	acct := rt.Pool.AuthByUID(uid)
	if acct == nil {
		return
	}
	rep, err := rt.Upstream.(provider.CheckinReporter).DailyCheckinReport(acct)
	if err != nil {
		log.Printf("doubao 首次签到失败 uid=%s err=%v", uid, err)
		return
	}
	log.Printf("doubao 首次签到完成 uid=%s status=%s msg=%s", uid, rep.Status, rep.Msg)
}

// StartGLMAutoLogin 发起智谱清言自动登录：拉起独立 profile 的浏览器，
// 用户在真实浏览器里登录，后台经 CDP 自动捕获 Cookie。
//
// 返回后立即进入 pending；前端轮询 GetGLMAutoLoginStatus 获知结果。
func (a *App) StartGLMAutoLogin() error {
	a.muGLMLogin.Lock()
	defer a.muGLMLogin.Unlock()
	if a.glmLogin != nil {
		if st, _ := a.glmLogin.Status(); st == "pending" {
			return errors.New("已有智谱清言登录流程进行中，请先在浏览器完成登录或取消")
		}
	}
	sess, err := loginglm.AutoLogin(a.cfg.AuthDir, func(r loginglm.Result) {
		// 落盘成功后重载账号池（在后台 goroutine 里执行）
		a.reloadAccounts()
		a.afterAccountAdded(provider.GLM)
		log.Printf("glm 自动登录完成，账号池已重载 uid=%s", r.UID)
	})
	if err != nil {
		return err
	}
	a.glmLogin = sess
	return nil
}

// GetGLMAutoLoginStatus 查询自动登录状态。
// 返回 status（idle/pending/success/failed/cancelled）、错误信息与成功时的 uid。
func (a *App) GetGLMAutoLoginStatus() map[string]any {
	a.muGLMLogin.Lock()
	sess := a.glmLogin
	a.muGLMLogin.Unlock()
	if sess == nil {
		return map[string]any{"status": "idle"}
	}
	status, err := sess.Status()
	out := map[string]any{"status": status}
	if err != nil {
		out["error"] = err.Error()
	}
	if r, ok := sess.Result(); ok {
		out["uid"] = r.UID
		out["nickname"] = r.Nickname
	}
	return out
}

// CancelGLMAutoLogin 取消自动登录并关闭浏览器。
func (a *App) CancelGLMAutoLogin() error {
	a.muGLMLogin.Lock()
	sess := a.glmLogin
	a.muGLMLogin.Unlock()
	if sess == nil {
		return errors.New("没有进行中的智谱清言登录")
	}
	sess.Cancel()
	return nil
}

// StartOfficeAceLogin 发起 OfficeAce 自助登录（华为云 OAuth 授权码 + PKCE + DPoP）。
// 返回待打开的授权 URL；后台轮询完成登录并落盘。前端轮询 GetOfficeAceLoginStatus。
//
// 不在服务端开浏览器（#143）：授权页由前端 window.open 在「用户正在使用的设备」打开
// —— 捕获走云端轮询 state→code，与授权页在哪台设备打开无关；服务端弹窗对局域网用户
// 不可见，反而造成「点了没反应」的困惑。前端有「复制链接」兜底。
//
// 并发约定（2026-10-17 修）：只有「进行中」的会话才拒绝新请求；已进入终态的旧会话
// 必须**先清空再解锁**，否则并发的状态轮询会读到上一轮的 done/failed，把用户新点的
// 「新增账号」直接顶成旧终态（表现为「点了没反应」）。
func (a *App) StartOfficeAceLogin() (string, error) {
	a.muOALogin.Lock()
	// 必须 defer 释放：本函数有三条返回路径（已有流程 / 启动失败 / 成功），
	// 早期版本在**成功路径**漏了 Unlock，导致 muOALogin 被永久持有
	// ——此后 GetOfficeAceLoginStatus / CancelOfficeAceLogin / 再次 Start 全部阻塞，
	// 前端轮询超时后把「账号已添加成功」误报成「登录失败」，只能重启进程恢复。
	defer a.muOALogin.Unlock()
	if a.oaLogin != nil {
		if st, _ := a.oaLogin.Status(); oaLoginActive(st) {
			return a.oaLogin.URL(), errors.New("已有 OfficeAce 登录流程进行中，请先完成或取消")
		}
		// 上一轮已到终态：清空，让本次新建的会话立刻成为唯一可见状态。
		// 刻意在上锁期间清空 —— 否则并发的 GetOfficeAceLoginStatus 会读到旧会话。
		a.oaLogin = nil
	}
	sess, err := officeace.StartLogin(a.cfg.AuthDir, func(r officeace.LoginResult) {
		a.reloadAccounts()
		a.afterAccountAdded(provider.OfficeAce)
		log.Printf("officeace 自助登录完成，账号池已重载 uid=%s", r.UID)
	})
	if err != nil {
		return "", err
	}
	a.oaLogin = sess
	// 不在服务端开浏览器：授权页由前端 window.open 在「用户正在使用的设备」打开
	//（捕获走云端轮询 state→code，与授权页在哪台设备打开无关；服务端弹窗对
	// 局域网用户不可见，反而造成「点了没反应」的困惑）。前端有复制链接兜底。
	return sess.URL(), nil
}

// GetOfficeAceLoginStatus 查询 OfficeAce 自助登录状态。
// GetOfficeAceLoginStatus 查询 OfficeAce 自助登录状态。
func (a *App) GetOfficeAceLoginStatus() officeAceLoginStatus {
	a.muOALogin.Lock()
	sess := a.oaLogin
	a.muOALogin.Unlock()
	if sess == nil {
		return officeAceLoginStatus{Status: "idle"}
	}
	status, err := sess.Status()
	out := officeAceLoginStatus{Status: status}
	if status == "" {
		// 会话刚建立、run() 还没写首个状态：按「进行中」上报，避免前端误判成空闲。
		out.Status = "pending"
	}
	if err != nil {
		out.Error = err.Error()
	}
	if r, ok := sess.Result(); ok {
		out.UID = r.UID
		out.Nickname = r.Nickname
	}
	return out
}

// CancelOfficeAceLogin 取消 OfficeAce 自助登录。
func (a *App) CancelOfficeAceLogin() error {
	a.muOALogin.Lock()
	sess := a.oaLogin
	a.muOALogin.Unlock()
	if sess == nil {
		return errors.New("没有进行中的 OfficeAce 登录")
	}
	sess.Cancel()
	return nil
}

// officeAceLoginStatus OfficeAce 自助登录状态（**单一来源**：前端读的字段名以此为准）。
//
// 字段契约（app.js 的 startOfficeAcePoll 依赖它）：
//
//	status: pending | exchanging | done | failed | expired | canceled | idle
//	可选 error / uid / nickname / warning
//
// 历史：这里原先返回 map[string]any，字段名靠手写字符串维护 —— 改一个拼写前端就静默读不到
// （表现为「永远转圈」）。改成结构体后由 json 标签约束，并有静态断言测试锁死。
type officeAceLoginStatus struct {
	Status   string `json:"status"`
	Error    string `json:"error,omitempty"`
	UID      string `json:"uid,omitempty"`
	Nickname string `json:"nickname,omitempty"`
	AuthURL  string `json:"auth_url,omitempty"`
	Warning  string `json:"warning,omitempty"`
}

// oaLoginActive 该状态是否表示「流程进行中」（此时不允许再起一条）。
func oaLoginActive(st string) bool { return st == "pending" || st == "exchanging" }

// completeQwenWorkLogin 登录成功：写 auth 文件、重载账号池。
// 千问办公无签到活动（每日积分服务端被动发放），不做首次签到。
func (a *App) completeQwenWorkLogin(r loginqwenwork.Result) {
	log.Printf("qwenwork 登录成功 uid=%s nickname=%s expires_in=%d refresh_token=%t",
		r.UID, r.Nickname, r.ExpiresIn, r.RefreshToken != "")
	fp, err := loginqwenwork.SaveAuth(a.cfg.AuthDir, r)
	if err != nil {
		log.Printf("qwenwork 登录保存凭证失败 uid=%s err=%v", r.UID, err)
		return
	}
	log.Printf("qwenwork 登录凭证已保存 uid=%s file=%s", r.UID, filepath.Base(fp))
	a.reloadAccounts()
	a.finishLogin()
	a.afterAccountAdded(provider.QwenWork)
	// 首屏初始化（顺序敏感，串行执行）：
	// 1) 刷新余额 —— 若 Poll 兑换的首个 token 无效（实测 OAuth 兑换 token 调 /user/info
	//    会 401 invalid-credential），refreshIfSessionDead 会自动换新 token；
	// 2) 之后再用有效 token 拉昵称兜底（Poll 兑换的 JWT 实测无 username 字段，
	//    refresh 后的 device_token 才有），写回 auth 文件，否则面板显示 hex uid。
	a.safeGo(func() {
		var nickname = r.Nickname
		if remain, err := a.RefreshCredits(r.UID); err != nil {
			log.Printf("qwenwork 新账号积分获取失败 %s: %v", r.Nickname, err)
		} else {
			log.Printf("qwenwork 新账号积分获取完成 %s: %d", r.Nickname, remain)
		}
		if nickname == "" {
			rt := a.runtime(provider.QwenWork)
			if rt == nil || rt.Upstream == nil {
				return
			}
			au := rt.Pool.AuthByUID(r.UID)
			if au == nil {
				return
			}
			qw, ok := rt.Upstream.(*qwenwork.Client)
			if !ok {
				return
			}
			if nick, nerr := qw.FetchNickname(au); nerr == nil && nick != "" {
				nickname = nick
				au.Nickname = nick // AuthByUID 返回池内指针，改字段即生效；SaveAtomic 自带锁
				_ = au.SaveAtomic()
				log.Printf("qwenwork 昵称兜底成功 uid=%s nickname=%s", r.UID, nick)
			} else if nerr != nil {
				log.Printf("qwenwork 昵称兜底失败 uid=%s err=%v", r.UID, nerr)
			}
		}
	})
}

func (a *App) finishLogin() {
	a.muLogin.Lock()
	a.loginBusy = false
	a.loginCtx, a.loginCancel, a.loginClient = nil, nil, nil
	a.loginKind = ""
	a.loginOpenMode = ""
	a.loginStartedAt = time.Time{}
	a.muLogin.Unlock()
}

// reloadAccounts 用 auths 目录最新文件对齐账号池。
// 注意：oczen 与 kilo 不在此列——已移除渠道不再有账号池，
// SyncToDir 会因「目录扫描不到」而把它从池里剔除，故只能由 main 装配时注入一次。
func (a *App) reloadAccounts() {
	if rt := a.runtime(provider.WorkBuddy); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadWorkBuddyDir(a.cfg.AuthDir, a.cfg.Region)
		if err != nil {
			log.Printf("reload workbuddy accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.TraeWork); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadTraeDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload traework accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Qoder); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadQoderDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload qoder accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.QoderCN); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadQoderCNDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload qodercn accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.QoderCOM); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadQoderCOMDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload qodercom accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.WorkBuddyAI); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadWorkBuddyAiDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload workbuddyai accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Minimax); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadMinimaxDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload minimax accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.LobsterAI); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadLobsterAIDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload lobsterai accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	for _, ms := range []struct {
		kind provider.Kind
		load func(string) ([]*auth.Auth, error)
	}{
		{provider.ModelScope, auth.LoadModelscopeDir},
		{provider.ModelScopeAI, auth.LoadModelscopeAIDir},
	} {
		if rt := a.runtime(ms.kind); rt != nil && rt.Pool != nil {
			auths, err := ms.load(a.cfg.AuthDir)
			if err != nil {
				log.Printf("reload %s accounts: %v", ms.kind, err)
			} else {
				rt.Pool.SyncToDir(auths)
			}
		}
	}
	if rt := a.runtime(provider.ZCode); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadZCodeDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload zcode accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Gemini); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadGeminiDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload gemini accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.CodeArts); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadCodeArtsDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload codearts accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.GLM); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadGLMDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload glm accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.QwenWork); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadQwenWorkDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload qwenwork accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	// 导入型 / 浏览器授权登录渠道：凭据由「从本机客户端导入」或「小浣熊浏览器授权登录」写入 auths/，
	// 添加后必须一并重载——否则新账号要等下次重启才进池，面板账号列表与 /v1/models 都看不到它。
	if rt := a.runtime(provider.Raccoon); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadRaccoonDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload raccoon accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Loomy); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadLoomyDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload loomy accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.MonkeyCode); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadMonkeyCodeDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload monkeycode accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	// OfficeAce：华为云果办，凭据由面板「浏览器登录」或「从客户端导入」写入 auths/。
	// 两条添加路径（OAuth onDone / importOfficeAce）都依赖本分支把新账号同步进池，
	// 缺了它账号要等 daemon 重启才出现（R34/R41 家族的「声明了却没接线」）。
	if rt := a.runtime(provider.Cline); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadClineDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload cline accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Doubao); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadDoubaoDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload doubao accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Comate); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadComateDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload comate accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.Lingxi); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadLingxiDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload lingxi accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.TeleAgent); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadTeleAgentDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload teleagent accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.DeepAI); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadDeepAIDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload deepai accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.ChatGPT); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadChatGPTDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload chatgpt accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
	if rt := a.runtime(provider.OfficeAce); rt != nil && rt.Pool != nil {
		auths, err := auth.LoadOfficeAceDir(a.cfg.AuthDir)
		if err != nil {
			log.Printf("reload officeace accounts: %v", err)
		} else {
			rt.Pool.SyncToDir(auths)
		}
	}
}

// CheckinAccount 单个账号立即签到。
func (a *App) CheckinAccount(uid string) (scheduler.CheckinResult, error) {
	rt, _ := a.findRuntimeAuth(uid)
	if rt == nil || rt.Scheduler == nil {
		return scheduler.CheckinResult{}, fmt.Errorf("unknown account %s", uid)
	}
	if a.noExplicitCheckinKind(rt.Kind) {
		if rt.Kind == provider.WorkBuddyAI {
			return scheduler.CheckinResult{}, fmt.Errorf("workbuddyai 渠道无需手动签到，已定时自动领取日活奖励")
		}
		return scheduler.CheckinResult{}, fmt.Errorf("%s 渠道不支持手动签到", rt.Kind)
	}
	res, err := rt.Scheduler.CheckinAccount(uid)
	if err != nil {
		log.Printf("checkin failed uid=%s err=%v", uid, err)
		return res, err
	}
	log.Printf("checkin uid=%s ok=%t retryable=%t msg=%s remain=%d has_remain=%t", uid, res.OK, res.Retryable, res.Msg, res.Remain, res.HasRemain)
	return res, nil
}

// SetAccountCheckinDisabled 暂停/恢复某账号的签到（账号级签到控制）。
// 不复用 SetAccountDisabled：后者会连 API 路由一起停用，这里只停签到。
func (a *App) SetAccountCheckinDisabled(uid string, disabled bool) error {
	rt, _ := a.findRuntimeAuth(uid)
	if rt == nil || rt.Pool == nil {
		return fmt.Errorf("unknown account %s", uid)
	}
	rt.Pool.SetCheckinDisabled(uid, disabled)
	log.Printf("account checkin disabled=%t uid=%s", disabled, uid)
	return nil
}

// CheckinAll 全部账号立即签到。
func (a *App) CheckinAll() []scheduler.CheckinResult {
	results := make([]scheduler.CheckinResult, 0)
	for _, rt := range a.runtimesSnapshot() {
		// 别名渠道复用同一 Pool 且无独立 Scheduler：计入会重复签到同一批账号。
		if rt == nil || rt.Pool == nil || rt.Scheduler == nil || rt.Alias {
			continue
		}
		if a.noExplicitCheckinKind(rt.Kind) { // 无签到活动渠道，跳过
			continue
		}
		for _, st := range rt.Pool.List() {
			if st.Disabled {
				results = append(results, scheduler.CheckinResult{UID: st.UID, Msg: "账号已禁用"})
				continue
			}
			res, err := rt.Scheduler.CheckinAccount(st.UID)
			if err != nil {
				res = scheduler.CheckinResult{UID: st.UID, Msg: err.Error()}
			}
			results = append(results, res)
		}
	}
	ok, paused := 0, 0
	for _, r := range results {
		if r.Paused {
			paused++
		} else if r.OK {
			ok++
		}
	}
	log.Printf("批量签到完成：total=%d ok=%d paused=%d failed=%d", len(results), ok, paused, len(results)-ok-paused)
	return results
}

// CreditRefreshInterval 积分自动刷新间隔。
// 无签到活动的渠道（如 WorkBuddy 国际版）积分不随签到更新，
// 若不定期刷新：面板长期显示旧值（新账号则一直为 0），
// 且 pool 选号用的「最早到期时刻」会因此长期陈旧而选错账号（上游 R112 起它是唯一排序键）。
//
// 2026-10-20 由 30min 调到 10min（上游用户要求）：代价是每账号的
// UserResourceDetail 请求数与 state.json 落盘次数 ×3，换来「到期时刻已过」更快被纠正
// （过期后该账号必须靠下一次刷新才会从队首退到余额兜底组）。
const CreditRefreshInterval = 10 * time.Minute

// refreshIfSessionDead 上游报「登录态失效」时刷新一次 token 并写回，返回是否已刷新。
//
// 为何不能只依赖 NeedsRefresh：它比的是本地 expiresAt，而本地时钟可能是错的——
// 例如 token 已在别处（另一实例/客户端）被轮换、或上次刷新后未落盘，
// 此时本地仍显示「有效」而上游已拒绝 → 不刷新就永久卡在 401（积分恒为 0、明细恒为空）。
// 故必须对 401 本身做一次「刷新 + 重试」。
func (a *App) refreshIfSessionDead(rt *Runtime, au *auth.Auth, usedToken string, err error) bool {
	var ue *provider.Error
	if !errors.As(err, &ue) || ue.Kind != provider.ErrSessionDead {
		return false
	}
	if au.RefreshTokenValue() == "" {
		return false
	}
	log.Printf("session dead, refreshing platform=%s uid=%s", rt.Kind, au.UID)
	// 单飞：同一账号的并发 401 只放一次刷新出去（同一 refresh_token 被并发消费必然一方冲突）。
	// 此处刻意不做 NeedsRefresh 重检 —— session 已被上游作废，而本地 expiresAt 可能还没到期。
	rerr := provider.RefreshOnce(au, func() error {
		// 迟到的 401 可能来自刚轮换掉的旧令牌。
		if au.AccessTokenValue() != usedToken {
			return nil
		}
		if err := rt.Upstream.RefreshToken(au); err != nil {
			return err
		}
		// 刷新成功必须落盘：否则下次启动又拿旧 token，重回 401。
		if serr := au.SaveAtomic(); serr != nil {
			log.Printf("session dead refresh save failed platform=%s uid=%s err=%v", rt.Kind, au.UID, serr)
		}
		return nil
	})
	if rerr != nil {
		// 把刷新失败的原因带到上层：此前只打日志，面板只显示上游 401 原文，
		// 用户无法区分「网络抖一下重试即可」与「会话被吊销必须重新登录」。
		// 典型吊销形态（2026-10-17 实测）：
		//   code 12153 / invalid_grant: Session doesn't have required client
		// 这种重试永远不会成功，必须明说。
		log.Printf("session dead refresh failed platform=%s uid=%s err=%v", rt.Kind, au.UID, rerr)
		return false
	}
	return true
}

// creditSnapshot 实时拉取明细并算出「可消耗余额」「临期额度」「不可消耗余额」三口径，
// 成功即回写 pool 快照 + ledger 差分。三者同源于 UserResourceDetail 的单次响应：remain 即
// pool 路由口径的可消耗余额，临期额度为其中本仓可配天数内到期的部分（config.ExpiringThresholdDays()，
// 面板自定义天数；**仅展示**，上游 R112 起不参与选号），不可消耗部分由条目的 Usable 标记
// 汇总得到（渠道不区分专用池时为 0；渠道不下发到期时间时临期为 0，如 Qoder）。
// 同一响应里还算出「最早到期时刻」一并写入 pool——那是 Pick() 的唯一排序键。
// 遇 401 自动刷新 token 并重试一次（见 refreshIfSessionDead）。
//
// 顶层（卡片/汇总条/Pick 选号）与明细弹层从此同源：旧实现里 pool 快照只被「刷新事件」
// （手动刷新/全部刷新/30min 自动循环）更新，而明细是 hover 时的实时值，两者必然相差
// 区间内消耗量——面板「同屏两个数字对不上」实为时差而非上游口径问题（已实测同响应内
// 上游汇总字段==明细池相加）。hover 明细也回写后，弹层展开那一刻全屏数字同源于同一响应。
func (a *App) creditSnapshot(rt *Runtime, au *auth.Auth) (remain int64, items []provider.ResourceItem, expiring, unusable int64, err error) {
	if _, ok := rt.Upstream.(provider.RefreshLeadProvider); ok && au.RefreshTokenValue() != "" {
		if err := provider.RenewIfNeeded(au, rt.Upstream, 10*time.Minute); err != nil {
			log.Printf("credit token refresh failed platform=%s uid=%s err=%v", rt.Kind, au.UID, err)
			var pe *provider.Error
			if au.NeedsRefresh(0) || (errors.As(err, &pe) && pe.Kind == provider.ErrSessionDead) {
				return 0, nil, 0, 0, err
			}
		}
	}
	usedToken := au.AccessTokenValue()
	remain, items, err = rt.Upstream.UserResourceDetail(au)
	if err != nil && a.refreshIfSessionDead(rt, au, usedToken, err) {
		remain, items, err = rt.Upstream.UserResourceDetail(au)
	}
	if err != nil {
		return 0, nil, 0, 0, err
	}
	_, unusable = provider.Summarize(items)
	// 临期额度：按用户配置的自然日窗口统计；次日 00:00 失效算今日，仅作展示。
	// R112 起**仅展示**（面板三口径/汇总条），不参与选号——选号用下面的 earliest。
	now := time.Now()
	expiring = provider.ExpiringWithinDays(items, a.cfg.ExpiringThresholdDays(), now)
	// 最早到期时刻：Pick() 的第一排序键（R112）。ok=false（如 Qoder 不下发到期时间）
	// 时返回零值，pool 会把它排到「有到期信息」的账号之后按余额兜底。
	earliest, _ := provider.EarliestExpire(items, now)
	// 差分记账：与上次快照对比产出 earn/spend/expire 流水（锦上添花，失败不干扰）
	// 积分流水只记「积分口径」的余额变化：token 计量渠道（credits_unit="token"）的 remain
	// 是 token 数，记进积分流水会污染统计（2026-10-17 用户实测报告）。
	// Token 用量本身另有 token 流水（按请求实测计量），不受影响。
	if a.ledger != nil && a.creditsUnit(rt.Kind.String()) == "" {
		a.ledger.DiffCredits(rt.Kind.String(), au.UID, remain, items)
	}
	rt.Pool.SetCreditDetail(au.UID, remain, expiring, unusable, earliest)
	return remain, items, expiring, unusable, nil
}

// creditTotals 取三口径小计（不含 items），并在同一响应上喂入运行统计的最近临期。
func (a *App) creditTotals(rt *Runtime, au *auth.Auth) (usable, expiring, unusable int64, err error) {
	remain, items, expiring, unusable, err := a.creditSnapshot(rt, au)
	if err != nil {
		return 0, 0, 0, err
	}
	// 运行统计：账号最近临期喂入（复用同一响应的 items，免二次上游调用）
	a.applyExpiryFromItems(au.UID, items)
	// 余额采样：只在积分口径的渠道记录，避免把 Token 计数混进积分曲线。
	if a.ledger != nil && a.creditsUnit(rt.Kind.String()) != "token" {
		a.ledger.RecordBalance(rt.Kind.String(), au.UID, remain)
	}
	return remain, expiring, unusable, nil
}

// StartCreditAutoRefresh 后台定期刷新指定渠道的账号积分。
// 启动立即刷一次，之后每隔 interval 一次；单账号失败不影响其他账号。
func (a *App) StartCreditAutoRefresh(ctx context.Context, kinds []provider.Kind, interval time.Duration) {
	if interval <= 0 {
		interval = CreditRefreshInterval
	}
	a.bgRefresh.Add(1)
	go func() {
		defer a.bgRefresh.Done()
		refresh := func() {
			for _, k := range kinds {
				rt := a.runtime(k)
				// 别名渠道复用主渠道 Pool：纳入会重复刷新同一批账号。
				if rt == nil || rt.Pool == nil || rt.Upstream == nil || rt.Alias {
					continue
				}
				for _, st := range rt.Pool.List() {
					if st.Disabled {
						continue
					}
					au := rt.Pool.AuthByUID(st.UID)
					if au == nil {
						continue
					}
					// 支持提前续期的渠道在手动、自动和明细查询共用的 creditSnapshot 中处理。
					if _, ok := rt.Upstream.(provider.RefreshLeadProvider); !ok {
						if err := provider.RenewIfNeeded(au, rt.Upstream, 10*time.Minute); err != nil {
							log.Printf("credit auto-refresh token refresh failed platform=%s uid=%s err=%v", k, st.UID, err)
							if !errors.Is(err, provider.ErrRefreshSave) {
								continue
							}
						}
					}
					usable, expiring, unusable, err := a.creditTotals(rt, au)
					if err != nil {
						log.Printf("credit auto-refresh failed platform=%s uid=%s err=%v", k, st.UID, err)
						continue
					}
					log.Printf("credit auto-refresh platform=%s uid=%s remain=%d expiring=%d unusable=%d", k, st.UID, usable, expiring, unusable)
				}
			}
		}
		refresh() // 启动即刷：新账号不必等下一个周期
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				refresh()
			}
		}
	}()
}

// PricingRefreshInterval 模型列表与费率的后台自动刷新间隔。
// 两者都随上游变动，且面板依赖它们展示，故定期刷新保持新鲜。
const PricingRefreshInterval = 30 * time.Minute

// StartPricingAutoRefresh 后台定期刷新「模型列表 + 费率」。
// 启动立即刷一次：否则刚启动时费率缓存为空，面板下方全是 unknown，观感不佳。
// 之后每隔 interval 一次；取消 ctx 即停止。
func (a *App) StartPricingAutoRefresh(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = PricingRefreshInterval
	}
	a.bgRefresh.Add(1)
	go func() {
		defer a.bgRefresh.Done()
		// 启动即补拉一次：目录与倍率都在刷新内按 TTL 判断，
		// 新鲜缓存不会重复打上游。之后每 interval 检查一次过期项。
		a.RequestCatalogRefresh(false)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.RequestCatalogRefresh(false)
			}
		}
	}()
}

// RefreshCredits 刷新单个账号积分（返回可消耗余额）。
func (a *App) RefreshCredits(uid string) (int64, error) {
	rt, au := a.findRuntimeAuth(uid)
	if rt == nil || au == nil {
		return 0, fmt.Errorf("unknown account %s", uid)
	}
	// 注意：ZCode **不**在这里拒绝 —— 它的额度是 token 口径，同样需要刷新才能看到用量；
	// 它的数字由 credits_unit="token" 标注，不进积分小计与流水（见 creditsUnit）。
	log.Printf("credits refresh start platform=%s uid=%s", rt.Kind, uid)
	usable, expiring, unusable, err := a.creditTotals(rt, au)
	if err != nil {
		log.Printf("credits refresh failed platform=%s uid=%s err=%v", rt.Kind, uid, err)
		return 0, err
	}
	log.Printf("credits refresh success platform=%s uid=%s remain=%d expiring=%d unusable=%d", rt.Kind, uid, usable, expiring, unusable)
	return usable, nil
}

// RefreshAll 刷新全部账号积分，返回汇总（供托盘消息框 / Web UI）。
func (a *App) RefreshAll() RefreshSummary {
	a.refreshMu.Lock()
	if a.refreshing {
		a.refreshMu.Unlock()
		return RefreshSummary{Busy: true}
	}
	a.refreshing = true
	a.refreshMu.Unlock()
	defer func() {
		a.refreshMu.Lock()
		a.refreshing = false
		a.refreshMu.Unlock()
	}()
	sum := RefreshSummary{Platforms: map[string]PlatformSummary{}}
	for _, rt := range a.runtimesSnapshot() {
		// 别名渠道复用同一 Pool：计入会重复刷新同一批账号。
		if rt == nil || rt.Pool == nil || rt.Upstream == nil || rt.Alias {
			continue
		}
		// oczen / kilo 为已移除渠道，不会进入本循环。
		// （ZCode 要走刷新：它的额度是 token 口径，同样需要更新才能看到用量。）
		ps := PlatformSummary{Accounts: []AccountRefresh{}}
		for _, st := range rt.Pool.List() {
			au := rt.Pool.AuthByUID(st.UID)
			// 凭据可用性判据：accessToken 或 refreshToken 任一非空即可。
			// glm 的 accessToken 允许为空（凭据本体是 refresh_token，见 LoadGLMDir），
			// 只查 accessToken 会把它误判成「no token」而永不刷新。
			if au == nil || (au.AccessTokenValue() == "" && au.RefreshTokenValue() == "") {
				ps.Failed++
				ps.Accounts = append(ps.Accounts, AccountRefresh{UID: st.UID, OK: false, Msg: "no token"})
				continue
			}
			if usable, _, _, err := a.creditTotals(rt, au); err == nil {
				ps.OK++
				ps.Accounts = append(ps.Accounts, AccountRefresh{UID: st.UID, OK: true, Remain: usable})
			} else {
				ps.Failed++
				ps.Accounts = append(ps.Accounts, AccountRefresh{UID: st.UID, OK: false, Msg: shortErr(err)})
				log.Printf("credits refresh failed platform=%s uid=%s err=%v", rt.Kind, st.UID, err)
			}
		}
		sum.Total += ps.OK + ps.Failed
		sum.OK += ps.OK
		sum.Failed += ps.Failed
		sum.Platforms[rt.Kind.String()] = ps
	}
	return sum
}

// RefreshSummary 积分刷新汇总（托盘消息框内容）。
type RefreshSummary struct {
	Busy      bool                       `json:"busy"`
	Total     int                        `json:"total"`
	OK        int                        `json:"ok"`
	Failed    int                        `json:"failed"`
	Platforms map[string]PlatformSummary `json:"platforms"`
}

// PlatformSummary 单个渠道汇总。
type PlatformSummary struct {
	OK       int              `json:"ok"`
	Failed   int              `json:"failed"`
	Accounts []AccountRefresh `json:"accounts"`
}

// AccountRefresh 单账号刷新结果。
type AccountRefresh struct {
	UID    string `json:"uid"`
	OK     bool   `json:"ok"`
	Remain int64  `json:"remain"`
	Msg    string `json:"msg,omitempty"`
}

// RemoveAccount 删除账号（auth 文件 + 内存池）。
// oczen / kilo 已从代码移除；残留 state 目录不再被读取。
func (a *App) RemoveAccount(uid string) error {
	rt, au := a.findRuntimeAuth(uid)
	if rt == nil || au == nil {
		return fmt.Errorf("unknown account %s", uid)
	}
	if au.FilePath != "" {
		_ = os.Remove(au.FilePath)
	}
	rt.Pool.Remove(uid)
	// 目录/倍率缓存同样按账号删除：否则删号后仍会显示该账号的查询结果。
	a.catalog.remove(rt.Kind.String(), uid)
	log.Printf("已删除账号 %s", shortUID(uid))
	return nil
}

func (a *App) ResourceDetail(uid string) (remain int64, items []provider.ResourceItem, expiring, unusable int64, err error) {
	rt, au := a.findRuntimeAuth(uid)
	if rt == nil || au == nil || rt.Upstream == nil {
		return 0, nil, 0, 0, fmt.Errorf("unknown account %s", uid)
	}
	return a.creditSnapshot(rt, au)
}

func (a *App) SetCheckinTimes(times []string) error {
	minutes, err := config.ParseClockTimes(times)
	if err != nil {
		return err
	}
	clean := normalizeMinutes(minutes)
	if len(clean) == 0 {
		return errors.New("请至少保留一个签到时间")
	}
	formatted := make([]string, 0, len(clean))
	for _, m := range clean {
		formatted = append(formatted, fmt.Sprintf("%02d:%02d", m/60, m%60))
	}
	a.mu.Lock()
	a.cfg.Schedule.CheckinTimes = formatted
	a.cfg.Schedule.CheckinHours = nil
	err = config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	for _, rt := range a.runtimesSnapshot() {
		// 只推给「签到时刻跟随全局配置」的调度器。
		// 无条件广播会带来两个后果：显式配成 []int{} 的无签到渠道（qwenwork/
		// workbuddyai/zcode/gemini/glm）改过一次时间就获得签到任务，从此每天空跑
		// 必然失败的签到；Qoder 双区的固定 10:00 窗口（上游活动开放时刻）也会被覆盖。
		if rt != nil && rt.Scheduler != nil && rt.Scheduler.FollowsGlobalCheckin() {
			rt.Scheduler.SetCheckinMinutes(clean)
		}
	}
	log.Printf("自动签到时间已更新：%s", strings.Join(formatted, "、"))
	return nil
}

// SetExpiringDays 保存自定义临期展示窗口并同步调度器；不影响选号。
func (a *App) SetExpiringDays(days int) error {
	if days < 1 || days > config.MaxExpiringDays {
		return fmt.Errorf("临期阈值请输入 1-%d 天的整数", config.MaxExpiringDays)
	}
	a.mu.Lock()
	a.cfg.Schedule.ExpiringThresholdHours = days * 24
	a.cfg.ExpiringThresholdDur = time.Duration(days) * 24 * time.Hour
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	// 下发给调度器：签到路径会用同一个窗口重算 expiring 并写回 pool。
	for _, rt := range a.runtimesSnapshot() {
		if rt != nil && rt.Scheduler != nil {
			rt.Scheduler.SetExpiringDays(days)
		}
	}
	log.Printf("临期阈值已更新：%d 天", days)
	return nil
}

func (a *App) SetCheckinEnabled(on bool) error {
	a.mu.Lock()
	a.cfg.Features.CheckinEnabled = on
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	// 必须下发到正在跑的调度器：只改配置文件的话，本进程仍按旧时刻继续签到，
	// 用户以为关了、实际每天还在打上游。
	for _, rt := range a.runtimesSnapshot() {
		if rt != nil && rt.Scheduler != nil {
			rt.Scheduler.SetCheckinEnabled(on)
		}
	}
	log.Printf("纯签到已%s", map[bool]string{true: "开启", false: "关闭"}[on])
	return nil
}

// CheckinEnabled 报告纯签到总开关状态。
func (a *App) CheckinEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.Features.CheckinEnabled
}

// SetListen 修改 API 监听主机 + 端口：保存配置并热切换监听。
func (a *App) SetListen(host string, port int) error {
	if port <= 0 || port > 65535 {
		return fmt.Errorf("端口无效：%d", port)
	}
	next := config.Listen{Host: host, Port: port}

	a.mu.Lock()
	defer a.mu.Unlock()
	// 对外暴露（非环回地址）必须同时设置管理密码：否则局域网任何设备
	// 都可无凭据访问面板（含登录入口、退出按钮）。与 SetAdminPassword 互成先决。
	if requireRemoteAuth(next) && strings.TrimSpace(a.cfg.AdminPass) == "" {
		return errors.New("监听非 127.0.0.1 时必须先设置「管理密码」（设置面板中一并保存）")
	}
	if err := a.serveLocked(next.Addr()); err != nil {
		return fmt.Errorf("监听 %s 失败（可能被占用）：%v", next.Addr(), err)
	}
	a.cfg.Listen = next
	if err := config.Save(a.cfg, a.cfgPath); err != nil {
		log.Printf("save config after listen change: %v", err)
	}
	log.Printf("API 监听已切换至 %s", next.Addr())
	return nil
}

// halfWidthASCII 把全角 ASCII（！～，U+FF01–U+FF5E）与全角空格（U+3000）折成半角，
// 其余字符原样保留（含中文——由 validAdminPass 负责拒绝）。
//
// 为什么要折而不是直接拒：全角/半角是输入法状态决定的，同一个键位两种码位；
// 用户在全角状态下打 `Ｐａｓｓ` 与半角 `Pass` 是同一串字符，没必要为此报错。
func halfWidthASCII(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 0xff01 && r <= 0xff5e:
			b.WriteRune(r - 0xfee0)
		case r == 0x3000:
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SetAdminPassword 修改管理面板密码（空串 = 关闭面板鉴权）。
// 当前监听为对外地址时不允许清空（见 SetListen）；改密码后所有旧会话立即失效。
// 只接受可打印 ASCII：中文在不同输入法下码位不同（全角/半角、中英文标点），
// 登录时极易因为输入法状态输错，一律在保存阶段拒绝；全角先自动折成半角。
func (a *App) SetAdminPassword(pass string) error {
	pass = strings.TrimSpace(halfWidthASCII(pass))
	if pass != "" && !validAdminPass(pass) {
		return errors.New("管理密码只能使用英文、数字和半角符号（不支持中文与全角字符）")
	}
	a.mu.Lock()
	if pass == "" && requireRemoteAuth(a.cfg.Listen) {
		a.mu.Unlock()
		return errors.New("监听非 127.0.0.1 时不允许清空管理密码")
	}
	a.cfg.AdminPass = pass
	err := config.Save(a.cfg, a.cfgPath)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	a.auth.dropAll() // 密码变更：旧 cookie 的 label 失配，已自动失效，这里同步清内存
	log.Printf("管理密码已更新：%s", map[bool]string{true: "已启用", false: "已关闭"}[pass != ""])
	return nil
}

// validAdminPass 面板密码允许的字符集：可打印 ASCII（0x20–0x7E）。
func validAdminPass(pass string) bool {
	for _, r := range pass {
		if r < 0x20 || r > 0x7E {
			return false
		}
	}
	return true
}

func (a *App) SetAutostart(on bool) error {
	if err := platform.SetAutostart(on); err != nil {
		return err
	}
	if on {
		log.Printf("已开启开机自启")
	} else {
		log.Printf("已关闭开机自启")
	}
	return nil
}

// AutostartEnabled 当前是否已开机自启。
func (a *App) AutostartEnabled() bool { return platform.AutostartEnabled() }

// ServerRunning 是否正在监听。
func (a *App) ServerRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.httpSrv != nil
}

func feeChannelOrderWithDynamic(modelsByKind map[provider.Kind][]provider.ModelInfo) []provider.Kind {
	seen := make(map[provider.Kind]bool, len(feeChannelOrder))
	for _, k := range feeChannelOrder {
		seen[k] = true
	}
	var extra []provider.Kind
	for k, infos := range modelsByKind {
		if !seen[k] && len(infos) > 0 {
			extra = append(extra, k)
		}
	}
	if len(extra) == 0 {
		return feeChannelOrder
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i] < extra[j] })
	return append(append([]provider.Kind{}, feeChannelOrder...), extra...)
}

// customRename 一条渠道改名记录（R122）：面板编辑渠道标识时，随整表一起声明
// 「New 这个新标识是从 Old 这个旧标识改过来的」。
//
// 为什么必须显式传：渠道标识**就是** provider.Kind（cmd/wild-view/main.go 里
// `k := provider.Kind(cc.Name)`、state 文件与虚拟账号 UID 全部拼名字），而只对比新旧两张表
// 无法区分「改名」与「删一个 + 新增一个」——不声明就会踩到：脱敏回来的密钥按新名找不回、
// 真密钥被空串覆盖落盘。
type customRename struct {
	New string `json:"new"`
	Old string `json:"old"`
}

// maskKey 脱敏形态：长头 + **** + 短尾（R121）。头取 12 个字符、尾取 4 个，但可见总量
// 不得超过原文一半（短 key 自动收缩头部，收到 4 字符以下就直接全遮）。
// 头部留长是硬需求：第三方 key 的**前缀**才是辨识度来源（百度千帆 bce-v3/ALTAK…、
// OpenAI sk-proj-…），只留 5 个字符根本看不出是哪家，不能假定密钥都形如 sk-…。
// 中间固定四个星（不泄漏长度），四星同时充当「面板未改动」标记（见 isMaskedKey）。
func maskKey(key string) string {
	r := []rune(strings.TrimSpace(key))
	if len(r) == 0 {
		return ""
	}
	if len(r) <= 12 {
		return maskedMark // 短到「露头 + 尾」就等于露大半原文，直接全遮
	}
	head, tail := 12, 4
	if head+tail > len(r)/2 {
		head = len(r)/2 - tail // 可见字符总量没有上限一半，短 key 自动收缩头部
	}
	if head < 4 {
		return maskedMark
	}
	return string(r[:head]) + maskedMark + string(r[len(r)-tail:])
}

// maskedMark 是脱敏串的中间标记，同时被当作「面板未改动过此字段」的记号（isMaskedKey）。
const maskedMark = "****"

// isMaskedKey 认一个字符串是不是脱敏形态（而不是用户真填的密钥）。
// 三种都认：新格式 ****、旧格式 …、更早的前端 … 占位——升级瞬间浏览器里可能还
// 渲染着旧脱敏串，当成真值落盘会把可用密钥洗成废值（这个判定同时活在 Go 与 JS 两侧）。
func isMaskedKey(s string) bool {
	return strings.Contains(s, maskedMark) || strings.Contains(s, "…") || strings.Contains(s, "••")
}

func (a *App) SetAccountNickname(uid, nickname string) error {
	nickname = strings.TrimSpace(nickname)
	if nickname == "" {
		return fmt.Errorf("显示名不能为空")
	}
	if len([]rune(nickname)) > 60 {
		return fmt.Errorf("显示名过长（最多 60 字符）")
	}
	rt, au := a.findRuntimeAuth(uid)
	if rt == nil || au == nil {
		return fmt.Errorf("unknown account %s", uid)
	}
	if au.FilePath == "" {
		return fmt.Errorf("账号 %s 无凭证文件，不可改名", uid)
	}
	a.mu.Lock()
	au.Nickname = nickname // 池内 AuthByUID 返回同一指针，改字段即生效
	err := au.SaveAtomic()
	a.mu.Unlock()
	if err != nil {
		return fmt.Errorf("保存显示名失败：%v", err)
	}
	log.Printf("账号显示名已更新 uid=%s nickname=%s", shortUID(uid), nickname)
	return nil
}

// LoginBusy 是否登录中。
func (a *App) LoginBusy() bool {
	a.muLogin.Lock()
	defer a.muLogin.Unlock()
	return a.loginBusy
}

// setLoginError 记录本次登录的终态错误（供面板展示）。
func (a *App) setLoginError(msg string) {
	a.muLogin.Lock()
	a.loginErr = msg
	a.muLogin.Unlock()
}

// peekLoginError 读取本次登录的终态错误（不清空）。
//
// 故意**非破坏式**：`/api/state` 有多个调用方（页面加载、其他轮询），
// 若读取即清空，面板的登录轮询可能拿不到而被别的调用偷走，toast 就永远不显示了。
// 由下一次 startLogin 置空。
func (a *App) peekLoginError() string {
	a.muLogin.Lock()
	defer a.muLogin.Unlock()
	return a.loginErr
}

// ---------------------------------------------------------------------------
// 面板数据（Web UI）
// ---------------------------------------------------------------------------

// AccountView 面板展示的账号（脱敏）。
type AccountView struct {
	UID      string `json:"uid"`
	Group    string `json:"group"` // workbuddy | workbuddyai | traework | qoder
	Nickname string `json:"nickname"`
	// Credits 本工具可消耗的积分余额（pool 路由依据）。
	Credits int64 `json:"credits"`
	// ExpiringCredits 可消耗余额中 24h 内（到期日≤明天）到期的部分，仅面板展示。
	ExpiringCredits int64 `json:"expiring_credits,omitempty"`
	// UnusableCredits 账号名下有、但本工具用不了的积分（如 TraeWork ep=1 专用池），
	// 仅面板展示；0 表示该渠道不区分或没有此类额度。
	UnusableCredits int64 `json:"unusable_credits"`
	// CreditsStale 余额口径不可信（旧版 state 或尚未完成首次成功刷新），UI 显示「待刷新」。
	CreditsStale bool `json:"credits_stale,omitempty"`
	// CreditsNA 积分概念不适用（如 OpenCodeZen 匿名通道），UI 显示「不适用」
	// 而非 0，并隐藏刷新积分与明细入口。
	CreditsNA bool `json:"credits_na,omitempty"`
	// CreditsUnit 该账号额度的计量单位：空 = 积分（credits），`"token"` = Token 计数。
	// 前端据此把它渲染成「Token 计数」面板（文案/单位/合计口径都随之切换），
	// 且**不并入积分合计**——即「与积分分开统计和显示」（用户 2026-10-17 的要求）。
	CreditsUnit string `json:"credits_unit,omitempty"`
	Cooling     bool   `json:"cooling"`
	Until       string `json:"until"`
	// UntilTS 解冻时刻的 unix 秒（0 = 无）。面板用它实时算「剩 X 时 X 分」——
	// until 文案是 "01-02 15:04"（24h 制），跨零点的次日 07:07 极易被误读成
	// 「19 点被显示成 7 点」；带相对时长后（issue：24h 制统一）歧义即消除。
	UntilTS int64  `json:"until_ts,omitempty"`
	Reason  string `json:"reason"`
	// ModelCooling 该账号上处于冷却的模型（上游按模型独立限流）。
	// 与 Cooling/Reason 分开：非空不代表账号整体不可用，其他模型仍可路由，
	// 合并展示会让用户误以为整个账号被限流。
	ModelCooling []ModelCoolView `json:"model_cooling,omitempty"`
	Disabled     bool            `json:"disabled"`
	// CheckinDisabled 账号级签到暂停，面板显示「已暂停签到」并灰掉签到按钮。
	CheckinDisabled bool   `json:"checkin_disabled,omitempty"`
	ErrCount        int    `json:"err_count"`
	LastCheckinOK   bool   `json:"last_checkin_ok"`
	LastCheckinAt   string `json:"last_checkin_at"`
	LastCheckinMsg  string `json:"last_checkin_msg"`
	// SessionDead 登录态失效（401/登录已失效）：面板显示「需重新登录」+ 重新登录入口（#134）。
	SessionDead       bool   `json:"session_dead,omitempty"`
	SessionDeadReason string `json:"session_dead_reason,omitempty"`
	// RefreshTokenMissing 凭据缺 refresh_token —— 目前只有 OfficeAce 会这样：
	// 客户端导入只拿得到「不过期的网关 Basic」，而积分/签到要用的临时凭据（约 2h）
	// 必须靠 refresh_token 换 ⇒ 缺它时积分/签到**永久不可用**。它与 SessionDead 不同：
	// 不是「被上游拒了」，而是本地根本没这条凭据，故不会自愈，只能重新登录/重新导入补齐。
	// 面板据此显示**持久**徽标（原先只在导入那一刻弹一次提示文字，事后无从复查）。
	RefreshTokenMissing       bool   `json:"refresh_token_missing,omitempty"`
	RefreshTokenMissingReason string `json:"refresh_token_missing_reason,omitempty"`
}

// ModelCoolView 面板展示的单条模型级冷却。时间与 Until 一样格式化为字符串，
// 前端不必再解析 RFC3339。
type ModelCoolView struct {
	Model  string `json:"model"`
	Until  string `json:"until"`
	Reason string `json:"reason,omitempty"`
}

// State Web UI 初始数据。
type State struct {
	Accounts     []AccountView `json:"accounts"`
	CheckinTimes []string      `json:"checkin_times"`
	ExpiringDays int           `json:"expiring_days"` // 临期展示窗口（天）
	ListenHost   string        `json:"listen_host"`
	ListenPort   int           `json:"listen_port"`

	// AdminPassSet 是否已配置管理密码（不回显密码本身）；
	// AuthEnabled = 面板鉴权已生效（密码非空）；
	// AuthSession = 当前浏览器 cookie 对应的口令指纹（已登录时非空且等于服务端口令指纹）。
	// 前端靠 AuthSession 判断登录态：HttpOnly cookie 不可读，但指纹可回显。
	AdminPassSet bool   `json:"admin_pass_set"`
	AuthEnabled  bool   `json:"auth_enabled"`
	AuthSession  string `json:"auth_session"`
	AuthRequired bool   `json:"auth_required"` // 当前监听地址是否必须配置密码（非环回）

	LoginBusy   bool   `json:"login_busy"`
	NextCheckin string `json:"next_checkin"`
	Version     string `json:"version"`
	Autostart   bool   `json:"autostart"`
	Running     bool   `json:"running"`

	// LanIP 非环回出口 IP（如 192.168.x.x），供面板在监听 0.0.0.0 时提示局域网可用的 API 地址。
	// 取不到（无网络/全部环回）时为空串。
	LanIP string `json:"lan_ip"`

	// CheckinEnabled 纯签到总开关（只读，保存走 POST /api/config/checkin_enabled）。
	// 关闭时手动签到与定时签到一律不执行。
	CheckinEnabled bool `json:"checkin_enabled"`

	// CustomChannels 自定义渠道配置（密钥脱敏，保存时按名找回原值）。
	CustomChannels []custom.ChannelConfig `json:"custom_channels,omitempty"`
}

// GetState 返回面板初始数据。
func (a *App) GetState() State {
	a.mu.Lock()
	pass, listen := a.cfg.AdminPass, a.cfg.Listen
	a.mu.Unlock()
	authOn := strings.TrimSpace(pass) != ""
	brief := passBrief(pass)
	session := ""
	if authOn {
		session = brief // 仅当请求通过 authGuard 时才会走到这里（无有效 cookie 已被 401 拦截）
	}
	st := State{
		CheckinTimes:   a.checkinTimes(),
		ExpiringDays:   int(a.cfg.ExpiringThresholdDur / (24 * time.Hour)),
		ListenHost:     listen.Host,
		ListenPort:     listen.Port,
		AdminPassSet:   authOn,
		AuthEnabled:    authOn,
		AuthSession:    session,
		AuthRequired:   requireRemoteAuth(listen),
		LoginBusy:      a.LoginBusy(),
		NextCheckin:    fmtTime(a.nextFire()),
		CustomChannels: a.ListCustomChannels(),
		Version:        Version,
		Autostart:      a.AutostartEnabled(),
		Running:        a.ServerRunning(),
		LanIP:          lanIP(),
		CheckinEnabled: a.cfg.Features.CheckinEnabled,
	}
	st.Accounts = a.accountViews()
	return st
}

func (a *App) accountViews() []AccountView {
	statuses := a.allStatuses()
	out := make([]AccountView, 0, len(statuses))
	for _, s := range statuses {
		group := a.accountGroup(s.UID)
		missingRT, missingRTWhy := a.refreshTokenMissing(s.UID)
		out = append(out, AccountView{
			UID:             s.UID,
			Group:           group,
			Nickname:        s.Nickname,
			Credits:         s.Credits,
			ExpiringCredits: s.ExpiringCredits,
			UnusableCredits: s.UnusableCredits,
			CreditsStale:    s.CreditsStale,
			// 匿名与自定义渠道无积分：前端据此显示「不适用」
			CreditsNA:         a.creditsNAKind(group),
			CreditsUnit:       a.creditsUnit(group),
			Cooling:           s.Cooling,
			Until:             fmtTime(s.Until),
			UntilTS:           unixOrZero(s.Until),
			Reason:            s.Reason,
			ModelCooling:      modelCoolViews(s.ModelCooling),
			Disabled:          s.Disabled,
			CheckinDisabled:   s.CheckinDisabled,
			ErrCount:          s.ErrCount,
			LastCheckinOK:     s.LastCheckinOK,
			LastCheckinAt:     fmtTime(s.LastCheckinAt),
			LastCheckinMsg:    s.LastCheckinMsg,
			SessionDead:       s.SessionDead,
			SessionDeadReason: s.SessionDeadReason,

			RefreshTokenMissing:       missingRT,
			RefreshTokenMissingReason: missingRTWhy,
		})
	}
	// 面板固定渠道序展示：OpenCodeZen → WorkBuddyCN → WorkBuddyAI → QoderCN → QoderCOM → TraeWork → 千问办公
	sortChannelsByOrder(out, func(v AccountView) provider.Kind { return provider.Kind(v.Group) })
	return out
}

// modelCoolViews 把 pool 的模型级冷却转成面板视图（时间格式化，与 Until 一致）。
// 空入参返回 nil，让 omitempty 生效 —— 前端据「字段缺失」判断该账号无模型级冷却。
func modelCoolViews(in []pool.ModelCoolStatus) []ModelCoolView {
	if len(in) == 0 {
		return nil
	}
	out := make([]ModelCoolView, 0, len(in))
	for _, m := range in {
		out = append(out, ModelCoolView{Model: m.Model, Until: fmtTime(m.Until), Reason: m.Reason})
	}
	return out
}

// accountGroup 返回账号所属分组（workbuddy/traework）。
func (a *App) accountGroup(uid string) string {
	_, au := a.findRuntimeAuth(uid)
	if au != nil {
		if au.Kind != "" {
			return au.Kind
		}
		if au.FilePath != "" && strings.HasPrefix(filepath.Base(au.FilePath), "trae-") {
			return "traework"
		}
		if au.FilePath != "" && strings.HasPrefix(filepath.Base(au.FilePath), "qoder") {
			return "qoder"
		}
		if au.FilePath != "" && strings.HasPrefix(filepath.Base(au.FilePath), "workbuddyai-") {
			return "workbuddyai"
		}
	}
	return "workbuddy"
}

// refreshTokenMissing 判定该账号的凭据是否**缺 refresh_token**（面板持久徽标用，改进2）。
//
// 目前只有 OfficeAce 存在这种形态：其凭据分两层——网关 Basic（不过期，用于对话）与
// 临时 AK/SK（约 2h，用于积分/签到）。客户端导入只拿得到前者，后者必须由 refresh_token
// 经 DPoP 换取 ⇒ **没有 refresh_token 就没有积分/签到**，且不会自愈（不像 401 失效那样
// 能靠 refresh+重试恢复），只能「重新登录」或「先在客户端登录该账号再重新导入」补齐。
//
// 判定放在这里（而非各渠道自查）的原因：这是**账号卡片**要展示的状态，与 SessionDead
// 同源同层；只有明确「凭据模型依赖 refresh_token」的渠道才判定，避免给 Cline/oczen
// 这类无 refresh 概念的渠道误挂徽标（它们本来就不写 RefreshToken）。
//
// 返回 (是否缺失, 面板提示文案)。文案带**补救路径**，因为用户看到徽标后最想知道的就是
// 「我该做什么」；两条路径都实测可用（2026-10-17：浏览器登录补齐、客户端重登后重导入补齐）。
//
// 两种「等效于没有 refresh_token」的形态都要报（2026-10-18 独立复核补第二种）：
//   - 字段为空：本地根本没这条凭据；
//   - 字段非空但**已在死名单**：该 token 被上游明确拒过（STS5.1806/1807 "has been used"），
//     `internal/officeace/refresh.go` 会直接短路、`ensureCredential` 不会被调用 ⇒ 续期
//     **必然失败**。只判空会让这种账号在面板上看起来完全正常（复核用探针实证）。
func (a *App) refreshTokenMissing(uid string) (bool, string) {
	_, au := a.findRuntimeAuth(uid)
	if au == nil || au.Kind != string(provider.OfficeAce) {
		return false, ""
	}
	rt := strings.TrimSpace(au.RefreshTokenValue())
	if rt == "" {
		return true, "缺 refresh_token：积分/签到不可用（本工具不会自动恢复）。" +
			"补救一：先在 OfficeAce 客户端登录该账号，再回面板「从客户端导入」；" +
			"补救二：直接在本工具用「浏览器登录」重新添加该账号。"
	}
	// 只读一次 Extra（持锁快照，避免与续期写路径并发读 map）。
	au.RLock()
	dead := au.Extra["dead_tokens"]
	au.RUnlock()
	if csvContains(dead, rt) {
		return true, "refresh_token 已被上游拒绝（本工具已拉黑、不再重放）：积分/签到不可用，需重新登录。" +
			"补救一：先在 OfficeAce 客户端登录该账号，再回面板「从客户端导入」；" +
			"补救二：直接在本工具用「浏览器登录」重新添加该账号。"
	}
	return false, ""
}

// csvContains 判断 CSV 串里是否含某个值（逐项 TrimSpace 后精确比较）。
// 与 officeace 内部 splitCSV/containsCSV 同口径；这里只需判定、无需解析成切片以外的东西。
func csvContains(csv, want string) bool {
	if csv == "" || want == "" {
		return false
	}
	for _, part := range strings.Split(csv, ",") {
		if strings.TrimSpace(part) == want {
			return true
		}
	}
	return false
}

// OpenLogFile 用系统默认编辑器打开日志文件。
func (a *App) OpenLogFile() error {
	fp := filepath.Join(filepath.Dir(a.cfg.StateFile), "app.log")
	if _, err := os.Stat(fp); err != nil {
		_ = os.WriteFile(fp, []byte("(empty)\n"), 0o644)
	}
	abs, err := filepath.Abs(fp)
	if err != nil {
		return err
	}
	return platform.OpenWithTextEditor(abs)
}

// NotifyCheckin 记录自动签到结果（调度器观察器）。
func (a *App) NotifyCheckin(platformName string, r scheduler.CheckinResult) {
	log.Printf("checkin platform=%s uid=%s ok=%t msg=%s remain=%d has_remain=%t",
		platformName, r.UID, r.OK, r.Msg, r.Remain, r.HasRemain)
}

// NotifyRefresh 记录 token 刷新结果（调度器观察器）。
func (a *App) NotifyRefresh(platformName, uid string, ok bool, msg string) {
	log.Printf("refresh platform=%s uid=%s ok=%t msg=%s", platformName, uid, ok, msg)
}

// ---------------------------------------------------------------------------
// 管理 API（HTTP）
// ---------------------------------------------------------------------------

// writeJSON 写 JSON 响应。
func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// apiError 统一错误响应。
func apiError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

// HandleAPI 注册管理 API 路由（挂到 server handler 的 /api/* 上）。
// 开启管理密码（config.admin_password 非空）时，除 /api/auth/* 外全部须先登录；
// 密码为空 = 不鉴权，此时仅允许监听环回地址（见 SetListen / SetAdminPassword）。
func (a *App) HandleAPI(mux *http.ServeMux) {
	// 登录/登出/会话探针：挂在 /api/auth/* 上（比 /api/ 更具体，不经过会话鉴权）。
	mux.HandleFunc("POST /api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		if !a.panelAuthEnabled() {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": ""})
			return
		}
		var req struct {
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		token, brief, ok, msg := a.panelLogin(req.Password, clientIP(r))
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": msg})
			return
		}
		setSessionCookie(w, r, token)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": brief})
	})
	mux.HandleFunc("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		a.panelLogout(r)
		setSessionCookie(w, r, "") // 置空 + MaxAge<0 删除 cookie
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/auth/state", func(w http.ResponseWriter, r *http.Request) {
		// 会话探针：不返回 401，未登录时只回鉴权元信息（绝不回传 API-Key/账号/代理等
		// 已鉴权内容），供前端在首次加载时就弹出登录层。
		a.mu.Lock()
		pass, listen, version := a.cfg.AdminPass, a.cfg.Listen, Version
		a.mu.Unlock()
		// 未登录时只回鉴权元信息（结构体故意最小化：不回传 API-Key/账号/代理等任何已鉴权内容）
		authOn := strings.TrimSpace(pass) != ""
		probe := struct {
			AuthEnabled  bool   `json:"auth_enabled"`
			AuthSession  string `json:"auth_session"`
			AuthRequired bool   `json:"auth_required"`
			Version      string `json:"version"`
		}{authOn, "", requireRemoteAuth(listen), version}
		if authOn {
			if c, err := r.Cookie(sessionCookie); err == nil && a.auth.valid(c.Value, passBrief(pass)) {
				st := a.GetState() // 已持有有效会话：与 /api/state 等价
				writeJSON(w, http.StatusOK, st)
				return
			}
		}
		writeJSON(w, http.StatusOK, probe)
	})

	// 其余管理 API 统一挂到私有 mux，最后整体套一层会话鉴权中间件：
	// 路由注册代码零改动，也避免逐个 handler 漏包。
	api := http.NewServeMux()
	mux.Handle("/api/", a.guardMux(api))
	mux = api

	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetState())
	})
	mux.HandleFunc("POST /api/login/start", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channel string `json:"channel"`
			// AccountLabel 用户指定的「账号标识」（可选）。
			// 只对上游不提供稳定身份字段的渠道有意义（当前是 CodeArts）：填了就是独立账号，
			// 留空则按「同一账号重新登录」处理（覆盖该渠道已有条目）。
			AccountLabel string `json:"account_label"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		a.muLogin.Lock()
		a.loginLabel = strings.TrimSpace(req.AccountLabel)
		a.loginBackendOpened = false
		a.muLogin.Unlock()
		url, err := a.StartLoginFor(req.Channel)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		a.muLogin.Lock()
		opened := a.loginBackendOpened
		mode := a.loginOpenMode
		kind := a.loginKind
		a.muLogin.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"auth_url":       url,
			"backend_opened": opened,
			// open_mode：授权页已由谁打开（system / incognito / self），空串 = 前端自己开。
			// 前端据此选提示文案，并在被浏览器拦截时显示可点的兜底链接。
			"open_mode": mode,
			// needs_poll（2026-10-18 H9）：告知前端这次登录是否需要轮询结果。
			// GLM 的形态是「只给链接、不跑流程」（凭据靠粘贴 Cookie），后端不置 loginBusy、
			// 不起 pollLogin；改造前前端只看 auth_url 非空就无条件 startLoginPoll()，
			// 于是轮询看到 login_busy=false 便提示「登录完成，正在同步账号…」——假成功。
			"needs_poll": a.needsPollFor(req.Channel),
			// manual_callback：该渠道的授权回调写死回环地址时（当前 CodeArts 与 LobsterAI，
			// 判据见 manualCallbackKind 单一来源，R96③/R97），浏览器与网关不同机
			// （局域网/远程访问面板）就收不到授权码，只能靠用户把地址栏 URL 粘回来，
			// 前端据此显示输入框。
			"manual_callback": manualCallbackKind(kind),
		})
	})
	// 手动提交授权回调地址（回环回调渠道的远程/局域网兜底）。
	//
	// 背景：以下渠道的回调地址都不在本工具手里——
	// CodeArts 的 portal 按 `port` 参数把浏览器跳到 `http://127.0.0.1:<port>/oauth/callback`，
	// LobsterAI 的 portal 按 `redirect_uri` 原样跳回 `http://127.0.0.1:<port>/auth/callback`，
	// TraeWork 的回调写死 `http://127.0.0.1:<随机端口>/authorize`（且监听只有 5 分钟寿命），
	// QwenWork 的回调是登录时动态注册出来的本机回环（官方客户端白名单已不接受自建地址），
	// Gemini 的 installed-app 政策限 redirect host 为 localhost（`/oauth-callback`）。
	// 五者都只有在「浏览器与网关同一台机器」时授权码才自动回到网关。从局域网别处打开面板时，
	// 浏览器跳到的是**用户自己机器**的 127.0.0.1（连接被拒），流程只能等到超时。
	// 这里提供一条人工通道：把跳水后打不开的那条 URL 原样提交，网关解析出 code 后
	// 走与自动回调**完全相同**的兑换路径（凭据仍由网关侧换，用户不需要交出任何 token）。
	mux.HandleFunc("POST /api/login/callback", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			URL string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		a.muLogin.Lock()
		busy, kind := a.loginBusy, a.loginKind
		a.muLogin.Unlock()
		if !busy {
			apiError(w, http.StatusBadRequest, "没有进行中的登录流程，请先发起登录")
			return
		}
		// 白名单与 /api/login/start 的 manual_callback 同源（manualCallbackKind），
		// 避免出现「前端显示了输入框、这里却 400」的半接线状态。
		if !manualCallbackKind(kind) {
			apiError(w, http.StatusBadRequest, fmt.Sprintf(
				"%s 渠道不需要手动回调：它的凭据由网关侧轮询/捕获，不接受回调地址", kind))
			return
		}
		switch kind {
		case provider.CodeArts:
			if err := logincodearts.SubmitCallbackURL(req.URL); err != nil {
				apiError(w, http.StatusBadRequest, err.Error())
				return
			}
		case provider.LobsterAI:
			if err := loginlobsterai.SubmitCallbackURL(req.URL); err != nil {
				apiError(w, http.StatusBadRequest, err.Error())
				return
			}
		case provider.TraeWork:
			// 状态在文件（login-state.json）而非内存会话，故把路径传进去；
			// 凭证解析/写入与自动回调同一条 state 通道，Poll 零分叉。
			if err := logintrae.SubmitCallbackURL(a.loginStateFP, req.URL); err != nil {
				apiError(w, http.StatusBadRequest, err.Error())
				return
			}
		case provider.Gemini:
			// 内存 session 通道（state 逐字比对，见 internal/login_gemini SubmitCallbackURL）。
			if err := logingemini.SubmitCallbackURL(req.URL); err != nil {
				apiError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		// 提交成功必须回 JSON：PR #163 的合并曾在 multi-parent 合并时把这一行弄丢，
		// handler 变成空 200（前端 api() 容错空 body 故测试全绿，用户却看到「已提交」后
		// 无任何响应）。合并不丢行：成功/失败都要给前端一个可判定的响应体。
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/login/cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := a.CancelLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	// 导入型渠道（小浣熊 / Loomy）：从本机已登录的官方客户端读取凭据并写入 auths/。
	mux.HandleFunc("POST /api/account/import_local", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channel string `json:"channel"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		res, err := a.ImportLocalCredentials(req.Channel)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST /api/login/glm_auto", func(w http.ResponseWriter, r *http.Request) {
		if err := a.StartGLMAutoLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/login/glm_auto_status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetGLMAutoLoginStatus())
	})
	mux.HandleFunc("POST /api/login/glm_auto_cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := a.CancelGLMAutoLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/login/officeace_auto", func(w http.ResponseWriter, r *http.Request) {
		url, err := a.StartOfficeAceLogin()
		if err != nil {
			// 已有流程进行中时也回传 URL，便于前端继续打开/轮询
			if url != "" {
				writeJSON(w, http.StatusOK, map[string]any{"auth_url": url, "warning": err.Error()})
				return
			}
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"auth_url": url})
	})
	mux.HandleFunc("GET /api/login/officeace_auto_status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetOfficeAceLoginStatus())
	})
	mux.HandleFunc("POST /api/login/officeace_auto_cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := a.CancelOfficeAceLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/login/glm_token", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, err := a.SubmitGLMToken(req.RefreshToken)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid})
	})
	// 魔搭双区：粘贴 ms- token 添加账号（两区 token 不通用，region 决定落哪个池）。
	mux.HandleFunc("POST /api/login/modelscope_token", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token  string `json:"token"`
			Region string `json:"region"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, err := a.SubmitModelscopeToken(req.Token, req.Region)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid})
	})
	// Cline：粘贴官方 API Key 添加账号（sk_ 前缀，见 cline.ValidateKey）。
	mux.HandleFunc("POST /api/login/cline_key", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Key string `json:"key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, warn, err := a.SubmitClineKey(req.Key)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "warn": warn})
	})
	// WPS Comate：粘贴 wps_sid（查看器不承载浏览器/二维码登录编排）。
	mux.HandleFunc("POST /api/login/comate_sid", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SID string `json:"sid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, warn, err := a.SubmitComateSID(req.SID)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "warn": warn})
	})
	// WPS 灵犀：粘贴 wps_sid（与 Comate 同一账号体系，门禁独立）。
	mux.HandleFunc("POST /api/login/lingxi_sid", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SID string `json:"sid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, warn, err := a.SubmitLingxiSID(req.SID)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "warn": warn})
	})
	// DeepAI：粘贴 API Key（Key 不轮换，无 refresh）。
	mux.HandleFunc("POST /api/login/deepai_key", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			APIKey string `json:"api_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, warn, err := a.SubmitDeepAIKey(req.APIKey)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "warn": warn})
	})
	// ChatGPT 网页逆向通道：凭据是整组网页会话（Cookie 头 + Authorization 头，两段缺一不可）。
	mux.HandleFunc("POST /api/login/chatgpt_auth", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Cookie        string `json:"cookie"`
			Authorization string `json:"authorization"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, warn, err := a.SubmitChatGPTAuth(req.Cookie, req.Authorization)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid, "warn": warn})
	})
	// 自定义模型渠道：读取（脱敏）/ 保存（整体覆盖）/ 探测模型目录。
	mux.HandleFunc("GET /api/custom_channels", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"channels": a.ListCustomChannels()})
	})
	mux.HandleFunc("POST /api/custom_channels", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channels []custom.ChannelConfig `json:"channels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		if err := a.SetCustomChannels(req.Channels); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channels": a.ListCustomChannels()})
	})
	mux.HandleFunc("POST /api/custom_models", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			BaseURL string `json:"base_url"`
			APIKey  string `json:"api_key"`
			Name    string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		key := req.APIKey
		if isMaskedCustomKey(key) || strings.TrimSpace(key) == "" {
			// 脱敏值不能拿去请求：按渠道名找回真 Key（面板回显的就是掩码）。
			a.mu.Lock()
			for _, cc := range a.cfg.CustomChannels {
				if strings.EqualFold(cc.Name, req.Name) {
					key = cc.APIKey
					break
				}
			}
			a.mu.Unlock()
		}
		ids, err := a.ProbeCustomModels(req.BaseURL, key)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "models": ids})
	})
	// TeleAgent：粘贴官方桌面端的 X-Token。
	mux.HandleFunc("POST /api/login/teleagent_token", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			apiError(w, http.StatusBadRequest, "请求体解析失败")
			return
		}
		uid, err := a.SubmitTeleAgentToken(req.Token)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid})
	})
	// 豆包扫码登录（三段式：发起 / 轮询状态 / 取消）。
	mux.HandleFunc("POST /api/login/doubao_qr", func(w http.ResponseWriter, r *http.Request) {
		if err := a.StartDoubaoQRLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, a.GetDoubaoQRLoginStatus())
	})
	mux.HandleFunc("GET /api/login/doubao_qr_status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetDoubaoQRLoginStatus())
	})
	mux.HandleFunc("POST /api/login/doubao_qr_cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := a.CancelDoubaoQRLogin(); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	// 手工粘贴 Cookie 兜底：扫码不可用时从浏览器 DevTools 复制完整 Cookie。
	mux.HandleFunc("POST /api/login/doubao_cookie", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Cookie string `json:"cookie"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		uid, warn, err := a.SubmitDoubaoCookie(req.Cookie)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		out := map[string]any{"ok": true, "uid": uid}
		if warn != "" {
			out["warning"] = warn
		}
		writeJSON(w, http.StatusOK, out)
	})
	// 小浣熊新手任务（首次电脑端/手机端登录奖励，各 3000 分）。
	mux.HandleFunc("GET /api/raccoon/onboarding", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.RaccoonOnboardingStatus(r.URL.Query().Get("uid")))
	})
	mux.HandleFunc("POST /api/raccoon/onboarding_claim", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID     string `json:"uid"`
			TaskKey string `json:"task_key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out, err := a.ClaimRaccoonOnboarding(req.UID, req.TaskKey)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	// Loomy 短信登录（面板承载）：网关可能跑在手机/无桌面主机上，用户在自己电脑上
	// 打开面板 —— 任何 127.0.0.1:<port> 引导页都指向用户自己的机器，必然打不开。
	// 表单搬进面板，msgid 与三级兜底全部留在服务端（前端不持有也不回传）。
	// 鉴权两道：① 走 guardMux（设了密码就要求会话）；② 再拒「非环回监听却没设密码」——
	// 手改 config.json 能绕过 SetListen 的准入，而这两个端点会替用户发短信、试验证码。
	loomySMSAllowed := func(w http.ResponseWriter) bool {
		a.mu.Lock()
		pass, listen := strings.TrimSpace(a.cfg.AdminPass), a.cfg.Listen
		a.mu.Unlock()
		if pass != "" || listen.IsLoopback() {
			return true
		}
		apiError(w, http.StatusConflict, "面板监听在非环回地址且未设置管理密码：短信登录会替任何人向任意手机号发验证码，请先在设置里保存管理密码")
		return false
	}
	mux.HandleFunc("POST /api/login/loomy/send_code", func(w http.ResponseWriter, r *http.Request) {
		if !loomySMSAllowed(w) {
			return
		}
		var req struct {
			Phone string `json:"phone"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, err := loginloomy.SendCode(newLoginClient(provider.Loomy), strings.TrimSpace(req.Phone)); err != nil {
			// 失败不置终态：用户可就地重试，故回 200 + ok=false。
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "验证码已下发，请查收手机短信（5 分钟内有效）"})
	})
	mux.HandleFunc("POST /api/login/loomy/submit", func(w http.ResponseWriter, r *http.Request) {
		if !loomySMSAllowed(w) {
			return
		}
		var req struct {
			Phone string `json:"phone"`
			Code  string `json:"code"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, err := loginloomy.SubmitCode(newLoginClient(provider.Loomy), strings.TrimSpace(req.Phone), strings.TrimSpace(req.Code)); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
			return
		}
		// 成功：凭据由 Start 时就起的 pollLogin 取走并落盘，这里只回执。
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "登录成功，正在保存账号…"})
	})

	mux.HandleFunc("POST /api/account/checkin", func(w http.ResponseWriter, r *http.Request) {
		if !a.CheckinEnabled() {
			apiError(w, http.StatusBadRequest, "签到未开启：请先在设置中启用纯签到")
			return
		}
		var req struct {
			UID string `json:"uid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		res, err := a.CheckinAccount(req.UID)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST /api/account/checkin_all", func(w http.ResponseWriter, r *http.Request) {
		if !a.CheckinEnabled() {
			apiError(w, http.StatusBadRequest, "签到未开启：请先在设置中启用纯签到")
			return
		}
		results := a.CheckinAll()
		writeJSON(w, http.StatusOK, map[string]any{"results": results})
	})
	mux.HandleFunc("POST /api/account/refresh", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID string `json:"uid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		remain, err := a.RefreshCredits(req.UID)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"remain": remain})
	})
	mux.HandleFunc("POST /api/account/refresh_all", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.RefreshAll())
	})
	mux.HandleFunc("POST /api/account/remove", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID string `json:"uid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.RemoveAccount(req.UID); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/account/resource_detail", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID string `json:"uid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		remain, items, expiring, _, err := a.ResourceDetail(req.UID)
		if err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		// 可用/不可用小计在服务端算好，前端只负责展示，避免两边口径漂移。
		usable, unusableSum := provider.Summarize(items)
		writeJSON(w, http.StatusOK, map[string]any{
			"remain":          remain,
			"items":           items,
			"usable_remain":   usable,
			"unusable_remain": unusableSum,
			// 临期小计与 pool 快照同源于本次响应：前端回写卡片时三个数字一起更新，
			// 避免「可用已同步、临期还是旧值」的半新半旧展示。
			"expiring_remain": expiring,
		})
	})
	mux.HandleFunc("POST /api/config/checkin_times", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Times []string `json:"times"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetCheckinTimes(req.Times); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/expiring_days", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Days int `json:"days"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetExpiringDays(req.Days); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		// 面板立刻可见：expiring 是刷新时算出来的标量，改完窗口必须重算一次。
		// 异步执行，避免设置弹层等全部账号的上游请求；若已有刷新在跑，本次返回 Busy，
		// 由下一轮定时刷新兜底。
		a.safeGo(func() { a.RefreshAll() })
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/checkin_enabled", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Enabled bool `json:"enabled"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetCheckinEnabled(req.Enabled); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "checkin_enabled": a.CheckinEnabled()})
	})
	mux.HandleFunc("POST /api/config/listen", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Host      string  `json:"host"`
			Port      int     `json:"port"`
			AdminPass *string `json:"admin_password"` // 指针：区分「未携带」与「显式清空」
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		// 同一请求内先存密码再切监听：面板把「改成 0.0.0.0」与「填密码」合并保存，
		// 避免中间态因缺少密码而被拒。
		if req.AdminPass != nil {
			if err := a.SetAdminPassword(*req.AdminPass); err != nil {
				apiError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		if err := a.SetListen(req.Host, req.Port); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/admin_password", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetAdminPassword(req.Password); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/config/autostart", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			On bool `json:"on"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetAutostart(req.On); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/account/nickname", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID      string `json:"uid"`
			Nickname string `json:"nickname"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetAccountNickname(req.UID, req.Nickname); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	// 账号级签到暂停：只停签到，不影响 API 路由与余额刷新。
	mux.HandleFunc("POST /api/account/checkin_disabled", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UID      string `json:"uid"`
			Disabled bool   `json:"disabled"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if err := a.SetAccountCheckinDisabled(req.UID, req.Disabled); err != nil {
			apiError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "checkin_disabled": req.Disabled})
	})
	mux.HandleFunc("GET /api/fees", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.FeesInfo())
	})
	mux.HandleFunc("POST /api/fees/refresh", func(w http.ResponseWriter, r *http.Request) {
		task := a.RequestCatalogRefresh(true)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task_id": task})
	})
	// 余额变化曲线：真实余额采样（不是积分流水差分）。
	mux.HandleFunc("GET /api/balance", func(w http.ResponseWriter, r *http.Request) {
		if a.ledger == nil {
			writeJSON(w, http.StatusOK, map[string]any{"disabled": true})
			return
		}
		days := 7
		if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d > 0 && d <= 31 {
			days = d
		}
		series := a.ledger.BalanceSeries(days)
		// 昵称在响应时补全：改名不会污染历史采样。
		for i := range series {
			if rt := a.runtime(provider.Kind(series[i].Channel)); rt != nil && rt.Pool != nil {
				if au := rt.Pool.AuthByUID(series[i].UID); au != nil {
					series[i].Nickname = au.Nickname
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"days":   days,
			"series": series,
			"note":   "余额为每次查询成功时的实际值；下降可能来自消耗、到期或套餐回收。",
		})
	})
	mux.HandleFunc("GET /api/usage", func(w http.ResponseWriter, r *http.Request) {
		if a.ledger == nil {
			writeJSON(w, http.StatusOK, map[string]any{"disabled": true})
			return
		}
		days := 7
		if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil {
			days = d
		}
		// enrich：uid → 昵称/渠道（查 pool 状态，仅一次遍历）
		nameOf := map[string]string{}
		chOf := map[string]string{}
		for _, rt := range a.runtimesSnapshot() {
			if rt == nil || rt.Pool == nil || rt.Alias {
				continue
			}
			for _, st := range rt.Pool.List() {
				nameOf[st.UID] = st.Nickname
				chOf[st.UID] = rt.Kind.String()
			}
		}
		stats := a.ledger.Query(days, func(uid string) (string, string) { return nameOf[uid], chOf[uid] })
		writeJSON(w, http.StatusOK, stats)
	})
	mux.HandleFunc("GET /api/logs", func(w http.ResponseWriter, r *http.Request) {
		fp := filepath.Join(filepath.Dir(a.cfg.StateFile), "app.log")
		raw, _ := os.ReadFile(fp)
		lines := strings.Split(string(raw), "\n")
		if len(lines) > 300 {
			lines = lines[len(lines)-300:]
		}
		writeJSON(w, http.StatusOK, map[string]any{"lines": lines})
	})
	// 运行统计面板（web 第三个 tab）：快照 = internal/stats 引擎的实时聚合，
	// 载荷字段与 sidecar /capi/stats 对齐（前端 PR2 已按契约轮询）。
	mux.HandleFunc("POST /api/quit", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		go a.safeGo(func() { a.Quit() })
	})
}

// guardMux 会话鉴权中间件：密码为空（未启用）时原样放行，否则要求有效 cookie 会话。
// 另叠加 stdlib 的跨站请求保护（CSRF）：SameSite=Lax 已在浏览器侧拦跨站 POST，
// 这里是二次防御（非浏览器客户端无 Origin/Sec-Fetch-Site 头，不受影响）。
// 挂在内层 /api/ mux 上（/api/auth/* 由外层更具体的模式直接命中，不经过这里）。
func (a *App) guardMux(inner http.Handler) http.Handler {
	csrf := http.NewCrossOriginProtection()
	return csrf.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.panelAuthEnabled() {
			c, err := r.Cookie(sessionCookie)
			if err != nil || !a.auth.valid(c.Value, passBrief(a.adminPass())) {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "未登录或会话已过期", "need_login": true})
				return
			}
		}
		inner.ServeHTTP(w, r)
	}))
}

// setSessionCookie 下发/删除会话 cookie。
// HttpOnly 防脚本窃取（前端靠 /api/auth/state 的 auth_session 指纹判登录态，不读 cookie）；
// SameSite=Lax 挡跨站 CSRF；Secure 在 HTTPS 下自动开启（本服务默认 http，故按需）。
func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	c := &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
	}
	if token == "" {
		c.MaxAge = -1 // 删除
	}
	http.SetCookie(w, c)
}

// clientIP 取登录限流用的客户端 IP（RemoteAddr 形如 host:port）。
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// ---------------------------------------------------------------------------
// 渠道费率信息（本地缓存 + 按需刷新）
// ---------------------------------------------------------------------------

// feesChannel 一个渠道在「模型列表和费率」面板中的分组数据。
type feesChannel struct {
	Channel string         `json:"channel"`
	Models  []feesModelRow `json:"models"`
	// BaseURL/APIKeyMasked 仅自定义渠道填写（R119）：面板把费率页当「模型接入点总表」用，
	// 需要在一处看全每个模型的 endpoint 与 key。key 始终是**脱敏值**（maskKey），明文由前端点「复制」
	// 时另走 POST /api/config/custom_channel_key 按需取，不随本接口批量下发。
	BaseURL      string `json:"base_url,omitempty"`
	APIKeyMasked string `json:"api_key_masked,omitempty"`
	// Accounts 该渠道下每个账号的目录/倍率查询状态（按账号作用域查询）。
	Accounts []feesAccount `json:"accounts,omitempty"`
}

// feesAccount 单个账号的目录与倍率查询概况。
type feesAccount struct {
	UID           string          `json:"uid"`
	Nickname      string          `json:"nickname,omitempty"`
	Models        int             `json:"models"`
	Priced        int             `json:"priced"`
	ModelsStatus  feesQueryStatus `json:"models_status"`
	PricingStatus feesQueryStatus `json:"pricing_status"`
}

// feesQueryStatus 查询时效：成功/尝试时间、最近错误与来源。
type feesQueryStatus struct {
	LastSuccessAt string `json:"last_success_at,omitempty"`
	LastAttemptAt string `json:"last_attempt_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	Source        string `json:"source,omitempty"`
	Stale         bool   `json:"stale,omitempty"`
}

// feesRate 同一模型在某账号上的倍率（行级按账号展开）。
type feesRate struct {
	UID      string  `json:"uid"`
	Nickname string  `json:"nickname,omitempty"`
	Priced   bool    `json:"priced"`
	Rate     float64 `json:"rate"`
	Free     bool    `json:"free"`
	Note     string  `json:"note,omitempty"`
	Source   string  `json:"source,omitempty"`
}

// feesModelRow 一行模型：来自渠道 models 列表，尽可能配上费率。
type feesModelRow struct {
	Model string `json:"model"`
	// ID 是客户端实际要填的完整模型 ID（与 /v1/models 的 id、provider.PublicModelID 同源）：
	// 普通渠道为 `<渠道>/<模型>`，上游 ID 自带命名空间的渠道（cline 的 cline-free/*）
	// 直接就是上游 ID（R59）。面板一律拿它做复制，不在前端再拼前缀（R52 的教训：
	// 拼接规则散在多处必漏）。
	ID string `json:"id"`
	// Priced 表示上游费率接口对该模型返回了可用的倍率值。
	// 注意：credits 字段缺失（如 CN 的 auto 调度器）也算未定价，
	// 不能把「缺字段解析出的 0」当成免费。
	Priced bool    `json:"priced"`
	Rate   float64 `json:"rate"`           // 倍率（Priced=false 时无意义）
	Free   bool    `json:"free"`           // 上游明确标注倍率为 0（x0.00）
	Note   string  `json:"note,omitempty"` // 促销/标签说明（已剔除颜色）
	// Color 为促销标签颜色（形如 "#FF0000"），无则空。
	Color string `json:"color,omitempty"`
	// HasContext 标记该模型的上下文窗口/最大输出是否可展示：
	// 上游接口真实返回（ContextFromAPI）或本工具手工实测（HandMeasured）均置 true。
	// false 表示无可靠数据（硬编码估算或上游不返回且未实测），前端提示「未知」而非展示数字。
	HasContext    bool  `json:"has_context"`
	ContextWindow int64 `json:"context_window,omitempty"`
	MaxTokens     int64 `json:"max_tokens,omitempty"`
	// HandMeasured 标记上述上下文值是**本工具实测**（非上游声明），前端据此加「实测」标注。
	HandMeasured bool `json:"hand_measured,omitempty"`
	// CapSource 能力/上下文数据的来源，供前端逐行如实标注（R119）：
	// "api"=上游声明、"measured"=本工具实测、"user"=面板手填、""=未声明（前端显「未探测」）。
	// 只影响展示文案，不影响路由；与自定义渠道配置里的 cap_source 同源。
	CapSource string `json:"cap_source,omitempty"`
	// 能力标记（与 /v1/models 同源），供 UI 在模型 ID 后展示图标。
	// Rates 各账号对同一模型的倍率（仅在渠道有多个账号时下发）。
	Rates             []feesRate `json:"rates,omitempty"`
	SupportsImages    bool       `json:"supports_images"`
	SupportsReasoning bool       `json:"supports_reasoning"`
	SupportsTools     bool       `json:"supports_tools"`
	// 思考档位（与 /v1/models 的 reasoning_supported_efforts 同源）：
	// 空表示该渠道无档位能力或该模型未被收录，前端不展示档位行。
	SupportedEfforts []string `json:"supported_efforts,omitempty"`
	DefaultEffort    string   `json:"default_effort,omitempty"`
	// ContextOptions 上游声明的可选上下文窗口档位（升序）；空表示该模型
	// 不支持指定窗口（请求体里没有对应字段），前端不展示档位选择。
	ContextOptions []int64 `json:"context_options,omitempty"`
	// ContextChoice 当前选定的窗口档位（0 = 未指定，跟随上游默认档）。
	ContextChoice int64 `json:"context_choice,omitempty"`
}

// buildFeesChannels 以「渠道 models 列表」为基准组表：
//   - 每个渠道的模型行来自该渠道当前生效的 models（与 /v1/models 同源）；
//   - 再用该渠道费率接口返回的 model→rate 映射逐行填充；
//   - 未在费率接口中出现的模型标记 Priced=false（前端显示 unknown + tooltip）；
//   - 费率接口中多出的模型（models 列表中不存在）不展示，避免与 /v1/models 不一致。
func buildFeesChannels(modelsByKind map[provider.Kind][]provider.ModelInfo,
	pricing []provider.ModelPricing, order []provider.Kind) []feesChannel {
	// 渠道 → (model → pricing)
	byChannel := make(map[string]map[string]provider.ModelPricing)
	for _, p := range pricing {
		m := byChannel[p.Channel]
		if m == nil {
			m = make(map[string]provider.ModelPricing)
			byChannel[p.Channel] = m
		}
		m[p.Model] = p
	}
	out := make([]feesChannel, 0, len(order))
	for _, k := range order {
		// 旧 Qoder 渠道已从界面下线：不拉取/不展示其模型列表（路由保留，存量账号仍可用）
		if k == provider.Qoder {
			continue
		}
		infos := modelsByKind[k]
		if len(infos) == 0 {
			continue
		}
		prices := byChannel[k.String()]
		rows := make([]feesModelRow, 0, len(infos))
		for _, mi := range infos {
			row := feesModelRow{
				Model:         mi.ID,
				ID:            provider.PublicModelID(k, mi.ID),
				ContextWindow: mi.ContextWindow,
				MaxTokens:     mi.MaxTokens,
				// 仅上游接口返回的上下文可信；硬编码估算值不展示数字。
				// 上游声明（API）或本工具手工实测均视为「有上下文可展示」；
				// 前端据 hand_measured 区分并加「实测」标注，不把实测冒充成官方值。
				HasContext:   mi.ContextFromAPI || mi.HandMeasured || mi.ContextFromUser,
				HandMeasured: mi.HandMeasured,
				CapSource:    capSourceOf(mi),
				// 能力标记与 /v1/models 同源，保证 UI 图标与接口声明一致。
				SupportsImages:    mi.SupportsImages,
				SupportsReasoning: mi.SupportsReasoning,
				SupportsTools:     mi.SupportsTools,
				// 可选上下文档位与 /v1/models 的 context_options 同源；
				// 当前值取逐模型配置（key 与 /v1/models 的 id 同格式）。
				ContextOptions: mi.ContextOptions,
			}
			// 思考档位同样与 /v1/models 同源：走同一个入口，
			// 面板上看到的档位就是投影时会实际下发的档位。
			row.SupportedEfforts, row.DefaultEffort = reasoning.ListingForKind(
				k.String(), mi.ID, mi.SupportedEfforts, mi.DefaultEffort)
			if p, ok := prices[mi.ID]; ok {
				row.Priced = p.IsExplicit() // 缺倍率字段（如 auto）不算已定价
				row.Rate = p.Rate
				row.Free = p.IsExplicit() && p.Rate == 0
				row.Note = p.Note
				row.Color = p.Color
			}
			rows = append(rows, row)
		}
		// 排序：免费在前（便于发现可用免费模型），其余按倍率升序，未定价置后
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if a.Priced != b.Priced {
				return a.Priced // 已定价的排前
			}
			if a.Rate != b.Rate {
				return a.Rate < b.Rate
			}
			return a.Model < b.Model
		})
		out = append(out, feesChannel{Channel: k.String(), Models: rows})
	}
	return out
}

// FeesInfo 返回「模型列表和费率」面板数据。
// 以各渠道当前生效的模型列表为基准（与 /v1/models 同源），逐行配上费率：
// 上游未返回倍率的模型标记 priced=false，前端显示 unknown。
func (a *App) FeesInfo() map[string]any {
	scopes := a.catalog.snapshot()
	// 旧缓存可能仍有已移除渠道；只过滤展示，不修改磁盘上的历史记录。
	for key, sc := range scopes {
		if sc.Channel == "cline" || sc.Channel == "oczen" || sc.Channel == "kilo" {
			delete(scopes, key)
		}
	}
	now := time.Now()

	modelsByKind := map[provider.Kind][]provider.ModelInfo{}
	seen := map[provider.Kind]map[string]bool{}
	pricing := make([]provider.ModelPricing, 0)
	var newest int64
	needRefresh := len(scopes) == 0
	for _, sc := range scopes {
		k := provider.Kind(sc.Channel)
		if seen[k] == nil {
			seen[k] = map[string]bool{}
		}
		for _, mi := range sc.Models {
			if seen[k][mi.ID] {
				continue
			}
			seen[k][mi.ID] = true
			modelsByKind[k] = append(modelsByKind[k], mi)
		}
		pricing = append(pricing, sc.Pricing...)
		for _, ts := range []int64{sc.ModelsStatus.LastSuccessAt, sc.PricingStatus.LastSuccessAt} {
			if ts > newest {
				newest = ts
			}
		}
		if len(sc.Models) > 0 && !fresh(sc.ModelsStatus, now, catalogTTL) {
			needRefresh = true
		}
	}
	if needRefresh {
		// 非强制刷新：只补拉过期/从未成功的项，新鲜数据不会重复打上游。
		a.RequestCatalogRefresh(false)
	}

	order := feeChannelOrderWithDynamic(modelsByKind)
	channels := buildFeesChannels(modelsByKind, pricing, order)
	channels = attachCatalogScopes(channels, scopes)

	a.pricingMu.Lock()
	errMsg := a.pricingErr
	a.pricingMu.Unlock()

	running, done := a.CatalogRefreshState()
	result := map[string]any{
		"refresh_running": running,
		"refresh_done":    done,
		"note":            "按账号分别查询；倍率为空表示上游未返回定价（未知），不代表免费。",
		"channels":        channels,
		"disclaimer":      "本工具仅展示各渠道返回的额度与倍率，不参与定价；以各上游官方页面为准。",
		"accounts":        len(scopes),
	}
	if newest > 0 {
		result["cached_at"] = time.Unix(newest, 0).Format("01-02 15:04")
	}
	if errMsg != "" {
		result["error"] = errMsg
	}
	return result
}

// attachCatalogScopes 把账号作用域快照挂到费率表上：
// 渠道级 accounts 给出每个账号的查询状态，行级 rates 给出各账号对同一模型的倍率，
// 便于识别「不同账号/等级倍率不同」或「某账号查询失败」。
func attachCatalogScopes(channels []feesChannel, scopes map[string]CatalogAccount) []feesChannel {
	byCh := map[string][]CatalogAccount{}
	for _, sc := range scopes {
		byCh[sc.Channel] = append(byCh[sc.Channel], sc)
	}
	for ch := range byCh {
		list := byCh[ch]
		sort.Slice(list, func(i, j int) bool { return list[i].UID < list[j].UID })
	}
	for i := range channels {
		list := byCh[channels[i].Channel]
		if len(list) == 0 {
			continue
		}
		accounts := make([]feesAccount, 0, len(list))
		for _, sc := range list {
			priced := 0
			for _, p := range sc.Pricing {
				if p.IsExplicit() {
					priced++
				}
			}
			accounts = append(accounts, feesAccount{
				UID:           sc.UID,
				Nickname:      sc.Nickname,
				Models:        len(sc.Models),
				Priced:        priced,
				ModelsStatus:  toFeesStatus(sc.ModelsStatus),
				PricingStatus: toFeesStatus(sc.PricingStatus),
			})
		}
		channels[i].Accounts = accounts

		for r := range channels[i].Models {
			row := &channels[i].Models[r]
			rates := make([]feesRate, 0, len(list))
			for _, sc := range list {
				fr := feesRate{UID: sc.UID, Nickname: sc.Nickname, Source: "unknown"}
				for k := range sc.Pricing {
					p := sc.Pricing[k]
					if p.Model != row.Model {
						continue
					}
					fr.Priced = p.IsExplicit()
					fr.Rate = p.Rate
					fr.Free = p.IsExplicit() && p.Rate == 0
					fr.Note = p.Note
					fr.Source = sc.PricingStatus.Source
					if fr.Source == "" {
						fr.Source = "api"
					}
					break
				}
				rates = append(rates, fr)
			}
			if len(rates) > 1 {
				row.Rates = rates
			}
		}
	}
	return channels
}

// toFeesStatus 把内部 Unix 秒状态转成面板可读的时间与陈旧标记。
func toFeesStatus(s QueryStatus) feesQueryStatus {
	out := feesQueryStatus{LastError: s.LastError, Source: s.Source}
	if s.LastSuccessAt > 0 {
		out.LastSuccessAt = time.Unix(s.LastSuccessAt, 0).Format("01-02 15:04")
	}
	if s.LastAttemptAt > 0 {
		out.LastAttemptAt = time.Unix(s.LastAttemptAt, 0).Format("01-02 15:04")
	}
	out.Stale = s.LastSuccessAt <= 0 || time.Since(time.Unix(s.LastSuccessAt, 0)) > catalogTTL
	return out
}

// capSourceOf 把 ModelInfo 的三个互斥来源位归成一个字符串，给面板逐行标注（R119）。
// 优先级 api > measured > user：同时置位时以最权威的为准（与 provider.ModelInfo 注释一致）。
func capSourceOf(mi provider.ModelInfo) string {
	switch {
	case mi.ContextFromAPI:
		return "api"
	case mi.HandMeasured:
		return "measured"
	case mi.ContextFromUser:
		return "user"
	}
	return ""
}

// RequestCatalogRefresh 登记一轮「模型目录 + 倍率」刷新，返回任务号。
//
// force=true 忽略 TTL（面板手动刷新、新账号就绪）；false 只补拉过期/从未成功项。
// 已有任务在跑时，本次请求进排队槽位并在当前轮结束后立即执行 —— 旧实现是单飞锁
// 直接 return，表现为「自动刷新期间点刷新没反应」，且前端无从分辨成功与丢弃。
func (a *App) RequestCatalogRefresh(force bool) uint64 {
	a.pricingMu.Lock()
	a.pricingSeq++
	id := a.pricingSeq
	if a.pricingBusy {
		a.pricingPending, a.pricingPendingForce = id, force
		a.pricingMu.Unlock()
		return id
	}
	a.pricingBusy = true
	a.pricingMu.Unlock()
	go a.catalogRefreshLoop(id, force)
	return id
}

// catalogRefreshLoop 跑完一轮后检查排队槽位；无排队才释放 busy，保证任务号单调完成。
func (a *App) catalogRefreshLoop(id uint64, force bool) {
	fn := a.refreshFn
	if fn == nil {
		fn = a.catalogRefreshOnce
	}
	for {
		func() {
			defer func() {
				// 单轮 panic 不能把 busy 永久钉住，否则前端只能等超时。
				if r := recover(); r != nil {
					log.Printf("catalog refresh panic task=%d err=%v stack=%s", id, r, debug.Stack())
				}
			}()
			fn(force)
		}()
		a.pricingMu.Lock()
		a.pricingDone = id
		if a.pricingPending != 0 {
			id, force = a.pricingPending, a.pricingPendingForce
			a.pricingPending, a.pricingPendingForce = 0, false
			a.pricingMu.Unlock()
			continue
		}
		a.pricingBusy = false
		a.pricingMu.Unlock()
		return
	}
}

// CatalogRefreshState 返回刷新队列状态，供 /api/fees 下发给前端判断「本轮是否真的跑完」。
func (a *App) CatalogRefreshState() (running bool, done uint64) {
	a.pricingMu.Lock()
	defer a.pricingMu.Unlock()
	return a.pricingBusy, a.pricingDone
}

// catalogRefreshOnce 按账号刷新模型目录与倍率，写入账号作用域缓存。
// force=true 忽略新鲜期；false 时仅补拉过期/从未成功的项。
// 不使用 Pool.Pick：查询结果不应受路由冷却、惩罚或粘性选号影响。
func (a *App) catalogRefreshOnce(force bool) {
	type job struct {
		rt       *Runtime
		uid      string
		au       *auth.Auth
		nickname string
	}
	var jobs []job
	for _, rt := range a.runtimesSnapshot() {
		// 旧 Qoder 已下线；无账号的公共目录渠道没有可查询的凭据。
		if rt == nil || rt.Pool == nil || rt.Upstream == nil || rt.Kind == provider.Qoder {
			continue
		}
		for _, st := range rt.Pool.List() {
			if st.Disabled {
				continue
			}
			au := rt.Pool.AuthByUID(st.UID)
			if au == nil {
				continue
			}
			jobs = append(jobs, job{rt: rt, uid: st.UID, au: au, nickname: st.Nickname})
		}
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, catalogWorkers)
	var mu sync.Mutex
	var errs []string
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					log.Printf("catalog refresh panic platform=%s uid=%s err=%v", j.rt.Kind, j.uid, r)
				}
			}()
			sem <- struct{}{}
			defer func() { <-sem }()
			if msg := a.refreshCatalogAccount(j.rt, j.uid, j.au, j.nickname, force); msg != "" {
				mu.Lock()
				errs = append(errs, msg)
				mu.Unlock()
			}
		}(j)
	}
	wg.Wait()
	if err := a.catalog.save(); err != nil {
		log.Printf("catalog cache save failed: %v", err)
	}

	sort.Strings(errs)
	a.pricingMu.Lock()
	if len(errs) > 0 {
		a.pricingErr = strings.Join(errs, "; ")
	} else {
		a.pricingErr = ""
	}
	a.pricingMu.Unlock()
}

// refreshCatalogAccount 刷新单个账号的目录与倍率；返回非空摘要表示本轮失败。
// 失败只更新该账号的错误与尝试时间，保留上次成功结果，不影响其他账号。
func (a *App) refreshCatalogAccount(rt *Runtime, uid string, au *auth.Auth, nickname string, force bool) string {
	now := time.Now()
	sc, _ := a.catalog.get(rt.Kind.String(), uid)
	sc.Channel = rt.Kind.String()
	sc.UID = uid
	sc.Nickname = nickname

	if err := provider.RenewIfNeeded(au, rt.Upstream, 10*time.Minute); err != nil {
		log.Printf("catalog token refresh failed platform=%s uid=%s err=%v", rt.Kind, uid, err)
	}

	failures := make([]string, 0, 2)

	if force || (!fresh(sc.ModelsStatus, now, catalogTTL) && !retryBlocked(sc.ModelsStatus, now)) {
		sc.ModelsStatus.LastAttemptAt = now.Unix()
		usedToken := au.AccessTokenValue()
		infos, err := rt.Upstream.FetchModels(au)
		if err != nil && a.refreshIfSessionDead(rt, au, usedToken, err) {
			infos, err = rt.Upstream.FetchModels(au)
		}
		switch {
		case err != nil:
			sc.ModelsStatus.LastError = shortErr(err)
			if len(sc.Models) == 0 && len(rt.StaticModels) > 0 {
				sc.Models = append([]provider.ModelInfo(nil), rt.StaticModels...)
				sc.ModelsStatus.Source = "static"
			}
			failures = append(failures, fmt.Sprintf("%s: models %s", rt.Kind, sc.ModelsStatus.LastError))
			log.Printf("catalog models failed platform=%s uid=%s err=%v", rt.Kind, uid, err)
		case len(infos) == 0:
			sc.ModelsStatus.LastError = "上游未返回模型列表"
			if len(sc.Models) == 0 && len(rt.StaticModels) > 0 {
				sc.Models = append([]provider.ModelInfo(nil), rt.StaticModels...)
				sc.ModelsStatus.Source = "static"
			}
		default:
			sc.Models = infos
			sc.ModelsStatus = QueryStatus{LastSuccessAt: now.Unix(), LastAttemptAt: now.Unix(), Source: "api"}
		}
	}

	if force || (!fresh(sc.PricingStatus, now, catalogTTL) && !retryBlocked(sc.PricingStatus, now)) {
		sc.PricingStatus.LastAttemptAt = now.Unix()
		usedToken := au.AccessTokenValue()
		pricing, err := rt.Upstream.FetchModelPricing(au)
		if err != nil && a.refreshIfSessionDead(rt, au, usedToken, err) {
			pricing, err = rt.Upstream.FetchModelPricing(au)
		}
		if err != nil {
			sc.PricingStatus.LastError = shortErr(err)
			failures = append(failures, fmt.Sprintf("%s: pricing %s", rt.Kind, sc.PricingStatus.LastError))
			log.Printf("catalog pricing failed platform=%s uid=%s err=%v", rt.Kind, uid, err)
		} else {
			sc.Pricing = pricing
			sc.PricingStatus = QueryStatus{LastSuccessAt: now.Unix(), LastAttemptAt: now.Unix(), Source: "api"}
		}
	}

	a.catalog.put(sc)
	return strings.Join(failures, "; ")
}

// loadPricingCache 从文件加载定价缓存。
func (a *App) loadPricingCache() {
	raw, err := os.ReadFile(a.pricingFP)
	if err != nil {
		return
	}
	var cache struct {
		Models  []provider.ModelPricing `json:"models"`
		Fetched string                  `json:"fetched"`
	}
	if err := json.Unmarshal(raw, &cache); err != nil {
		return
	}
	a.pricingMu.Lock()
	a.pricingCache = cache.Models
	if cache.Fetched != "" {
		if t, err := time.Parse(time.RFC3339, cache.Fetched); err == nil {
			a.pricingFetched = t
		}
	}
	a.pricingMu.Unlock()
}

// savePricingCache 持久化定价缓存到文件。
func (a *App) savePricingCache() {
	a.pricingMu.Lock()
	cache := struct {
		Models  []provider.ModelPricing `json:"models"`
		Fetched string                  `json:"fetched"`
	}{
		Models:  a.pricingCache,
		Fetched: a.pricingFetched.Format(time.RFC3339),
	}
	a.pricingMu.Unlock()
	raw, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(a.pricingFP, raw, 0o644)
}

// ---------------------------------------------------------------------------
// 日志
// ---------------------------------------------------------------------------

// logWriter 写日志文件。
type logWriter struct{ app *App }

func (w *logWriter) Write(p []byte) (int, error) {
	if w.app.logFile != nil {
		_, _ = w.app.logFile.Write(p)
	}
	// 运行统计：签到事件实时喂入（log 库单次 Write 即完整一行；非事件行
	// 只做至多 5 个锚定正则匹配即跳过，开销可忽略。与启动时的全量
	// RescanEventLog 按 uid|day 幂等去重，不会双计）
	if w.app.stats != nil {
		w.app.stats.ObserveLogLine(string(p))
	}
	return len(p), nil
}

// safeGo 带 panic 兜底的 goroutine 启动器。
func (a *App) safeGo(f func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("PANIC: %v", r)
			}
		}()
		f()
	}()
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

func normalizeMinutes(minutes []int) []int {
	seen := map[int]bool{}
	out := []int{}
	for _, m := range minutes {
		if m >= 0 && m < 24*60 && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	sort.Ints(out)
	return out
}

// lanIP 返回非环回的出站 IPv4/IPv6 地址（如 192.168.1.5），用于监听 0.0.0.0 时
// 面板提示局域网可用的 API 地址。UDP Dial 不实际发包，仅让内核选路由；
// 无网络/全部环回时返回空串，调用方自行兜底。
func lanIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:53")
	if err != nil {
		return ""
	}
	defer conn.Close()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr.IP == nil || addr.IP.IsLoopback() {
		return ""
	}
	return addr.IP.String()
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("01-02 15:04")
}

// unixOrZero 解冻时刻的 unix 秒（零值返回 0）。统一 24 小时制补充通道：
// "01-02 15:04" 文案虽是 24h 制，但跨零点的次日清晨时刻（如 07:07）仍易被
// 误读为「12 小时制丢了上午/下午」；面板拿到 until_ts 后可实时算出
// 「剩 11 时 53 分」，绝对时刻 + 相对时长并列展示，歧义自然消除。
func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
func shortUID(uid string) string {
	if len(uid) <= 10 {
		return uid
	}
	return uid[:10] + "…"
}

func shortErr(err error) string {
	s := strings.TrimSpace(err.Error())
	if len(s) > 120 {
		return s[:120]
	}
	return s
}
