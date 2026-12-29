package loomy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"wild-view/internal/auth"
	"wild-view/internal/provider"
)

// PetWorkConfigVersion 上游活动配置版本。快照会下发权威值；这里只是兜底。
//
// 证据：本机 %APPDATA%\Loomy\pet-work.json 的 configCache.config.configVersion
// 与 __tests__/pet-work-reward-tiers.integration.test.js 的 CONFIG_VERSION 一致。
const PetWorkConfigVersion = "pet-work-v1"

// PetWorkTier1 最低档位 ID。拿不到快照里的档位表时的兜底。
const PetWorkTier1 = "tier_1"

func (c *Client) BusinessDateOf(a *auth.Auth) (string, error) {
	d, ok, err := c.PetWorkSnapshot(a)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return d.BusinessDate, nil
}

func (c *Client) DailyCheckinReport(a *auth.Auth) (provider.CheckinReport, error) {
	daily, dailyErr := c.ClaimDailyCheckIn(a)
	var pe *provider.Error
	if daily.Status == provider.CheckinNoToken || (errors.As(dailyErr, &pe) && pe.Kind == provider.ErrSessionDead) {
		return daily, dailyErr
	}
	pet, petErr := c.petWorkReport(a, "")
	msg := daily.Msg + "；" + pet.Msg
	switch {
	case daily.Status == provider.CheckinClaimed || pet.Status == provider.CheckinClaimed:
		return provider.CheckinReport{Status: provider.CheckinClaimed, Msg: msg, Amount: daily.Amount + pet.Amount}, nil
	case errors.As(petErr, &pe) && pe.Kind == provider.ErrSessionDead:
		return provider.CheckinReport{Status: provider.CheckinError, Msg: msg}, petErr
	case dailyErr != nil:
		return provider.CheckinReport{Status: provider.CheckinError, Msg: msg}, dailyErr
	case daily.Status == provider.CheckinAlready:
		return provider.CheckinReport{Status: provider.CheckinAlready, Msg: msg}, nil
	default:
		pet.Msg = msg
		return pet, petErr
	}
}

// pointsEnvelope 积分面统一信封。Code 可能是字符串（"000000"）也可能是数字。
type pointsEnvelope struct {
	Code json.RawMessage `json:"code"`
	Desc string          `json:"desc"`
	Data json.RawMessage `json:"data"`
}

// decodePointsEnvelope 解析积分面信封。
//
// 把 Data 先紧凑化：标准库对 RawMessage 会保留源文本里的空白，直接二次
// json.Unmarshal 在缩进过的 JSON 上会失败。上游是否缩进不可控，故统一处理。
func decodePointsEnvelope(raw []byte) (pointsEnvelope, error) {
	var env pointsEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return env, err
	}
	if len(env.Data) > 0 {
		var compact bytes.Buffer
		if err := json.Compact(&compact, env.Data); err != nil {
			return env, err
		}
		env.Data = compact.Bytes()
	}
	return env, nil
}

// ok 报告信封 code 是否为成功码。
//
// 官方客户端判 data.code 存在且 != "000000" 为错（points-service.js:208），
// 故空 code 也算成功（部分接口不带 code）；数字 0 / 200 宽容处理。
func (e pointsEnvelope) ok() bool {
	raw := strings.Trim(strings.TrimSpace(string(e.Code)), `"`)
	switch raw {
	case "", "000000", "0", "200":
		return true
	}
	return false
}

// codeText 信封 code 的可读形态（日志/错误信息用）。
func (e pointsEnvelope) codeText() string {
	s := strings.Trim(strings.TrimSpace(string(e.Code)), `"`)
	if s == "" {
		return "absent"
	}
	return truncate(s, 40)
}

// petWorkSnapshot 快照的 data 段（只保留被消费的字段）。
type petWorkSnapshot struct {
	Enabled      bool   `json:"enabled"`
	BusinessDate string `json:"businessDate"`
	// Config 活动配置。历史形状可能把 configVersion 平铺在 data，故两者都读。
	Config struct {
		Enabled       bool   `json:"enabled"`
		BusinessDate  string `json:"businessDate"`
		ConfigVersion string `json:"configVersion"`
		Version       string `json:"version"`
		DailyMax      int64  `json:"dailyMaxPoints"`
		Tiers         []struct {
			TierID string `json:"tierId"`
			Score  int64  `json:"score"`
		} `json:"tiers"`
	} `json:"config"`
	ConfigVersion string `json:"configVersion"`
	Status        struct {
		EarnedPointsToday  int64    `json:"earnedPointsToday"`
		RewardedTierIDs    []string `json:"rewardedTierIds"`
		DailyRewardCapped  bool     `json:"dailyRewardCapped"`
		PendingReachedTier string   `json:"pendingReachedTierId"`
	} `json:"status"`
}

