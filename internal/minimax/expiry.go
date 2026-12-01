package minimax

// expiry.go 读取积分批次的到期时刻。
//
// /minimax-cloud/api/v1/credit/details 返回的是**按批**的积分账本：每批带
// credit_type（1 购买 / 2 签到）、granted_amount、remaining_amount、
// expire_at_ms。到期时间只在这一层有，登录 / 余额接口都不带；不读它，
// 账号的 earliest_expire 恒为空，选号永远排在「有到期信息」的账号之后。
//
// 口径按 MiniMax Code 客户端的「积分明细」页（Settings → Usage → Credit details）：
// 只统计 credit_type 1/2、剩余 > 0 且未过期的批次，取最小的 expire_at_ms。
// 账本分页读取（page_size 20，最多 10 页）；任何一页读不全就整体放弃 ——
// 只看到半份账本会算出偏早的到期日。读失败一律降级为空，不影响余额读取。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"wild-view/internal/auth"
	"wild-view/internal/provider"
)

const (
	// creditLedgerPage 单页批次条数（与官方客户端一致）。
	creditLedgerPage = 20
	// creditLedgerPages 最多翻页数：10×20 足够覆盖正常账号的账本。
	creditLedgerPages = 10
	// creditExpiryTTL 到期结果缓存时长。到期日是慢变量，缓存只为挡住
	// 「hover 明细 / 手动刷新」这类高频调用，避免反复翻十页账本。
	creditExpiryTTL = 5 * time.Minute
)

// creditExpiryEntry 一条账本缓存。ok 区分「读到但无有效批次」与「没读到」：
// 前者也缓存，避免零积分账号每次刷新都重翻账本。
//
// 缓存的是**整份有效批次列表**（不只是最早时刻）：面板要把每个积分包单独列出来，
// 只缓存最早值就得多读一遍账本。列表同时供到期计算与拆包展示，口径同源。
type creditExpiryEntry struct {
	packs   []creditPack
	fetched time.Time
	ok      bool
}

// creditPack 账本里的一条积分批次（购买 / 签到）。
//   - total  发放额（granted_amount），用于面板「已用」= total - remain
//   - remain 剩余额（remaining_amount）
//   - expire 到期时刻（毫秒）；0 = 不过期或未知
type creditPack struct {
	kind   int
	total  int64
	remain int64
	expire int64
}

func expiryCacheKey(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:8])
}

// creditPacks 返回账本里仍然有效（有剩余、未过期）的批次列表；读不到返回 (nil,false)。
// 第二个返回值为 false 时调用方应降级（余额照常，只是不拆包、不填到期）。
func (c *Client) creditPacks(a *auth.Auth) ([]creditPack, bool) {
	tok := tokenOf(a)
	if tok == "" {
		return nil, false
	}
	key := expiryCacheKey(tok)
	c.expMu.Lock()
	if c.expiries == nil {
		c.expiries = map[string]creditExpiryEntry{}
	}
	if e, ok := c.expiries[key]; ok && e.ok && time.Since(e.fetched) < creditExpiryTTL {
		c.expMu.Unlock()
		return e.packs, true
	}
	c.expMu.Unlock()

	packs, read := c.fetchCreditPacks(tok)
	c.expMu.Lock()
	if c.expiries == nil {
		c.expiries = map[string]creditExpiryEntry{}
	}
	if read {
		// 读全了才缓存（列表可为空：账号还没有有效批次）。读失败不缓存，
		// 下一轮刷新立刻重试，而不是把空值钉住 5 分钟。
		c.expiries[key] = creditExpiryEntry{packs: packs, fetched: time.Now(), ok: true}
	} else {
		delete(c.expiries, key)
	}
	c.expMu.Unlock()
	return packs, read
}