// PetWorkDaily 是本工具能看到的宠物打工当日状态（只读，给调用方判断用）。
type PetWorkDaily struct {
	Enabled       bool
	BusinessDate  string
	ConfigVersion string
	// EarnedPointsToday 今日已通过宠物打工获得的积分（上游口径）。
	EarnedPointsToday int64
	// RewardedTierIDs 今日已发放的档位。
	RewardedTierIDs []string
	// Capped 今日是否已封顶。
	Capped bool
	// NextTierID 当前可尝试申请的最低未领档位；空串表示没有可申请档位。
	NextTierID string
}

// nextTier 按快照里的档位表推出「当前应申请的档位」。
//
// 上游要的是 reachedTierId（已达档位）。我们拿不到该账号的轮次统计，故按
// 「已发档位的下一个」推进：已发 tier_1 -> 下次申请 tier_2。这样：
//   - 已领完 -> 空串（无需再发请求）；
//   - 一次都没领 -> tier_1（服务端会自行判定是否达标）。
func (s petWorkSnapshot) nextTier() string {
	tiers := s.Config.Tiers
	if len(tiers) == 0 {
		// 拿不到档位表：已发过 tier_1 就视为已完成（不猜更高档，绝不编造）。
		for _, id := range s.Status.RewardedTierIDs {
			if id == PetWorkTier1 {
				return ""
			}
		}
		return PetWorkTier1
	}
	done := make(map[string]bool, len(s.Status.RewardedTierIDs))
	for _, id := range s.Status.RewardedTierIDs {
		done[id] = true
	}
	for _, t := range tiers {
		if !done[t.TierID] {
			return t.TierID
		}
	}
	return ""
}

// configVersionOf 取快照里的配置版本（config.configVersion 优先，回退顶层，最后兜底常量）。
func (s petWorkSnapshot) configVersionOf() string {
	if v := strings.TrimSpace(s.Config.ConfigVersion); v != "" {
		return v
	}
	if v := strings.TrimSpace(s.Config.Version); v != "" {
		return v
	}
	if v := strings.TrimSpace(s.ConfigVersion); v != "" {
		return v
	}
	return PetWorkConfigVersion
}

// dailyView 把快照收敛成对外结构。
func (s petWorkSnapshot) dailyView() PetWorkDaily {
	return PetWorkDaily{
		Enabled:           s.Enabled,
		BusinessDate:      strings.TrimSpace(s.BusinessDate),
		ConfigVersion:     s.configVersionOf(),
		EarnedPointsToday: s.Status.EarnedPointsToday,
		RewardedTierIDs:   append([]string{}, s.Status.RewardedTierIDs...),
		Capped:            s.Status.DailyRewardCapped,
		NextTierID:        s.nextTier(),
	}
}

// petWorkEnvelopeData 领奖回执的 data 段（包含 status）。
type petWorkEnvelopeData struct {
	BusinessDate   string   `json:"businessDate"`
	GrantBatchID   string   `json:"grantBatchId"`
	Granted        *bool    `json:"granted"`
	Duplicate      *bool    `json:"duplicate"`
	GrantedPoints  *int64   `json:"grantedPoints"`
	GrantedTierIDs []string `json:"grantedTierIds"`
	Status         struct {
		EarnedPointsToday int64 `json:"earnedPointsToday"`
		DailyRewardCapped bool  `json:"dailyRewardCapped"`
	} `json:"status"`
}

// ---------------------------------------------------------------------------
// 请求
// ---------------------------------------------------------------------------

// pointsRequest 发一次积分面请求（只发 token 头，与官方客户端一致）。
//
// 与 applyAuth 的区别是刻意的：applyAuth 用于推理网关（Authorization + token 双写）；
// 积分面官方只发 token，照抄推理面的双写没有证据支撑，故这里单发。
func (c *Client) pointsRequest(method, path string, a *auth.Auth, body []byte) (*http.Response, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, c.baseURL()+path, rdr)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("token", session(a))
	req.Header.Set("traceparent", traceparent())
	req.Header.Set("loomy-version", AppVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp, raw, rerr
}

// PetWorkSnapshot 读一次宠物打工快照（只读，无副作用）。
//
// 返回 ok=false 表示活动关闭或快照不可用；err 只在传输/形状错误时非 nil。
func (c *Client) PetWorkSnapshot(a *auth.Auth) (PetWorkDaily, bool, error) {
	if session(a) == "" {
		return PetWorkDaily{}, false, nil
	}
	resp, raw, err := c.pointsRequest(http.MethodGet, EpPetWork, a, nil)
	if err != nil {
		return PetWorkDaily{}, false, err
	}
	if resp.StatusCode != http.StatusOK {
		return PetWorkDaily{}, false, &provider.Error{
			Kind: Classify(resp.StatusCode, string(raw)), Status: resp.StatusCode, Msg: truncate(string(raw), 200),
		}
	}
	if k := businessErrKind(string(raw)); k != provider.ErrNone {
		return PetWorkDaily{}, false, &provider.Error{Kind: k, Status: resp.StatusCode, Msg: truncate(string(raw), 200)}
	}
	env, envErr := decodePointsEnvelope(raw)
	if envErr != nil || !env.ok() {
		return PetWorkDaily{}, false, nil
	}
	var snap petWorkSnapshot
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &snap); err != nil {
			return PetWorkDaily{}, false, nil
		}
	}
	d := snap.dailyView()
	return d, d.Enabled, nil
}

// ClaimPetWorkReward 实现「带业务日的领奖」：申请当前该账号最低的未领档位。
//
// businessDate 必须来自快照（服务端业务日），不得用本机时钟猜：
// 上游显式校验 YYYY-MM-DD 且与快照自身比对（pet-work-service.js:960
// payload.businessDate !== daily.businessDate 即视为过期）。
//
// 状态映射（provider.CheckinStatus）：
//
//	enabled=false / 无快照           -> CheckinNoCampaign（活动可能未开，窗口内重试）
//	已全部领完 / duplicate / capped  -> CheckinAlready（当日完成）
//	granted=true 且 grantedPoints>0  -> CheckinClaimed（Amount=发放额）
//	granted=false 且无档位           -> CheckinError + error（未达档位，不得冒充领到）
//	401 / code 100002                -> *provider.Error{ErrSessionDead}
//	429 / 5xx / 形状突变             -> CheckinError（429 在 Classify 里优先于余额类判定）
func (c *Client) ClaimPetWorkReward(a *auth.Auth, businessDate string) (provider.CheckinReport, error) {
	if session(a) == "" {
		return provider.CheckinReport{Status: provider.CheckinNoToken, Msg: "账号缺少 session，请重新登录或导入"}, nil
	}
	if strings.TrimSpace(businessDate) == "" {
		return provider.CheckinReport{Status: provider.CheckinNoCampaign, Msg: "宠物打工缺少业务日"}, nil
	}
	return c.petWorkReport(a, strings.TrimSpace(businessDate))
}

func (c *Client) petWorkReport(a *auth.Auth, expectedDate string) (provider.CheckinReport, error) {
	ret := func(st provider.CheckinStatus, amount int64, msg string, err error) (provider.CheckinReport, error) {
		log.Printf("loomy pet-work uid=%s status=%s amount=%d", a.UID, st, amount)
		return provider.CheckinReport{Status: st, Msg: msg, Amount: amount}, err
	}
	snap, enabled, err := c.PetWorkSnapshot(a)
	if err != nil {
		return ret(provider.CheckinError, 0, "读取宠物打工快照失败", err)
	}
	if !enabled {
		return ret(provider.CheckinNoCampaign, 0, "宠物打工活动未开启", nil)
	}
	if snap.BusinessDate == "" || (expectedDate != "" && snap.BusinessDate != expectedDate) {
		return ret(provider.CheckinNoCampaign, 0, "宠物打工业务日缺失或已切换，跳过本轮", nil)
	}
	if snap.Capped || snap.NextTierID == "" {
		return ret(provider.CheckinAlready, 0, fmt.Sprintf("今日宠物打工积分已领取（%d 分）", snap.EarnedPointsToday), nil)
	}

	body, _ := json.Marshal(map[string]string{
		"businessDate":  snap.BusinessDate,
		"configVersion": snap.ConfigVersion,
		"reachedTierId": snap.NextTierID,
	})
	resp, raw, err := c.pointsRequest(http.MethodPost, EpPetWorkRewards, a, body)
	if err != nil {
		return ret(provider.CheckinError, 0, "领奖请求失败："+truncate(err.Error(), 80), err)
	}
	return interpretReward(resp.StatusCode, raw, snap.EarnedPointsToday, ret)
}