// creditExpiry 返回最早一笔仍然有效且有剩余的积分批次到期时刻；读不到返回零值。
func (c *Client) creditExpiry(a *auth.Auth) time.Time {
	packs, ok := c.creditPacks(a)
	if !ok {
		return time.Time{}
	}
	var earliest time.Time
	for _, p := range packs {
		if p.expire <= 0 {
			continue
		}
		t := time.UnixMilli(p.expire)
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest
}

// fetchCreditPacks 翻页读完整账本，返回有效批次；第二个返回值表示账本是否读全。
func (c *Client) fetchCreditPacks(tok string) ([]creditPack, bool) {
	now := time.Now()
	nowMS := now.UnixMilli()
	total := -1
	seen := 0
	var packs []creditPack
	for page := 1; page <= creditLedgerPages; page++ {
		status, raw, err := c.getJSON(c.apiHost()+EpCreditDetails+"?"+creditLedgerQuery(page), tok)
		if err != nil || status >= 400 {
			return nil, false
		}
		top, perr := decodeObject(raw)
		if perr != nil {
			return nil, false
		}
		body := businessObject(top)
		if code, _, ok := baseResp(body, top); ok && code != 0 {
			return nil, false
		}
		if total < 0 {
			rawTotal, has := body["total_count"]
			if !has {
				rawTotal, has = top["total_count"]
			}
			if !has {
				return nil, false // 没有总数就无法判断账本是否读完
			}
			total = int(intOfRaw(rawTotal))
			if total <= 0 {
				return nil, true // 空账本：合法结果，只是没有到期
			}
		}
		details := detailsArray(body)
		if len(details) == 0 {
			break
		}
		seen += len(details)
		for _, d := range details {
			if p, ok := packOfDetail(d, nowMS); ok {
				packs = append(packs, p)
			}
		}
		if seen >= total {
			break
		}
	}
	if seen < total {
		return nil, false // 账本没读全：半份账本会算错份额与到期
	}
	return packs, true
}

// packOfDetail 单条账本记录 → 有效批次：只认 credit_type 1/2、剩余 > 0 且未过期。
func packOfDetail(d map[string]json.RawMessage, nowMS int64) (creditPack, bool) {
	kind := int(intOfRaw(d["credit_type"]))
	if kind != 1 && kind != 2 {
		return creditPack{}, false // 其它类型语义未知，不参与
	}
	remain, ok := ledgerAmount(d["remaining_amount"])
	if !ok || remain <= 0 {
		return creditPack{}, false
	}
	end := intOfRaw(d["expire_at_ms"])
	if end <= 0 || end <= nowMS {
		return creditPack{}, false // 0/缺失 = 不过期或未知；已过期的批次不计
	}
	granted, hasGranted := ledgerAmount(d["granted_amount"])
	if !hasGranted || granted < remain {
		granted = remain
	}
	return creditPack{kind: kind, total: int64(math.Round(granted)), remain: int64(math.Round(remain)), expire: end}, true
}

// creditLedgerQuery 积分明细的查询参数（与官方客户端的明细页同形）。
func creditLedgerQuery(page int) string {
	q := url.Values{}
	q.Set("device_platform", "web")
	q.Set("is_desktop", "1")
	q.Set("desktop_version", "0.6.12")
	q.Set("page_number", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(creditLedgerPage))
	q.Set("include_expired", "true")
	return q.Encode()
}

// earliestLiveExpiry 从一批批次条目里取最早到期：只认 credit_type 1/2、
// 剩余 > 0 且 expires_at > now 的批次。
func earliestLiveExpiry(details []map[string]json.RawMessage, now time.Time) (time.Time, bool) {
	nowMS := now.UnixMilli()
	var minMS int64
	for _, d := range details {
		switch intOfRaw(d["credit_type"]) {
		case 1, 2: // 1 购买 / 2 签到；其它类型语义未知，不参与
		default:
			continue
		}
		if rest, ok := ledgerAmount(d["remaining_amount"]); !ok || rest <= 0 {
			continue
		}
		end := intOfRaw(d["expire_at_ms"])
		if end <= 0 || end <= nowMS {
			continue // 0/缺失 = 不过期或未知；已过期的批次不计
		}
		if minMS == 0 || end < minMS {
			minMS = end
		}
	}
	if minMS == 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(minMS), true
}

// ledgerAmount 解析账本金额：十进制字符串（可能带千分位逗号），负数按 0 处理。
// 与 amountOf 分开是刻意的 —— 后者服务于余额汇总的既有口径，这里只用于筛选，
// 解析不出来的批次直接跳过，不改变余额结果。
func ledgerAmount(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	} else {
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return 0, false
		}
		return f, true
	}
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f < 0 {
		return 0, true
	}
	return f, true
}

// expireAtString 到期时刻 → RFC3339（UTC+8），供 ResourceItem.ExpireAt 使用。
func expireAtString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(time.FixedZone("CST", 8*3600)).Format(time.RFC3339)
}

// expandCreditPacks 把「积分余额」聚合条目展开为逐包条目 + 残差。
//
// 只在有效批次剩余合计 ≤ 聚合余额时展开：账本比聚合大说明首页的 details 只是
// 一部分（或两边口径不同），这时拆包会显示不存在的份额，保留聚合更诚实。
// 残差（聚合余额 − 批次合计）单列一条，保证逐条相加仍等于面板总额。
func expandCreditPacks(items []provider.ResourceItem, packs []creditPack) []provider.ResourceItem {
	var packRemain int64
	for _, p := range packs {
		packRemain += p.remain
	}
	for i := range items {
		if items[i].Key != "credits" {
			continue
		}
		if packRemain > items[i].Remain {
			return items
		}
		out := make([]provider.ResourceItem, 0, len(packs)+1)
		out = append(out, creditPackItems(packs)...)
		if rest := items[i].Remain - packRemain; rest > 0 {
			res := items[i]
			res.Name = "积分余额（其他）"
			res.Total = rest
			res.Used = 0
			res.Remain = rest
			out = append(out, res)
		}
		return out
	}
	return items
}

// creditPackItems 逐包条目：购买 / 签到分别编号，带上到期时刻。
//
// ⚠️ Key 一律沿用「credits」而不是每包一个唯一键：ledger 差分按 Key 聚合余额再比对
// 快照（internal/ledger/credit.go），换键会让旧「credits」快照整体消失、每个新键
// 记一笔假入账。同键聚合后余额仍是全部批次剩余之和，与拆包前口径完全一致。
// 顺序按到期升序：ledger 的 expire 取「首个非空」，升序后恰好是最早到期。
func creditPackItems(packs []creditPack) []provider.ResourceItem {
	ordered := append([]creditPack{}, packs...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].expire < ordered[j].expire })
	out := make([]provider.ResourceItem, 0, len(ordered))
	buyN, signN := 0, 0
	for _, p := range ordered {
		used := p.total - p.remain
		if used < 0 {
			used = 0
		}
		var name string
		if p.kind == 2 {
			signN++
			name = fmt.Sprintf("签到积分 %d", signN)
		} else {
			buyN++
			name = fmt.Sprintf("购买积分 %d", buyN)
		}
		out = append(out, provider.ResourceItem{
			Name:     name,
			Total:    p.total,
			Used:     used,
			Remain:   p.remain,
			ExpireAt: expireAtString(time.UnixMilli(p.expire)),
			Key:      "credits",
			Usable:   true,
		})
	}
	return out
}