// interpretReward 把领奖回执翻译成结构化状态。
//
// 顺序是刻意的：业务码 -> 状态码 -> 形状 -> 已领标记 -> 发放额。错一步就是假成功。
func interpretReward(st int, raw []byte, earnedBefore int64,
	ret func(provider.CheckinStatus, int64, string, error) (provider.CheckinReport, error),
) (provider.CheckinReport, error) {
	// 1) 登录失效优先：本渠道把它塞在 HTTP 200 里（code 100002）。
	if k := businessErrKind(string(raw)); k == provider.ErrSessionDead {
		return ret(provider.CheckinError, 0, "session 已失效，待重新登录后重试",
			&provider.Error{Kind: k, Status: st, Msg: truncate(string(raw), 200)})
	}
	// 2) 429 必须先于余额类判定（不变量 15）：限流 body 常带 quota 字样。
	if st == http.StatusTooManyRequests {
		return ret(provider.CheckinError, 0, "领取被限流，稍后重试",
			&provider.Error{Kind: provider.ErrSoftRate, Status: st, Msg: truncate(string(raw), 200)})
	}
	// 3) 其它状态码错误。
	if st >= 400 {
		perr := &provider.Error{Kind: Classify(st, string(raw)), Status: st, Msg: truncate(string(raw), 200)}
		if perr.Kind == provider.ErrSessionDead {
			return ret(provider.CheckinError, 0, "session 已失效，待重新登录后重试", perr)
		}
		return ret(provider.CheckinError, 0, fmt.Sprintf("领奖失败 HTTP %d", st), perr)
	}

	// 4) 形状：必须是能解析的信封。
	env, envErr := decodePointsEnvelope(raw)
	if envErr != nil {
		return ret(provider.CheckinError, 0, "领奖回执无法解析（上游形状可能已变更）",
			errCheckinShape("rewards", string(raw)))
	}
	if !env.ok() {
		// 业务失败码：原文留痕，可重试。
		return ret(provider.CheckinError, 0, "领奖未成功（上游业务码 "+env.codeText()+"）",
			fmt.Errorf("loomy：领奖业务失败 code=%s desc=%s", env.codeText(), truncate(env.Desc, 120)))
	}
	if len(env.Data) == 0 {
		return ret(provider.CheckinError, 0, "领奖回执缺少 data（上游形状可能已变更）",
			errCheckinShape("rewards.data", "missing"))
	}

	var d petWorkEnvelopeData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return ret(provider.CheckinError, 0, "领奖回执 data 无法解析（上游形状可能已变更）",
			errCheckinShape("rewards.data", string(env.Data)))
	}

	// 5) 已领：duplicate 或 capped 是上游明确的「今日已处理」。
	if d.Duplicate != nil && *d.Duplicate {
		return ret(provider.CheckinAlready, 0, "今日宠物打工积分已领取", nil)
	}
	if d.Status.DailyRewardCapped && (d.Granted == nil || !*d.Granted) {
		return ret(provider.CheckinAlready, 0,
			fmt.Sprintf("今日宠物打工积分已封顶（%d 分）", d.Status.EarnedPointsToday), nil)
	}

	// 6) 发放额。
	granted := d.Granted != nil && *d.Granted
	pts := int64(0)
	if d.GrantedPoints != nil {
		pts = *d.GrantedPoints
	}
	if granted && pts > 0 {
		return ret(provider.CheckinClaimed, pts, fmt.Sprintf("宠物打工奖励 +%d 积分", pts), nil)
	}

	// 7) 未达档位（本工具最常见的结果，必须如实上报）。
	if len(d.GrantedTierIDs) == 0 && d.Granted != nil && !*d.Granted {
		msg := "宠物打工未达发放档位"
		if earnedBefore > 0 {
			msg = fmt.Sprintf("宠物打工今日已获得 %d 分，未达到下一档位", earnedBefore)
		}
		return ret(provider.CheckinError, 0, msg,
			fmt.Errorf("loomy：宠物打工未达档位（granted=%v duplicate=%v earnedBefore=%d）",
				boolText(d.Granted), boolText(d.Duplicate), earnedBefore))
	}

	// 8) 有档位但没给金额：领到了、金额未知（不编造，按快照差分）。
	if len(d.GrantedTierIDs) > 0 {
		delta := d.Status.EarnedPointsToday - earnedBefore
		if delta > 0 {
			return ret(provider.CheckinClaimed, delta,
				fmt.Sprintf("宠物打工奖励 +%d 积分（按快照差分推算）", delta),
				fmt.Errorf("loomy：领奖回执未回填 grantedPoints，按 earnedPointsToday 差分记账"))
		}
		return ret(provider.CheckinClaimed, 0,
			"宠物打工奖励已发放（上游未回填金额，按差分记账）",
			fmt.Errorf("loomy：领奖回执有档位但无金额，形状假设可能过时（%s）", truncate(string(env.Data), 160)))
	}

	return ret(provider.CheckinError, 0, "领奖结果无法判定（上游形状可能已变更）",
		errCheckinShape("rewards.semantics", string(env.Data)))
}

// boolText 三态布尔的可读形态（nil = 上游没给）。
func boolText(p *bool) string {
	switch {
	case p == nil:
		return "absent"
	case *p:
		return "true"
	default:
		return "false"
	}
}

// errCheckinShape 形状突变错误的统一构造（带分类，调度器日志能分辨根因）。
func errCheckinShape(where, detail string) error {
	return &provider.Error{Kind: provider.ErrClient,
		Msg: fmt.Sprintf("loomy checkin 回执形状异常(%s)：%s", where, truncate(detail, 160))}
}
