// wild-view 管理面板前端（原生 JS，无构建步骤，直接 fetch 管理 API）
"use strict";

const $ = (id) => document.getElementById(id);

// ---------- API 封装 ----------
// 管理 API 会话：cookie 为 HttpOnly 不读（fetch 需 same-origin 自动携带），
// 前端只持有「口令指纹」用于判断登录态（session=state.auth_session）。
let authSession = "";
async function api(path, body) {
  const opts = { method: "GET", headers: { "Content-Type": "application/json" }, credentials: "same-origin" };
  if (body !== undefined) {
    opts.method = "POST";
    opts.body = JSON.stringify(body);
  }
  const resp = await fetch(path, opts);
  const data = await resp.json().catch(() => ({}));
  if (!resp.ok) {
    if (resp.status === 401 && data.need_login) showLogin(); // 会话失效：即时弹登录层
    throw new Error(data.error || ("请求失败 " + resp.status));
  }
  return data;
}

// ---------- 管理面板登录 ----------
// 注意：id 一律带 admin 前缀，与「添加账号」弹层（loginOverlay/loginMsg）语义不同，切勿混用。
// 已渲染过面板数据时不再只盖一层遮罩，而是整页重载：彻底清掉 DOM/内存里的账号与密钥
// （登出或会话失效后残留展示不安全）。首次加载（state 为 null）不重载，避免死循环。
function showLogin(msg) {
  const hadData = state !== null;
  state = null;
  if (hadData) { location.reload(); return; }
  $("adminLoginOverlay").classList.remove("hidden");
  $("adminLoginErr").textContent = msg || "";
  $("adminLoginPass").focus();
}

async function submitLogin() {
  const pass = $("adminLoginPass").value;
  if (!pass) { $("adminLoginErr").textContent = "请输入管理员密码"; return; }
  $("btnAdminLogin").disabled = true;
  try {
    const r = await api("/api/auth/login", { password: pass });
    authSession = r.session || "";
    $("adminLoginPass").value = "";
    $("adminLoginOverlay").classList.add("hidden");
    await loadState();
    await loadFees();
  } catch (e) {
    $("adminLoginErr").textContent = e.message;
  } finally {
    $("btnAdminLogin").disabled = false;
  }
}

async function logout(msg) {
  try { await api("/api/auth/logout", {}); } catch (e) { /* 会话已失效也继续收敛到登录层 */ }
  authSession = "";
  showLogin(msg || "已退出登录");
}

// ensureSession 重新探测登录态：未登录弹登录层，否则加载面板数据。
// 用于密码变更/清空后重新同步（改密码会作废旧会话，清空密码则鉴权消失）。
async function ensureSession(msg) {
  try {
    const st = await api("/api/auth/state");
    if (st.auth_enabled && !st.auth_session) { showLogin(msg); return; }
    authSession = st.auth_session || "";
  } catch (e) { showLogin(msg); return; }
  await loadState();
}

// ---------- 工具 ----------
function esc(s) {
  return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({
    "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;",
  }[c]));
}

let toastTimer = null;
// toast 默认 3s；带降级说明的提示可传更长时长（内容更长，要留出阅读时间）。
function toast(msg, ms = 3000) {
  const t = $("toast");
  t.textContent = msg;
  t.classList.remove("hidden");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.classList.add("hidden"), ms);
}

function shortUid(uid) {
  if (!uid) return "";
  return uid.length <= 12 ? uid : uid.slice(0, 6) + "…" + uid.slice(-4);
}

// ---------- 全局状态 ----------
let state = null;

// ---------- 数据加载 ----------
async function loadState() {
  state = await api("/api/state");
  // 账号数据已变（刷新/签到/增删），明细缓存随之失效，避免 tooltip 展示旧余额。
  detailCache = {};
  render();
}

async function loadFees() {
  try {
    const fees = await api("/api/fees");
    lastFees = fees; // 供模型查找面板取全渠道模型（纯前端，不改后端）
    renderFees(fees);
    // 启动/自动刷新正在跑时接上同一轮询，避免面板停在旧数据上却显示成最终结果。
    if (fees.refresh_running) waitFeesRefresh(0);
  } catch (e) { /* 费率接口失败不阻塞 */ }
}

// waitFeesRefresh 等到「任务号 ≥ minTask 的那一轮」真正跑完再渲染。
// minTask=0 表示只接当前运行中的任务（页面加载场景）。上限 120 秒：
// 超时不谎报成功，提示后再点一次即可（后台任务仍在继续）。
async function waitFeesRefresh(minTask) {
  const btn = $("btnRefreshFees");
  btn.disabled = true;
  btn.textContent = "刷新中…";
  const deadline = Date.now() + 120000;
  try {
    for (;;) {
      await new Promise((res) => setTimeout(res, 1000));
      const fees = await api("/api/fees");
      lastFees = fees;
      if (!fees.refresh_running && fees.refresh_done >= minTask) {
        renderFees(fees);
        return fees;
      }
      if (Date.now() > deadline) {
        renderFees(fees);
        toast("刷新仍在后台进行，稍后再点一次即可看到最新结果");
        return fees;
      }
    }
  } finally {
    btn.disabled = false;
    btn.textContent = "刷新";
  }
}

async function refreshFees() {
  if ($("btnRefreshFees").disabled) return;
  try {
    const r = await api("/api/fees/refresh", {});
    const fees = await waitFeesRefresh(r.task_id || 0);
    if (fees && !fees.refresh_running && fees.refresh_done >= (r.task_id || 0)) {
      toast(fees.error ? "刷新完成，部分渠道失败" : "模型列表和费率已刷新");
    }
  } catch (e) { toast(e.message); }
}

// ---------- 模型查找（纯前端：从最近一次 /api/fees 结果里按关键字过滤） ----------
// lastFees 最近一次费率接口响应（loadFees/refreshFees 填充）；查找面板读它取全渠道模型。
let lastFees = null;
const MODEL_SEARCH_MAX = 12; // 结果上限：超出只提示、不纵向滚动，保证对话框固定高度

// collectAllModels 展平全渠道模型，附带裸名/完整 ID（完整 ID = 渠道/模型，即客户端该填的名字）。
function collectAllModels() {
  const out = [];
  for (const ch of (lastFees && lastFees.channels) || []) {
    for (const m of ch.models || []) {
      const raw = m.model;
      const short = raw.includes("/") ? raw.slice(raw.indexOf("/") + 1) : raw;
      const full = raw.includes("/") ? raw : (ch.channel ? `${ch.channel}/${raw}` : raw);
      out.push({ ch: ch.channel, m, short, full });
    }
  }
  return out;
}

function openModelSearch() {
  $("modelSearchOverlay").classList.remove("hidden");
  const inp = $("modelSearchInput");
  inp.value = "";
  renderModelSearch("");
  inp.focus();
}
function closeModelSearch() { $("modelSearchOverlay").classList.add("hidden"); }

// renderModelSearch 按关键字过滤全渠道模型并渲染（固定高度、限量、超出提示）。
// 关键字匹配完整 ID 或裸名（大小写不敏感）——两处都包含渠道名，故搜渠道亦可。
function renderModelSearch(q) {
  const kw = String(q || "").trim().toLowerCase();
  const all = collectAllModels();
  const hit = kw ? all.filter((x) => x.full.toLowerCase().includes(kw) || x.short.toLowerCase().includes(kw)) : all;
  const shown = hit.slice(0, MODEL_SEARCH_MAX);
  const box = $("modelSearchList");
  if (!shown.length) {
    box.innerHTML = `<div class="ms-empty">${all.length ? "无匹配模型" : "费率数据尚未加载，请点「刷新」后再试"}</div>`;
  } else {
    box.innerHTML = shown.map(({ ch, m, short, full }) => {
      const caps = [m.supports_images ? "👁" : "", m.supports_reasoning ? "🧠" : ""].join("");
      const ctx = (m.has_context && m.context_window) ? `(${fmtTokens(m.context_window)})` : "";
      const rate = m.free ? "Free" : (m.priced ? `x${m.rate.toFixed(2)}` : "unknown");
      return `<div class="ms-row" data-mid="${esc(full)}" role="button" tabindex="0" title="点击复制完整模型 ID：${esc(full)}">`
        + `<span class="badge ${chClass(ch)}">${esc(chLabel(ch))}</span>`
        + `<span class="ms-name">${esc(short)}</span>`
        + `<span class="ms-tags">${ctx}${caps}</span>`
        + `<span class="ms-rate">${esc(rate)}</span>`
        + `</div>`;
    }).join("");
  }
  // 底部提示：命中数 / 未显示数（结果超上限时明确告知，用户可细化关键字）。
  const hidden = hit.length - shown.length;
  $("modelSearchFoot").textContent = !all.length ? ""
    : (hit.length === 0 ? "无匹配"
      : (hidden > 0
        ? (kw ? `命中 ${hit.length} 个，仅显示前 ${shown.length} 个，还有 ${hidden} 个未显示，请细化关键字`
              : `共 ${hit.length} 个模型，仅显示前 ${shown.length} 个，输入关键字可缩小范围`)
        : `共 ${hit.length} 个匹配`));
}

// ---------- 积分明细 tooltip ----------
// 明细条数可能很多（TraeWork 每个签到奖励都是独立条目，常见 30+），
// 故分页展示：每页 DETAIL_PAGE_SIZE 条，页码状态存在 detailState 里，
// 翻页不重新请求（detailCache 已缓存该账号的完整响应）。
const DETAIL_PAGE_SIZE = 8;
let detailTimer = null;
let detailCache = {};
// detailState 当前 tooltip 的展示状态：{uid, page}。
// detailState 当前 tooltip 的展示状态：{uid, page}。
let detailState = null;

async function showCreditDetail(e, uid) {
  const el = e.currentTarget;
  if (detailTimer) { clearTimeout(detailTimer); detailTimer = null; }

  // 切换到另一个账号时重置页码；同一账号重复 hover 保留原页码。
  const page = (detailState && detailState.uid === uid) ? detailState.page : 0;

  let d = detailCache[uid];
  if (!d) {
    try {
      d = await api("/api/account/resource_detail", { uid });
      // 竞态守卫：等待接口期间鼠标已移开（hideCreditDetail 已排定关闭且未被
      // tip hover/翻页取消）→ 不再弹出，避免 tooltip 残留在页面上。
      if (detailTimer !== null) return;
      detailCache[uid] = d;
      syncCreditsFromDetail(uid, d);
    } catch (err) { return; }
  }
  if (!d || !d.items || !d.items.length) return;

  let tip = $("creditTip");
  if (!tip) {
    tip = document.createElement("div");
    tip.id = "creditTip";
    tip.className = "credit-tip";
    document.body.appendChild(tip);
  }

  const rect = el.getBoundingClientRect();
  detailState = { uid, page };
  renderCreditDetail();
  // 先渲染再量尺寸，才能决定向上还是向下弹出。
  const h = tip.offsetHeight;
  let top = rect.bottom + 4;
  if (top + h > window.innerHeight) top = Math.max(4, rect.top - h - 4);
  let left = rect.left;
  if (left + tip.offsetWidth > window.innerWidth) left = Math.max(4, window.innerWidth - tip.offsetWidth - 10);
  tip.style.left = left + "px";
  tip.style.top = top + "px";
}

// syncCreditsFromDetail 把卡片与汇总条的积分数字回写成明细响应的同源代码。
// 顶层原本是 pool 快照（仅刷新事件/30min 自动循环更新），明细是 hover 实时值，
// 区间内消耗会让「同屏两个数字对不上」；后端 ResourceDetail 现已把同一响应回写
// pool 快照，前端这里再把卡片与汇总条改为同源——弹层展开那一刻全屏数字一致。
// 只改展示状态与对应 DOM，不重请求、不全量重绘（全量重绘会替换正在 hover 的
// 卡片节点，tooltip 锚点与鼠标事件会丢）。
function syncCreditsFromDetail(uid, d) {
  const a = (state.accounts || []).find((x) => x.uid === uid);
  if (!a || a.credits_na) return;
  a.credits = d.usable_remain || 0;
  a.unusable_credits = d.unusable_remain || 0;
  a.expiring_credits = d.expiring_remain || 0;
  a.credits_stale = false;
  const cell = document.querySelector(`.acct-credits[data-uid="${uid}"]`);
  if (cell) cell.innerHTML = creditsText(a);
  renderSummary();
}

// renderCreditDetail 按 detailState 重绘 tooltip（含分页控件与可用/不可用小计）。
function renderCreditDetail() {
  const tip = $("creditTip");
  if (!tip || !detailState) return;
  const d = detailCache[detailState.uid];
  if (!d || !d.items || !d.items.length) return;

  const items = d.items.slice();
  // 临期判定与后端 provider.ExpireWithinDays 同口径：**自然日**粒度，今天算第 1 天。
  //   days=1 → 只算今天到期；days=7 → 今天起 7 个自然日内（含第 7 天全天）。
  // 旧实现用 now + days*24h 的滚动窗口，比后端宽一天（1 天窗口会把明早到期的也算进来），
  // 于是明细里的「临期」角标与卡片上的「临期额度」对不上。
  const expDays = state.expiring_days || 1;
  const DAY_MS = 24 * 3600 * 1000;
  // UTC+8 当日零点对应的 UTC 毫秒（与下方 expireAnchorUtc 的日期分支同一锚点）。
  const utc8DayStart = (ms) => Math.floor((ms + 8 * 3600 * 1000) / DAY_MS) * DAY_MS - 8 * 3600 * 1000;
  const expDeadline = utc8DayStart(Date.now()) + (expDays - 1) * DAY_MS;
  const withinExpiring = (utc) => utc8DayStart(utc) <= expDeadline;
  // expireAnchorUtc 到期锚点的真实 UTC 毫秒，与后端 provider.expireAnchor 同口径：
  //   日期粒度（YYYY-MM-DD）= UTC+8 该日零点（后端「到期日 ≤ 明天」的宽松判据）；
  //   RFC3339 = 精确时刻（如 gemini 的 5 小时/周配额窗口重置时间）。
  // 解析不出返回 null（该条目无到期信息）。旧实现用 split("-") + Number()，遇到
  // RFC3339 会得到 NaN 静默退化，故统一收口到这里。
  const expireAnchorUtc = (s) => {
    if (!s) return null;
    const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(s);
    if (m) return Date.UTC(+m[1], +m[2] - 1, +m[3]) - 8 * 3600 * 1000;
    const t = Date.parse(s);
    return Number.isNaN(t) ? null : t;
  };
  // 排序：临期（可消耗、有剩余、窗口内到期）→ 可用 → 已用完/不可用/仅展示垫底；组内按到期日升序。
  const expUtcOf = (it) => {
    const ms = expireAnchorUtc(it.expire_at);
    return ms === null ? Infinity : ms;
  };
  const groupOf = (it) => (it.usable && it.remain > 0) ? (withinExpiring(expUtcOf(it)) ? 0 : 1) : 2;
  items.sort((a, b) => groupOf(a) - groupOf(b) || expUtcOf(a) - expUtcOf(b));
  const pages = Math.max(1, Math.ceil(items.length / DETAIL_PAGE_SIZE));
  const page = Math.min(Math.max(0, detailState.page), pages - 1);
  detailState.page = page;
  const slice = items.slice(page * DETAIL_PAGE_SIZE, (page + 1) * DETAIL_PAGE_SIZE);

  // 有效期列仅当上游确实下发了到期时间时才出现——渠道未返回则不显示该列，
  // 避免一列全空或把「无到期信息」误读成「永不过期」。
  const hasExpiry = items.some((it) => it.expire_at);

  // 头部：翻页器在顶部居中，标题与条数分列两端（用户方案：翻页不跨出浮窗）。
  let html = `<div class="detail-head">`;
  html += `<span class="detail-count">共 ${items.length} 条</span>`;
  if (pages > 1) {
    html += `<span class="detail-pager">`;
    html += `<span class="detail-pg${page === 0 ? " off" : ""}" data-pg="${page - 1}">‹</span>`;
    html += `<span class="detail-pg-info">${page + 1} / ${pages}</span>`;
    html += `<span class="detail-pg${page >= pages - 1 ? " off" : ""}" data-pg="${page + 1}">›</span>`;
    html += `</span>`;
  }
  html += `<span class="detail-title">积分明细</span></div>`;
  html += `<table class="detail-table"><thead><tr><th>套餐</th><th>总额</th><th>已用</th><th>剩余</th>`;
  if (hasExpiry) html += `<th>有效期</th>`;
  html += `</tr></thead><tbody>`;
  for (const it of slice) {
    // 不可用额度整行淡显 + 角标，与可用额度区分开（如 TraeWork 的官方客户端专用池）。
    let cls = it.usable ? "" : ' class="detail-unusable"';
    let tag = "";
    if (!it.usable) {
      tag = '<span class="detail-tag" title="该额度仅供官方客户端使用，本工具无法消耗">不可用</span>';
    } else if (it.info_only) {
      // 单位与积分不同（如 MonkeyCode 的每日 Token 额度）：展示但不计入合计。
      tag = '<span class="detail-tag" title="单位与积分不同，仅作展示，不计入合计">仅展示</span>';
    }
    // 临期条目（可消耗且有剩余、窗口内到期，与后端 ExpiringWithin 余额口径一致）：
    // 整行淡红底 + 到期日红字 + 临期红章；已用完（remain=0）不标临期，避免与汇总口径打架。
    let expCell = "-", expCellCls = "";
    if (it.usable && it.remain > 0 && it.expire_at) {
      const expUtc = expireAnchorUtc(it.expire_at);
      if (expUtc !== null) {
        if (withinExpiring(expUtc)) {
          expCell = `${esc(it.expire_at)}<span class="detail-exp-tag" title="${expDays} 天内到期，优先消耗">临期</span>`;
          expCellCls = ' class="detail-exp"';
          cls = ' class="detail-exp-row"';
        } else {
          expCell = esc(it.expire_at);
        }
      } else {
        expCell = esc(it.expire_at);
      }
    }
    html += `<tr${cls}><td>${esc(it.name)}${tag}</td><td>${it.total}</td><td>${it.used}</td><td>${it.remain}</td>`;
    if (hasExpiry) html += `<td${expCellCls}>${expCell}</td>`;
    html += `</tr>`;
  }
  html += `</tbody></table>`;

  // 小计行：只在确实存在不可用额度时才拆开展示，否则保持单数字（不制造无意义的 0）。
  // 已用合计按**全量条目**求和，不受分页影响——每日发放类渠道（WorkBuddy 国际版每天
  // 发一个 30 分 Bonus Pack）的已用完套餐按到期日排序后落在末页，只看当前页的「已用」
  // 列会全是 0，用户据此以为消耗没被记录。口径与 Summarize 一致：跳过 info_only（单位
  // 不同）与不可用池（本工具消耗不到），只统计可用套餐。
  const usable = d.usable_remain || 0;
  const unusable = d.unusable_remain || 0;
  const usedTotal = items.reduce(
    (s, it) => s + ((it.usable && !it.info_only) ? (it.used || 0) : 0), 0);
  html += `<div class="detail-sum">`;
  html += `<span>可用 <b>${usable}</b></span>`;
  if (usedTotal > 0) {
    html += `<span class="detail-sum-used" title="该账号名下全部可用套餐的累计已用（含已用完、排在末页的历史套餐）">已用 <b>${usedTotal}</b></span>`;
  }
  if (unusable > 0) html += `<span class="detail-sum-unusable">不可用 <b>${unusable}</b></span>`;
  html += `</div>`;
  tip.innerHTML = html;
  tip.style.display = "block";

  // 翻页：只改状态重绘，不重新请求接口。事件重挂由 hideCreditDetail 统一负责。
  tip.querySelectorAll(".detail-pg").forEach((btn) => {
    if (btn.classList.contains("off")) return;
    btn.onclick = (ev) => {
      ev.stopPropagation();
      if (detailTimer) { clearTimeout(detailTimer); detailTimer = null; } // 翻页即取消关闭
      const target = Number(btn.dataset.pg);
      if (Number.isFinite(target)) { detailState.page = target; renderCreditDetail(); }
    };
  });
}

function hideCreditDetail() {
  detailTimer = setTimeout(() => {
    const tip = $("creditTip");
    if (tip) tip.style.display = "none";
  }, 300);
  const tip = $("creditTip");
  if (tip) {
    tip.onmouseenter = () => { if (detailTimer) { clearTimeout(detailTimer); detailTimer = null; } };
    tip.onmouseleave = () => { tip.style.display = "none"; };
  }
}

// ---------- 渲染 ----------
function render() {
  renderTopbar();
  renderSummary();
  renderAccounts();
  renderTimes();
}

// renderTopbar 顶栏 API 地址渲染：
// - 监听 127.0.0.1/localhost → 原样显示；
function renderTopbar() {
  $("ver").textContent = "v" + state.version;
  $("serverLine").textContent = state.running ? "服务运行中" : "服务未启动";
  $("aboutVer").textContent = state.version;

}

// 渠道显示名与 CSS 短类名（后端 group / 费率 channel 均为 provider.Kind）。
const CH_LABEL = { workbuddy: "WorkBuddyCN", workbuddyai: "WorkBuddyAI", traework: "TraeWork", traecode: "TraeCode", qoder: "Qoder", qodercn: "QoderCN", qodercom: "QoderCOM", qwenwork: "千问办公", glm: "智谱清言", raccoon: "商汤小浣熊", loomy: "Loomy", monkeycode: "MonkeyCode", minimax: "MiniMax", lobsterai: "LobsterAI", zcode: "ZCode", gemini: "Gemini", codearts: "CodeArts", officeace: "OfficeAce", modelscope: "ModelScope", modelscopeai: "ModelScopeAI", cline: "Cline", comate: "WPS Comate", lingxi: "WPS 灵犀", teleagent: "TeleAgent", deepai: "DeepAI Code", chatgpt: "ChatGPT Web", doubao: "豆包" };
const CH_CLASS = { workbuddy: "wb", workbuddyai: "wbai", traework: "trae", traecode: "traecode", qoder: "qoder", qodercn: "qodercn", qodercom: "qodercom", qwenwork: "qwenwork", glm: "glm", raccoon: "raccoon", loomy: "loomy", monkeycode: "monkeycode", minimax: "minimax", lobsterai: "lobsterai", zcode: "zcode", gemini: "gemini", codearts: "codearts", officeace: "officeace", modelscope: "modelscope", modelscopeai: "modelscopeai", cline: "cline", comate: "comate", lingxi: "lingxi", teleagent: "teleagent", deepai: "deepai", chatgpt: "chatgpt", doubao: "doubao" };
const chLabel = (k) => CH_LABEL[k] || "WorkBuddy";
const chClass = (k) => CH_CLASS[k] || (isCustomGroup(k) ? "custom" : "wb");
// chNameOf 数据驱动的渠道名（用量面板 / 流水 / 图表）：命中显示名则用显示名，
// 未收录的渠道**回退原 id** 而不是 chLabel 的 "WorkBuddy" —— 这些位置的值来自
// 历史流水，可能是新增/已删渠道，显示原 id 才有诊断价值（chLabel 的兜底是给
// 固定入口用的，那里必须有个能看的名字）。
const chNameOf = (k) => CH_LABEL[k] || k || "";
// hasNoCredits 该分组是否无积分概念（与后端 creditsNAKind 同口径）。
const hasNoCredits = (g) => NO_CREDITS_BUILTIN.has(g) || isCustomGroup(g);
// chPrefix 渠道前缀：客户端模型名必须带的渠道段（provider.Kind 即前缀，
// 例如小浣熊填 raccoon/<模型名>）。面板多处要展示「客户端该填什么」，
// 统一由此出口，避免各写一份副本随渠道增加而漂移。
const chPrefix = (k) => (k ? k + "/" : "");
// chPrefixChip 可点击复制的前缀标记：客户端配置模型名时直接粘贴。
// title 给出完整形态示例，说明这个前缀是干什么用的。
function chPrefixChip(k) {
  const p = chPrefix(k);
  if (!p) return "";
  return `<code class="ch-prefix" title="客户端模型名须以此前缀开头，如 ${esc(p)}&lt;模型名&gt;（点击复制前缀）"` +
    ` onclick="copyText('${esc(p)}','渠道前缀 ${esc(p)}')">${esc(p)}</code>`;
}
// 不支持显式签到（手动按钮）的渠道 —— 必须与后端 app.noExplicitCheckin 同口径
// （`internal/app/app.go`；两处不一致会出现「按钮亮着但点了必失败」或「按钮灰着但后端能签」）：
// 旧 Qoder 渠道无签到活动（qoder.DailyCheckin 直接返回错误，见 internal/qoder/client.go）；
// WorkBuddy 国际版不提供手动签到，而是自动对话保活领日活奖励；千问办公无签到活动；
// ZCode / Gemini 无签到活动（ZCode 的领取依赖网页验证码，本工具不实现）；
// 小浣熊（R65 setting_info 惰性落账）/ Loomy / MonkeyCode 已实现签到，保留手动按钮。
const NO_EXPLICIT_CHECKIN = new Set(["qoder", "workbuddyai", "glm", "qwenwork", "zcode", "gemini", "comate", "deepai", "chatgpt"]);
const noExplicitCheckin = (g) => NO_EXPLICIT_CHECKIN.has(g) || isCustomGroup(g);
// 导入型渠道：凭据由本机已登录的官方客户端提供，没有浏览器登录流程（见 internal/app/import_local.go）。
const IMPORT_LOCAL_CHANNELS = new Set(["raccoon", "loomy", "monkeycode", "officeace"]);
const isImportLocal = (ch) => IMPORT_LOCAL_CHANNELS.has(ch);
// 支持「网页版自动登录」的渠道：后端拉起独立 profile 的浏览器，用户在网页里登录，
// 后端经 CDP 捕获凭据（小浣熊：Cookie 里的 xhx_token）。
// 小浣熊两个集合都命中 —— 弹窗里同时给「网页版登录」与「从客户端导入」两个动作。
const WEB_LOGIN_CHANNELS = new Set(["raccoon", "loomy"]);
const hasWebLogin = (ch) => WEB_LOGIN_CHANNELS.has(ch);
// 无手动签到渠道的状态文案：国际版是「自动领日活奖励」，千问办公为「无签到」。
const NO_CHECKIN_TAG = { workbuddyai: "自动领日活奖励" };
const noCheckinText = (g) => NO_CHECKIN_TAG[g] || "无签到";
// 无积分概念的渠道：积分区域显示「不适用」，并隐藏刷新积分/明细入口。
// 历史名单（渠道本体已移除，仅为兼容旧 state/旧流水）：kilo / oczen / cline；
// 与后端 creditsNAKind 同口径。
// 自定义渠道：渠道名不在内建清单里（由 state.custom_channels 提供）。
const CUSTOM_CHANNEL_SET = () => new Set(((state && state.custom_channels) || []).map((c) => c.name));
const isCustomGroup = (g) => CUSTOM_CHANNEL_SET().has(g);
const NO_CREDITS_BUILTIN = new Set(["kilo", "oczen", "cline", "chatgpt"]);

// creditsText 账号卡片的积分文案。
// 拆成「可用 / 不可用 / 临期」三个数字：渠道（如 TraeWork）会下发官方客户端专用的
// 额度池，对本工具是看得见用不了的，混进一个数字会让人误判可用余额；
// 临期是可消耗余额中 24h 内（到期日≤明天）到期的部分，提示优先消耗。
// 不可用仅在 >0 时显示；临期同理，凭空多个灰/红 0 很吵。
// 旧版本 state 文件（v2.2.0 及之前，无 unusable 字段）读入后 credits_stale=true，
// 此时不把旧值当真值，改显示「待刷新」；自动刷新首刷成功后即变回真实拆分。
function creditsText(a) {
  if (a.credits_na) {
    return `<span class="credit-na" title="匿名通道无积分概念">不适用</span>`;
  }
  if (a.credits_stale) {
    return `<span class="credit-stale" title="余额口径已过期（旧版本状态文件），正在自动刷新…">待刷新</span>`;
  }
  // 计量单位由后端下发：ZCode 等渠道的额度是 **token 口径**（credits_unit="token"），
  // 混进「积分」文案会让人把它当余额看（用户 2026-10-17 的要求：Token 与积分分开显示）。
  const unit = a.credits_unit === "token" ? "Token" : "积分";
  let html = `<span class="credit-num">${a.credits}</span><span>可用${unit}</span>`;
  if ((a.expiring_credits || 0) > 0) {
    html += `<span class="credit-expiring"> (临期${a.expiring_credits})</span>`;
  }
  if ((a.unusable_credits || 0) > 0) {
    html += `<span class="credit-unusable"> (不可用${a.unusable_credits})</span>`;
  }
  return html;
}

// modelCoolingTag 模型级冷却标签：上游按模型独立限流时，只有被限流的模型不可选，
// 账号上其他模型仍可路由——故不能并进账号级冷却展示（那会让人误以为整个账号不可用）。
function modelCoolingTag(a) {
  const list = (a.model_cooling || []).map((m) => m.model);
  if (!list.length) return "";
  const text = list.join(" / ");
  return `<span class="tag warn" title="该账号在以下模型上被上游限流，其他模型仍可用：${esc(text)}">限流 ${esc(text)}</span>`;
}

// 渠道汇总固定顺序（与添加按钮布局一致；traecode 是别名池不单独出现，qoder 下线仅存量兜底）
const CH_SUMMARY_ORDER = ["workbuddy", "workbuddyai", "traework", "qodercn", "qodercom", "qwenwork", "glm", "minimax", "lobsterai", "zcode", "gemini", "codearts", "officeace", "qoder"];

// renderSummary 渠道积分汇总条：每渠道一行「可用总积分 / 临期」，末尾合计。
// 数据全部来自 state.accounts（pool 实时值），与账号卡片同源；
// 口径与 R17 一致：不可用额度只作角标、不进合计；credits_na（匿名）不参与合计。
// hiddenChannels 用户手动隐藏的渠道集合（账号区「渠道显示」功能）。
// 仅影响账号区与汇总条的展示，不影响后端路由/签到/额度刷新；持久化到 localStorage。
const HIDDEN_CH_KEY = "acct-hidden-channels";
let hiddenChannels = new Set();
try {
  const raw = JSON.parse(localStorage.getItem(HIDDEN_CH_KEY) || "[]");
  if (Array.isArray(raw)) hiddenChannels = new Set(raw.filter((x) => typeof x === "string" && x));
} catch (e) { hiddenChannels = new Set(); }

function persistHiddenChannels() {
  try { localStorage.setItem(HIDDEN_CH_KEY, JSON.stringify(Array.from(hiddenChannels))); } catch (e) { /* 忽略 */ }
}
function isChannelHidden(key) { return hiddenChannels.has(String(key || "")); }

function setChannelHidden(key, hidden) {
  key = String(key || "");
  if (!key) return;
  if (hidden) hiddenChannels.add(key); else hiddenChannels.delete(key);
  persistHiddenChannels();
  renderSummary();
  renderAccounts();
  applyChannelHidden();
}

// toggleHiddenChannelPicker 打开/收起渠道显示面板（面板里勾选可见渠道）。
function toggleHiddenChannelPicker() {
  const panel = $("hiddenChPanel");
  if (!panel) return;
  panel.classList.toggle("hidden");
  if (!panel.classList.contains("hidden")) renderHiddenChannelPicker();
}

function renderHiddenChannelPicker() {
  const panel = $("hiddenChPanel");
  if (!panel) return;
  const byCh = {};
  for (const a of state.accounts || []) {
    const g = a.group || "workbuddy";
    byCh[g] = (byCh[g] || 0) + 1;
  }
  const keys = Array.from(new Set([...CH_SUMMARY_ORDER.filter((k) => byCh[k]), ...Object.keys(byCh).filter((k) => !CH_SUMMARY_ORDER.includes(k)), ...hiddenChannels]));
  if (!keys.length) {
    panel.innerHTML = '<div class="hint">暂无可配置的渠道</div>';
    return;
  }
  panel.innerHTML = keys.map((k) => {
    const n = byCh[k] || 0;
    const checked = isChannelHidden(k) ? "" : "checked";
    const label = `${chLabel(k)}${n ? ` (${n}号)` : ""}`;
    return `<label class="hidden-ch-item"><input type="checkbox" data-hch="${esc(k)}" ${checked}><span>${esc(label)}</span></label>`;
  }).join("") + `<div class="hidden-ch-actions"><button class="btn tiny" id="btnShowAllChannels">全部显示</button><button class="btn tiny" id="btnHideUnusedChannels">仅留有账号渠道</button></div>`;
  panel.querySelectorAll("input[data-hch]").forEach((inp) => {
    inp.addEventListener("change", () => setChannelHidden(inp.dataset.hch, !inp.checked));
  });
  const showAll = panel.querySelector("#btnShowAllChannels");
  if (showAll) showAll.onclick = () => { hiddenChannels.clear(); persistHiddenChannels(); renderSummary(); renderAccounts(); applyChannelHidden(); renderHiddenChannelPicker(); };
  const hideUnused = panel.querySelector("#btnHideUnusedChannels");
  if (hideUnused) hideUnused.onclick = () => {
    const by = {};
    for (const a of state.accounts || []) { const g = a.group || "workbuddy"; by[g] = (by[g] || 0) + 1; }
    hiddenChannels = new Set(keys.filter((k) => !by[k]));
    persistHiddenChannels();
    renderSummary(); renderAccounts(); applyChannelHidden(); renderHiddenChannelPicker();
  };
}

// applyChannelHidden 账号区按隐藏集合切 .hidden（卡片与列表行共用同一条判据）。
function applyChannelHidden() {
  const grid = $("acctList");
  if (!grid) return;
  grid.querySelectorAll(".acct-card, .acct-row").forEach((card) => {
    const key = card.dataset.group || "";
    card.classList.toggle("hidden", isChannelHidden(key));
  });
  // 全部账号都被隐藏时给出恢复入口提示。
  let tip = $("acctHiddenTip");
  if (!tip) {
    tip = document.createElement("div");
    tip.id = "acctHiddenTip";
    tip.className = "empty hidden";
    grid.parentNode.insertBefore(tip, grid.nextSibling);
  }
  const units = grid.querySelectorAll(".acct-card, .acct-row");
  const shown = Array.from(units).filter((u) => !u.classList.contains("hidden")).length;
  const hide = units.length > 0 && shown === 0 && hiddenChannels.size > 0;
  tip.classList.toggle("hidden", !hide);
  if (hide) tip.textContent = `已隐藏 ${hiddenChannels.size} 个渠道的账号 · 点击上方「⛭ 渠道显示」恢复`;
}

function renderSummary() {
  const el = $("creditSummary");
  if (!el) return;
  if (!state.accounts.length) { el.classList.add("hidden"); return; }
  el.classList.remove("hidden");

  const byCh = {};
  for (const a of state.accounts) {
    const g = a.group || "workbuddy";
    let c = byCh[g];
    if (!c) { c = byCh[g] = { n: 0, credits: 0, expiring: 0, unusable: 0, stale: 0, na: false }; }
    c.n++;
    if (a.credits_na) { c.na = true; continue; }
    c.credits += a.credits || 0;
    c.expiring += a.expiring_credits || 0;
    c.unusable += a.unusable_credits || 0;
    if (a.credits_stale) c.stale++;
  }

  const fmt = (n) => n.toLocaleString("zh-CN");
  // 已知渠道按固定顺序，未知渠道（新增时）按字母序垫后，保证不丢行
  const chsAll = CH_SUMMARY_ORDER.filter((k) => byCh[k])
    .concat(Object.keys(byCh).filter((k) => !CH_SUMMARY_ORDER.includes(k)).sort());
  const hiddenInSummary = chsAll.filter((k) => isChannelHidden(k));
  const chs = chsAll.filter((k) => !isChannelHidden(k));

  let total = 0, totalExp = 0, staleChs = 0;
  let html = `<span class="cs-title">积分汇总</span>`;
  for (const k of chs) {
    const c = byCh[k];
    const allStale = c.stale === c.n;
    // R17 口径：口径过期的数字不当真值——全渠道待刷新时不进合计
    // （否则"待刷新"的旧值会悄悄抬高合计，用户看到的数字无从解释）。
    if (!c.na && !allStale) { total += c.credits; totalExp += c.expiring; }
    if (!c.na && allStale) staleChs++;
    let body;
    if (c.na) {
      body = `<span class="credit-na">不适用</span>`;
    } else if (allStale) {
      body = `<span class="credit-stale">待刷新</span>`;
    } else {
      body = `<span class="cs-num">${fmt(c.credits)}</span>`
        + (c.expiring > 0 ? `<span class="cs-exp" title="今日到期（次日 00:00 失效算今日），选号时优先消耗">临期${fmt(c.expiring)}</span>` : "")
        + (c.unusable > 0 ? `<span class="cs-unu" title="账号名下、本工具不可消耗的额度（不计入合计）">不可用${fmt(c.unusable)}</span>` : "")
        + (c.stale > 0 ? `<span class="cs-stale" title="部分账号余额待刷新">${c.stale} 待刷新</span>` : "");
    }
    html += `<span class="cs-chip"><span class="badge ${chClass(k)}">${esc(chLabel(k))}</span>`
      + `<span class="cs-n">${c.n}号</span>${body}</span>`;
  }
  if (hiddenInSummary.length) {
    html += `<span class="cs-chip clickable cs-hidden" data-hidden-toggle="1" role="button" tabindex="0"`
      + ` title="有 ${hiddenInSummary.length} 个渠道被隐藏，点击打开渠道显示设置">`
      + `<span class="cs-n">已隐藏</span><span class="cs-num">${hiddenInSummary.length}渠道</span></span>`;
  }
  html += `<span class="cs-chip cs-total" title="各渠道可用积分合计（不含「不可用」与匿名通道）">`
    + `<span class="cs-title">合计</span><span class="cs-num">${fmt(total)}</span>`
    + (totalExp > 0 ? `<span class="cs-exp">临期${fmt(totalExp)}</span>` : "")
    + (staleChs > 0 ? `<span class="cs-stale" title="有渠道整体待刷新，未计入合计">${staleChs} 渠道待刷新</span>` : "")
    + `</span>`;
  el.innerHTML = html;
}
// acctView 账号页视图：card（两列卡片，默认）/ list（按渠道分组的单表）。
// 偏好只存 localStorage（与其它本地开关同款「失败静默」），不做服务端持久化；
// 读到非 "list" 一律回退卡片。
const ACCT_VIEW_KEY = "acct-view";
let acctView = "card";
try { if (localStorage.getItem(ACCT_VIEW_KEY) === "list") acctView = "list"; } catch (e) { /* 存储不可用 */ }

function persistAcctView() {
  try { localStorage.setItem(ACCT_VIEW_KEY, acctView); } catch (e) { /* 忽略 */ }
}

// syncAcctViewSeg 同步视图切换的按钮高亮（唯一真相 = acctView）。
function syncAcctViewSeg() {
  const seg = $("acctViewSeg");
  if (!seg) return;
  seg.querySelectorAll(".seg-btn").forEach((b) => {
    b.classList.toggle("active", b.dataset.view === acctView);
  });
}

// setAcctView 切换视图：落盘 + 高亮 + 重渲染账号区（汇总条与费率与视图无关，不重算）。
function setAcctView(v) {
  acctView = v === "list" ? "list" : "card";
  persistAcctView();
  syncAcctViewSeg();
  renderAccounts();
}

function renderAccounts() {
  const grid = $("acctList");
  const empty = $("acctEmpty");
  if (!state.accounts.length) {
    grid.innerHTML = "";
    grid.classList.remove("list-mode");
    empty.classList.remove("hidden");
    return;
  }
  empty.classList.add("hidden");

  const listMode = acctView === "list";
  grid.classList.toggle("list-mode", listMode);
  if (listMode) {
    grid.innerHTML = acctGroupsHtml();
    return;
  }

  grid.innerHTML = state.accounts.map((a) => {
    const group = chClass(a.group);
    const groupName = chLabel(a.group);
    const noCheckin = noExplicitCheckin(a.group); // 无显式签到，签到按钮灰掉
    const noCheckinTitle = a.group === "workbuddyai"
      ? "无需手动签到：定时自动对话保活并领取日活奖励"
      : `${groupName} 不支持手动签到`;

    // 签到状态徽标。判断顺序：**先判「本渠道无签到」再判时间戳**。
    // 反过来会让灰分支永不可达——无签到渠道被旧版本写过一次时间戳后，
    // 面板上就永远是红色「签到失败」，即使积分照常到账。
    // 判据只看 noCheckin：旧版本写下的 ok=true 也不该让一个根本没有签到活动的渠道
    // 显示绿色「签到成功」。
    const checkinTag = noCheckin
      ? `<span class="tag neutral" title="${esc(noCheckinTitle)}">${noCheckinText(a.group)}</span>`
      : a.checkin_disabled
        ? '<span class="tag neutral" title="该账号已暂停签到，恢复后照常定时签到">已暂停签到</span>'
        : a.last_checkin_at
          ? `<span class="tag ${a.last_checkin_ok ? "ok" : "bad"}">${a.last_checkin_ok ? "签到成功" : "签到失败"}</span>`
          : '<span class="tag neutral">未签到</span>';

    const disabledClass = a.disabled ? " disabled" : "";

    // 冷却标签（后端 pool.Status 已透出 cooling/until/reason，此前前端未渲染）。
    // 为什么需要：账号被冷却时挑号会跳过它，表现为「积分明明很多却报 503/上游限流」，
    // 而卡片上毫无提示——用户只能靠猜。这里把「冷却到几点 + 原因」直接摆出来。
    // until 由后端 fmtTime 预格式化为 "01-02 15:04"，为空则退化为「冷却中」。
    const coolingTag = "";
    const coolingClass = "";
    const checkinBtn = noCheckin || a.checkin_disabled
      ? `<span class="icon-op off" title="${a.checkin_disabled ? "已暂停签到" : esc(noCheckinTitle)}" onclick="return false">✓</span>`
      : `<span class="icon-op" title="签到" onclick="checkin('${a.uid}')">✓</span>`;

    // 无积分渠道（历史数据）只隐藏「刷新积分」，其余账号操作照常。
    const noCredits = hasNoCredits(a.group);
    const ops = `${checkinBtn}
          ${noCredits ? "" : `<span class="icon-op" title="刷新积分" onclick="refreshOne('${a.uid}')">↻</span>`}
          <span class="icon-op danger" title="删除账号" onclick="removeAcct('${a.uid}')">✕</span>`;

    // 账号级签到暂停：只停该账号的签到，不影响对话与余额刷新。
    // 刻意放在签到状态标签旁边（而不是顶部图标行，那里挨着「刷新/删除」，
    // 容易被读成停用整个账号），并用文字而非图标。无签到活动的渠道不显示。
    const pauseBtn = noCheckin ? "" : a.checkin_disabled
      ? `<button class="checkin-toggle on" title="恢复该账号的定时与手动签到" onclick="toggleCheckinPaused('${a.uid}', false)">恢复签到</button>`
      : `<button class="checkin-toggle" title="暂停该账号的定时与手动签到（不影响对话与余额刷新）" onclick="toggleCheckinPaused('${a.uid}', true)">暂停签到</button>`;
    // 小浣熊新手任务（首次电脑端/手机端登录奖励，各 3000 分）：仅 raccoon 渠道显示。
    const onboardingBtn = a.group === "raccoon"
      ? `<button class="checkin-toggle" title="查看/领取新手任务（首次电脑端与手机端登录奖励，各 3000 分）" onclick="openRaccoonOnboarding('${a.uid}')">新手任务</button>`
      : "";
    const nameHtml = `<span class="acct-name editable" title="点击修改显示名" onclick="openRename('${a.uid}','${esc(a.nickname || shortUid(a.uid)).replace(/'/g, "&#39;")}')">${esc(a.nickname || shortUid(a.uid))}</span>`;

    return `
    <div class="acct-card${disabledClass}${coolingClass}">
      <div class="acct-top">
        <div>
          <span class="badge ${group}">${groupName}</span>${chPrefixChip(a.group)}
          ${nameHtml}
        </div>
        <div class="acct-ops">
          ${ops}
        </div>
      </div>
      <div class="acct-uid">UID: ${esc(shortUid(a.uid))}</div>
      <div class="acct-mid">
        <div class="acct-credits" data-uid="${a.uid}"${noCredits ? "" : ` onmouseenter="showCreditDetail(event,'${a.uid}')" onmouseleave="hideCreditDetail()"`}>${creditsText(a)}</div>
        <div class="acct-checkin">${coolingTag}${checkinTag}${modelCoolingTag(a)}${pauseBtn}${onboardingBtn}</div>
      </div>
    </div>`;
  }).join("");
  applyChannelHidden();
}

// ---------- 列表视图（按渠道分组的单表；与卡片互斥） ----------
// 五列：平台 / 账号 / 积分 / 状态 / 操作。状态与操作刻意与卡片同源（同函数、同标识），
// 不在列表里另立一套判据。平台列只有徽标，渠道名不重复。
function acctRowHtml(a) {
  const group = chClass(a.group);
  const groupName = chLabel(a.group);
  const noCheckin = noExplicitCheckin(a.group);
  const noCheckinTitle = a.group === "workbuddyai"
    ? "无需手动签到：定时自动对话保活并领取日活奖励"
    : `${groupName} 不支持手动签到`;
  const checkinTag = noCheckin
    ? `<span class="tag neutral" title="${esc(noCheckinTitle)}">${noCheckinText(a.group)}</span>`
    : a.checkin_disabled
      ? '<span class="tag neutral" title="该账号已暂停签到，恢复后照常定时签到">已暂停签到</span>'
      : a.last_checkin_at
        ? `<span class="tag ${a.last_checkin_ok ? "ok" : "bad"}">${a.last_checkin_ok ? "签到成功" : "签到失败"}</span>`
        : '<span class="tag neutral">未签到</span>';
  const coolingTag = a.cooling
    ? `<span class="tag warn" title="${esc(a.reason || "冷却中")}">冷却至 ${esc(a.until || "-")}</span>`
    : "";
  const disabledTag = a.disabled ? '<span class="tag neutral">已停用</span>' : "";

  const checkinBtn = noCheckin || a.checkin_disabled
    ? `<span class="icon-op off" title="${a.checkin_disabled ? "已暂停签到" : esc(noCheckinTitle)}" onclick="return false">✓</span>`
    : `<span class="icon-op" title="签到" onclick="checkin('${a.uid}')">✓</span>`;
  const pauseBtn = noCheckin ? "" : a.checkin_disabled
    ? `<button class="checkin-toggle on" title="恢复该账号的定时与手动签到" onclick="toggleCheckinPaused('${a.uid}', false)">恢复签到</button>`
    : `<button class="checkin-toggle" title="暂停该账号的定时与手动签到（不影响对话与余额刷新）" onclick="toggleCheckinPaused('${a.uid}', true)">暂停签到</button>`;
  const noCredits = hasNoCredits(a.group);
  const onboardingBtn = a.group === "raccoon"
    ? `<button class="checkin-toggle" title="查看/领取新手任务（首次电脑端与手机端登录奖励，各 3000 分）" onclick="openRaccoonOnboarding('${a.uid}')">新手任务</button>`
    : "";
  const ops = `${checkinBtn}${pauseBtn}${onboardingBtn}
    ${noCredits ? "" : `<span class="icon-op" title="刷新积分" onclick="refreshOne('${a.uid}')">↻</span>`}
    <span class="icon-op danger" title="删除账号" onclick="removeAcct('${a.uid}')">✕</span>`;
  const name = esc(a.nickname || shortUid(a.uid)).replace(/'/g, "&#39;");
  const cls = "acct-row" + (a.disabled ? " disabled-row" : "") + (a.cooling ? " cooling-row" : "");
  return `
    <tr class="${cls}" data-group="${esc(a.group || "workbuddy")}">
      <td class="cell-platform"><span class="badge ${group}">${groupName}</span>${chPrefixChip(a.group)}</td>
      <td class="cell-acct"><span class="acct-name editable" title="点击修改显示名" onclick="openRename('${a.uid}','${name}')">${esc(a.nickname || shortUid(a.uid))}</span><div class="cell-uid">UID: ${esc(shortUid(a.uid))}</div></td>
      <td class="num cell-credits acct-credits" data-uid="${a.uid}"${noCredits ? "" : ` onclick="showCreditDetail(event,'${a.uid}')" title="点击查看积分明细" role="button" tabindex="0" onkeydown="if(event.key==='Enter'||event.key===' '){event.preventDefault();showCreditDetail(event,'${a.uid}')}"`}>${creditsText(a)}</td>
      <td class="cell-tags">${coolingTag}${disabledTag}${checkinTag}</td>
      <td class="cell-ops">${ops}</td>
    </tr>`;
}

// acctGroupsHtml 列表整表：单 <table>、唯一表头，表体按渠道分段（每段一个 tbody）。
// 分组顺序沿用 state.accounts 的到达顺序（后端已按渠道序下发），组内保持原序。
function acctGroupsHtml() {
  const order = [];
  const rows = new Map();
  for (const a of state.accounts) {
    const g = a.group || "workbuddy";
    if (!rows.has(g)) { rows.set(g, []); order.push(g); }
    rows.get(g).push(a);
  }
  const body = order.map((g) =>
    `<tbody class="acct-group" data-group="${esc(g)}">${rows.get(g).map(acctRowHtml).join("")}</tbody>`).join("");
  return `<div class="tbl-scroll"><table class="acct-table" id="acctTable">`
    + `<thead><tr><th class="col-platform">平台</th><th class="col-acct">账号</th>`
    + `<th class="num col-credits">积分</th><th class="col-status">状态</th><th class="col-ops">操作</th></tr></thead>`
    + body + `</table></div>`;
}

function renderTimes() {
  const box = $("timesBox");
  box.innerHTML = (state.checkin_times || []).map((t) =>
    `<span class="time-chip" title="点击删除" onclick="delTime('${t}')">${t} ✕</span>`).join("");
  $("nextCheckin").textContent = state.next_checkin || "-";
}

function renderFees(fees) {
  const box = $("feesBox");
  const channels = fees.channels || [];

  if (channels.length === 0) {
    box.innerHTML = `<div class="note">${esc(fees.note || "")}</div>
      <div class="note">${esc(fees.disclaimer || "")}</div>`;
    return;
  }

  let html = `<div class="note">${esc(fees.note || "")}</div>`;
  if (fees.cached_at) html += `<div class="note">费率上次更新：${esc(fees.cached_at)}</div>`;
  if (fees.error) html += `<div class="note" style="color:var(--danger)">${esc(fees.error)}</div>`;

  const UNKNOWN_TIP = "上游未返回，请在客户端自行确认";

  const modelTip = (channel, model) => [
    `渠道：${chLabel(channel)}`,
    `模型：${model.model}`,
    model.id ? `模型 ID：${model.id}` : "",
  ].filter(Boolean).join("\n");

  // 能力图标：模型 ID 后的小标记，title 属性提供文字描述。
  // 只展示上游明确声明的能力；未声明的（字段缺失或上游返回 false）不显示图标。
  // tool_calls 不展示：几乎所有模型都支持，图标信息量低。
  const capIcons = (m) => {
    if (!m) return "";
    const caps = [];
    if (m.supports_images) {
      caps.push(`<span class="cap-icon cap-img" title="支持图像输入（多模态视觉）：可直接发送图片给该模型">👁</span>`);
    }
    if (m.supports_reasoning) {
      caps.push(`<span class="cap-icon cap-reason" title="支持思考/推理模式：回复前会进行推理（可能含 reasoning_content）">🧠</span>`);
    }
    return caps.length > 0 ? ` <span class="cap-icons">${caps.join("")}</span>` : "";
  };

  // 上下文标记：模型 ID 后的 (1M)/(180K) 小字标。
  // 只在上游接口真实返回时展示（has_context），不拿估算值充数。
  const ctxTag = (m) => {
    if (!m || !m.has_context || !m.context_window) return "";
    return ` <span class="ctx-tag" title="上下文窗口：${fmtTokens(m.context_window)} tokens">(${fmtTokens(m.context_window)})</span>`;
  };

  // 单行倍率单元格。同一模型在不同账号上倍率不同时，额外展开「按账号」明细：
  // 渠道级数值只是某一账号的结果，不能代表全部账号。
  const fmtRate = (r) => {
    if (!r || !r.priced) return "unknown";
    return r.free ? "Free" : `x${r.rate.toFixed(2)}`;
  };
  const rateCell = (m) => {
    if (!m) return "";
    let base;
    if (!m.priced) {
      base = `<span class="rate-unknown" title="${esc(UNKNOWN_TIP)}">unknown</span>`;
    } else if (m.free) {
      base = `<span class="rate-free" title="上游标注为免费（x0.00）">✦ Free</span>`;
    } else {
      base = `<span class="rate-paid">x${m.rate.toFixed(2)}</span>`;
    }
    const rates = m.rates || [];
    if (rates.length < 2) return base;
    const distinct = new Set(rates.map((r) => fmtRate(r))).size > 1;
    if (!distinct) return base;
    const detail = rates.map((r) => `${r.nickname || r.uid}: ${fmtRate(r)}`).join(" · ");
    return `${base}<div class="rate-acct-list" title="同一模型在各账号上的倍率不同">${esc(detail)}</div>`;
  };

  // 账号查询状态条：每个账号单独标注已同步 / 待刷新 / 失败及最近成功时间。
  const acctStrip = (ch) => {
    const list = ch.accounts || [];
    if (!list.length) return "";
    return `<div class="fees-accts">` + list.map((a) => {
      const st = a.pricing_status || {};
      const label = a.nickname || a.uid;
      const mark = st.last_error ? "失败" : (st.stale ? "待刷新" : "已同步");
      const cls = st.last_error ? "acct-bad" : (st.stale ? "acct-stale" : "acct-ok");
      const tip = [
        `账号：${label}`,
        `模型 ${a.models} 个，其中有倍率 ${a.priced} 个`,
        st.last_success_at ? `最近成功：${st.last_success_at}` : "尚未成功查询",
        st.last_error ? `最近错误：${st.last_error}` : "",
        st.source ? `数据来源：${st.source}` : "",
      ].filter(Boolean).join(String.fromCharCode(10));
      return `<span class="fees-acct ${cls}" title="${esc(tip)}">${esc(label)} · ${mark}</span>`;
    }).join("") + `</div>`;
  };

  // 促销标签：使用上游给的颜色（原本被拼在文案里没解析）
  const noteCell = (m) => {
    if (!m || !m.note) return "";
    const style = m.color ? ` style="color:${esc(m.color)}"` : "";
    return ` <span class="rate-note"${style}>${esc(m.note)}</span>`;
  };

  // 渠道多标签：每个渠道一个 tab，panel 内双列模型布局不变（issue：费率表太长）。
  // 记住上次选中的渠道，重渲染后自动恢复（后台刷新不打断用户浏览）。
  if (!renderFees.lastCh) renderFees.lastCh = channels[0].channel;
  // 选中的渠道若已不在列表里（渠道被移除），回退到第一个
  if (!channels.some((c) => c.channel === renderFees.lastCh)) {
    renderFees.lastCh = channels[0].channel;
  }
  const active = renderFees.lastCh;

  html += `<div class="fees-tabs">`;
  for (const ch of channels) {
    const n = (ch.models || []).length;
    const on = ch.channel === active ? " active" : "";
    html += `<button class="fees-tab${on}" data-feech="${esc(ch.channel)}"
      title="${esc(chLabel(ch.channel))}">${esc(chLabel(ch.channel))}<span class="fees-tab-n">${n}</span></button>`;
  }
  html += `</div>`;

  for (const ch of channels) {
    const chCls = chClass(ch.channel);
    const models = ch.models || [];
    const hidden = ch.channel !== active ? ' class="hidden"' : '';
    html += `<div class="fees-panel${hidden ? ' hidden' : ''}" data-feepanel="${esc(ch.channel)}">`;
    html += acctStrip(ch);
    html += `<table><thead><tr><th>模型</th><th>倍率</th><th>模型</th><th>倍率</th></tr></thead><tbody>`;
    for (let i = 0; i < models.length; i += 2) {
      const m1 = models[i];
      const m2 = models[i + 1];
      const id1 = m1 ? `<code title="${esc(modelTip(ch.channel, m1))}">${esc(m1.model)}</code>${ctxTag(m1)}${capIcons(m1)}${noteCell(m1)}` : "";
      const id2 = m2 ? `<code title="${esc(modelTip(ch.channel, m2))}">${esc(m2.model)}</code>${ctxTag(m2)}${capIcons(m2)}${noteCell(m2)}` : "";
      html += `<tr><td>${id1}</td><td>${rateCell(m1)}</td><td>${id2}</td><td>${rateCell(m2)}</td></tr>`;
    }
    html += `</tbody></table></div>`;
  }

  html += `<div class="note" style="margin-top:8px">${esc(fees.disclaimer || "")}</div>`;
  box.innerHTML = html;
}

// bindFeesTabs 费率渠道标签点击切换（事件委托，绑定一次）。
// 渲染只改 active 类与面板可见性，不重建 DOM，避免滚动位置跳动。
function bindFeesTabs() {
  const box = $("feesBox");
  box.addEventListener("click", (e) => {
    const btn = e.target.closest(".fees-tab");
    if (!btn) return;
    const ch = btn.dataset.feech;
    renderFees.lastCh = ch;
    box.querySelectorAll(".fees-tab").forEach((x) => x.classList.toggle("active", x === btn));
          box.querySelectorAll(".fees-panel").forEach(function (p) {
        if (p.dataset.feepanel === ch) { p.classList.remove("hidden"); }
        else { p.classList.add("hidden"); }
      });
  });
}

// fmtTokens 把 token 数格式化为 1M / 192k 形式。
function fmtTokens(n) {
  if (!n) return "-";
  if (n >= 1000000 && n % 1000000 === 0) return `${n / 1000000}M`;
  if (n >= 1000) return `${Math.round(n / 1000)}k`;
  return String(n);
}

// ---------- 账号操作 ----------
async function checkin(uid) {
  try {
    const r = await api("/api/account/checkin", { uid });
    // 未达成且可重试（活动尚未创建/上游瞬时故障）：说明会在签到窗口内自动重试，
    // 避免用户看到「无可用签到活动」误以为失败。
    if (!r.ok && r.retryable) toast(`暂未领到：${r.msg}（10:00–12:00 窗口内会自动重试）`);
    else toast(r.ok ? `签到成功：${r.msg}（剩余 ${r.remain}）` : `签到：${r.msg}`);
    delete detailCache[uid]; // 签到改变余额，旧明细缓存会与新顶层打架
    loadState();
  } catch (e) { toast(e.message); }
}

async function toggleCheckinPaused(uid, paused) {
  try {
    await api("/api/account/checkin_disabled", { uid, disabled: paused });
    toast(paused ? "已暂停该账号签到" : "已恢复该账号签到");
    loadState();
  } catch (e) { toast(e.message); }
}

// openRaccoonOnboarding 小浣熊新手任务弹层：查询任务状态 + 逐条领取。
// 任务只有两条（电脑端/手机端首登奖励），面板价值集中在「一键全领」上。
async function openRaccoonOnboarding(uid) {
  let st;
  try {
    st = await api("/api/raccoon/onboarding?uid=" + encodeURIComponent(uid));
  } catch (e) { toast(e.message); return; }
  const tasks = st.tasks || [];
  const undone = tasks.filter((t) => !t.done);
  if (!undone.length) {
    toast("小浣熊新手任务已全部领取（或无可显示的任务）");
    return;
  }
  const uidShort = uid.length > 18 ? uid.slice(0, 14) + "…" : uid;
  const lines = tasks.map((t) => `${t.done ? "✅" : "⬜"} ${t.title}（${t.points} 分）`).join("\n");
  if (!confirm(`账号 ${uidShort}\n${lines}\n\n领取未完成的 ${undone.length} 条？`)) return;
  let got = 0, failed = 0;
  for (const t of undone) {
    try {
      const r = await api("/api/raccoon/onboarding_claim", { uid, task_key: t.key });
      got += r.points || 0;
      toast(`「${t.title}」：${r.granted ? `领取成功 +${r.points} 分` : "上游早已发放过（已登记为已领取）"}`);
    } catch (e) {
      failed++;
      toast(`「${t.title}」领取失败：${e.message}`, 8000);
    }
  }
  if (got > 0) toast(`新手任务共入账 ${got} 分`);
  if (failed) toast(`${failed} 条领取失败，可稍后重试（幂等，不会重复加分）`, 8000);
  await loadState();
}

async function refreshOne(uid) {
  try {
    const r = await api("/api/account/refresh", { uid });
    toast(`刷新成功：剩余积分 ${r.remain}`);
    delete detailCache[uid]; // 顶层已更新，旧明细缓存须作废，否则「新顶层+旧弹层」
    loadState();
  } catch (e) { toast(e.message); }
}

function removeAcct(uid) {
  confirmDialog("确定删除该账号？删除后需重新登录。", async () => {
    try {
      await api("/api/account/remove", { uid });
      toast("账号已删除");
      loadState();
    } catch (e) { toast(e.message); }
  });
}

// ---------- 批量操作 ----------
async function checkinAll() {
  $("btnCheckinAll").disabled = true;
  try {
    const r = await api("/api/account/checkin_all", {});
    detailCache = {}; // 批量签到改变余额，全部明细缓存作废
    const ok = (r.results || []).filter((x) => x.ok).length;
    const pending = (r.results || []).filter((x) => !x.ok && x.retryable).length;
    const paused = (r.results || []).filter((x) => x.paused).length;
    const skip = (state.accounts || []).filter((a) => noExplicitCheckin(a.group)).length;
    const total = (r.results || []).length + skip;
    const parts = [skip ? `成功 ${ok} / ${total}（${skip} 个无签到活动跳过）` : `成功 ${ok} / 共 ${total}`];
    if (paused) parts.push(`${paused} 个已暂停签到`);
    if (pending) parts.push(`${pending} 个未领到将在窗口内自动重试`);
    toast(`批量签到完成：${parts.join("；")}`);
    loadState();
  } catch (e) { toast(e.message); } finally {
    $("btnCheckinAll").disabled = false;
  }
}

async function refreshAll() {
  $("btnRefreshAll").disabled = true;
  try {
    const r = await api("/api/account/refresh_all", {});
    detailCache = {}; // 顶层已全部更新，全部明细缓存作废
    // 无积分概念的渠道（历史数据里的 kilo/oczen/cline）后端不参与统计，无需前端再补偿数
    toast(r.busy ? "已有刷新任务进行中"
      : r.failed > 0 ? `积分刷新完成：成功 ${r.ok} / 失败 ${r.failed}${failedDetail(r)}`
      : `积分刷新完成：全部成功（${r.ok} 个）`);
    loadState();
  } catch (e) { toast(e.message); } finally {
    $("btnRefreshAll").disabled = false;
  }
}

// failedDetail 把失败账号拼成 toast 后缀：只报「失败 N」时用户无从知道
// 是哪几个号、为什么失败（典型：两个号的 refresh token 被上游吊销，
// 重试永远无效，必须重新登录）。取前 2 个 + 超出计数，避免 toast 过长。
function failedDetail(r) {
  const names = [];
  for (const [ch, ps] of Object.entries(r.platforms || {})) {
    for (const a of ps.accounts || []) {
      if (a.ok) continue;
      const who = (state.accounts || []).find((x) => x.uid === a.uid);
      const label = `${chLabel(ch)}·${who ? (who.nickname || shortUid(a.uid)) : shortUid(a.uid)}`;
      names.push({ label, msg: a.msg || "未知错误" });
    }
  }
  if (!names.length) return "";
  const head = names.slice(0, 2).map((n) => `${n.label}（${n.msg}）`).join("；");
  return `：${head}${names.length > 2 ? ` 等 ${names.length} 个` : ""}`;
}

// ---------- 登录 ----------
let pendingChannel = null;
// 待执行动作："login" = 打开浏览器登录，"import" = 从本机客户端导入。
// 小浣熊两种都支持，由弹窗里的两个按钮分别设定。
let pendingAction = "login";
// 无手动签到渠道的登录提示差异文案（国际版会自动领日活奖励）。
const NO_CHECKIN_LOGIN_HINT = {
  workbuddyai: "（无需手动签到，定时自动对话保活并领取日活奖励）",
  qwenwork: "（网页授权走设备流，确认设备后自动完成；也可「从桌面端导入」）",
  raccoon: "（支持「网页版登录」与「从客户端导入」两种方式；access_token 约 1 小时，本工具会自动续期，上游刷新时会轮换 refresh_token）",
  loomy: "（凭据来自本机已登录的 Loomy 客户端；上游无续期接口，约 14 天后需重新登录并再次导入）",
  monkeycode: "（凭据来自本机已登录的 MonkeyCode 客户端；上游无续期接口，客户端重新登录后需再次导入）",
  glm: "（登录后请按下方指引复制 refresh_token 粘贴回来）",
  officeace: "（凭据来自本机已登录的 OfficeAce 客户端；每日签到的临时凭据约 2 小时有效，本工具会自动续期）",
  minimax: "（设备码授权：点「浏览器登录」后在新页面确认授权，本工具会自动轮询直到完成；可重复添加多个账号）",
  lobsterai: "（本机回调授权：点「浏览器登录」后在有道页面完成登录，浏览器会跳回本机完成授权；支持多个账号）",
  zcode: "（设备授权：点「浏览器登录」后在智谱页面完成授权，本工具会轮询直到完成；⚠️ 本渠道的积分领取依赖网页验证码，本工具不自动领取）",
  gemini: "（本机回调授权：点「浏览器登录」后完成 Google 账号授权，浏览器会跳回本机；支持多个账号。⚠️ 额度以「配额窗口剩余百分比」呈现，不是积分数）",
  codearts: "（PKCE 授权：点「浏览器登录」后在华为云授权页完成授权，浏览器会跳回本机；支持多个账号。⚠️ 免费额度按 UTC+8 自然日重置）",
};
function promptLogin(channel) {
  pendingChannel = channel;
  const name = chLabel(channel);
  pendingAction = isImportLocal(channel) ? "import" : "login";
  // 「账号标识」输入行：只对**上游不提供稳定身份字段**的渠道显示（当前仅 CodeArts）。
  // 留空 = 覆盖该渠道已有账号；填写 = 作为独立账号并存（后端按 UID 复用/新建）。
  const labelRow = $("lcLabelRow");
  if (labelRow) {
    labelRow.classList.toggle("hidden", channel !== "codearts");
    if (channel === "codearts") $("lcAccountLabel").value = "";
  }
  // 次按钮默认隐藏，只在「两条路都通」的渠道（小浣熊）里显示。
  const altBtn = $("btnLoginAlt");
  altBtn.classList.add("hidden");
  altBtn.onclick = null;

  // 网页版登录渠道：主按钮走「拉起浏览器 + 自动捕获凭据」，次按钮回退到本机客户端导入。
  if (hasWebLogin(channel)) {
    pendingAction = "login";
    $("lcTitle").textContent = "添加 " + name + " 账号";
    if (channel === "loomy") {
      // Loomy 不拉浏览器、不捕获凭据：表单在**面板里**弹（跨机/手机网关下 127.0.0.1 引导页打不开）。
      // 它没有 refresh 端点，所以不存在「互踢 / 自动续期」那一段说明。
      $("lcMsg").innerHTML = `点击「登录${name}」会在<b>本面板里</b>打开一个短信登录弹层，`
        + `请在其中输入手机号、接收并填写短信验证码，登录完成后本工具会自动保存账号。`
        + `<div class="glm-warn" style="margin-top:10px">`
        + `<div class="glm-warn-title">⚠️ 关于登录有效期</div>`
        + `Loomy 的登录态<b>约 14 天</b>到期，且上游<b>没有刷新接口</b> —— `
        + `到期后需要重新点「登录${name}」再登一次，或改用「从客户端导入」重新读取已登录客户端的凭据。`
        + `</div>`
        + `也可以改用「从客户端导入」：直接读取本机已登录客户端的凭据。`;
      $("btnLoginConfirm").textContent = "登录" + name;
      altBtn.textContent = "从客户端导入";
      altBtn.classList.remove("hidden");
      altBtn.onclick = () => { pendingAction = "import"; confirmLogin(); };
      $("loginConfirmOverlay").classList.remove("hidden");
      return;
    }
    $("lcMsg").innerHTML = `点击「登录${name}」会打开一个<b>独立的浏览器窗口</b>（不影响你日常浏览器的登录态），`
      + `请在其中正常登录（扫码 / 手机号 / 微信均可），登录完成后本工具会自动捕获凭据并保存账号。`
      + `<div class="glm-warn" style="margin-top:10px">`
      + `<div class="glm-warn-title">⚠️ 关于登录态互踢</div>`
      + `本工具会用捕获到的凭据<b>自动续期</b>（上游刷新时会轮换 refresh_token）。`
      + `若你把这个账号的凭据<b>同时</b>用在本工具和浏览器 / 官方客户端上，两边会争抢同一个 refresh_token，`
      + `可能出现<b>其中一侧被挤下线</b>的情况（上游可能对同一账号限制单会话）。`
      + `想两边同时用，请在本工具里点「登录${name}」<b>单独登录一次</b>（本流程新建独立会话），`
      + `而不是从浏览器复制凭据粘进来。`
      + `</div>`
      + `也可以改用「从客户端导入」：直接读取本机已登录客户端的凭据。`;
    $("btnLoginConfirm").textContent = "登录" + name;
    altBtn.textContent = "从客户端导入";
    altBtn.classList.remove("hidden");
    altBtn.onclick = () => { pendingAction = "import"; confirmLogin(); };
    $("loginConfirmOverlay").classList.remove("hidden");
    return;
  }

  // OfficeAce（华为云果办）：主按钮走自助 OAuth（打开华为云授权页，跨平台），
  // 次按钮回退到「从本机 OfficeAce 客户端导入」（仅 Windows 可解密 DPAPI 档案）。
  if (channel === "officeace") {
    pendingAction = "login";
    $("lcTitle").textContent = "添加 OfficeAce 账号";
    $("lcMsg").innerHTML = `点击「登录 OfficeAce」会打开<b>华为云授权页</b>，登录后本工具自动捕获凭据并添加账号`
      + `（无需安装 OfficeAce 桌面端）。`
      + `也可以点「从客户端导入」直接读取本机已登录的 OfficeAce 桌面端凭据。`;
    $("btnLoginConfirm").textContent = "登录 OfficeAce";
    const oaAlt = $("btnLoginAlt");
    oaAlt.textContent = "从客户端导入";
    oaAlt.classList.remove("hidden");
    oaAlt.onclick = () => { pendingAction = "import"; confirmLogin(); };
    $("loginConfirmOverlay").classList.remove("hidden");
    return;
  }

  // 千问办公：授权走「设备流」——浏览器打开 /device/selectAccounts，网关自己发起 OAuth，
  // 登录完成后由网关回调页把设备流标记为已批准，后端轮询 deviceToken/poll 拿凭据
  // （与桌面端同一条流程）。不依赖本机回调端口，所以远程/局域网面板也能自动完成。
  if (channel === "qwenwork") {
    pendingAction = "login";
    $("lcTitle").textContent = "添加 千问办公 账号";
    $("lcMsg").innerHTML = `点击「登录千问办公」会打开授权页：登录完成后浏览器会跳到官方回调页`
      + `（页面提示成功即可关掉），本工具会自动完成添加，<b>无需复制任何东西</b>。`
      + `<div class="glm-warn" style="margin-top:10px">`
      + `<div class="glm-warn-title">也可以直接读桌面端</div>`
      + `若浏览器授权走不通，点「从桌面端导入」直接读取本机已登录的千问办公桌面端凭据（仅 Windows）。`
      + `</div>`;
    $("btnLoginConfirm").textContent = "登录千问办公";
    const qwAlt = $("btnLoginAlt");
    qwAlt.textContent = "从桌面端导入";
    qwAlt.classList.remove("hidden");
    qwAlt.onclick = () => { pendingAction = "import"; confirmLogin(); };
    $("loginConfirmOverlay").classList.remove("hidden");
    return;
  }

  // CodeArts（华为云）：授权页必须避开日常浏览器里的华为云登录态（否则永远被授权成已登录的
  // 那个账号），后端用**无痕窗口**打开；同时要用户填「账号标识」区分多个华为账号。
  if (channel === "codearts") {
    $("lcTitle").textContent = "添加 CodeArts 账号";
    $("lcMsg").innerHTML = `点击「登录 CodeArts」会打开一个<b>无痕浏览器窗口</b> —— `
      + `无痕会话不带日常浏览器的华为云登录态（否则你只会被授权成<b>已登录的那个</b>账号）。`
      + `请在其中登录<b>你想要添加的那个</b>华为账号。`
      + `<div class="glm-warn" style="margin-top:10px">`
      + `<div class="glm-warn-title">为什么要填「账号标识」</div>`
      + `华为云不回传账号身份信息，本工具无法自动分辨「同一账号重新登录」与「另一个账号」。`
      + `所以：<b>留空</b> = 覆盖已有的 CodeArts 账号；<b>填写</b>（例如“工作号”）= 作为独立账号并存。`
      + `以后重登同一个账号时填<b>同一个标识</b>，就会覆盖它而不是再新增一个。`
      + `</div>`;
    $("btnLoginConfirm").textContent = "登录 CodeArts";
    $("loginConfirmOverlay").classList.remove("hidden");
    return;
  }

  // 纯导入型渠道：文案与动作都不同（读本机客户端凭据，而不是打开浏览器登录）。
  if (isImportLocal(channel)) {
    $("lcTitle").textContent = "导入 " + name + " 账号";
    $("lcMsg").textContent = `将读取本机已登录的${name}客户端凭据并保存到 wild-view（不会修改客户端本身）。`
      + `若提示未找到凭据，请先打开并登录${name}客户端后重试。${NO_CHECKIN_LOGIN_HINT[channel] || ""}`;
    $("btnLoginConfirm").textContent = "导入";
    $("loginConfirmOverlay").classList.remove("hidden");
    return;
  }
  $("lcTitle").textContent = "添加 " + name + " 账号";
  $("lcMsg").textContent = noExplicitCheckin(channel)
    ? `点击「登录${name}」将打开浏览器窗口，请按照指示正常登录${name}账号，登录成功后关闭浏览器窗口即可。${NO_CHECKIN_LOGIN_HINT[channel] || ""}`
    : `点击「登录${name}」将打开浏览器窗口，请按照指示正常登录${name}账号，登录成功后关闭浏览器窗口即可。`;
  $("btnLoginConfirm").textContent = "登录" + name;
  $("loginConfirmOverlay").classList.remove("hidden");
}
function confirmLogin() {
  $("loginConfirmOverlay").classList.add("hidden");
  if (!pendingChannel) return;
  // 按 pendingAction 分发：小浣熊两种动作都支持，不能只看渠道是否属于导入型。
  if (pendingAction === "import") importLocal(pendingChannel);
  // OfficeAce 自助登录走专用端点（华为云 OAuth），与其它渠道的 /api/login/start 不同。
  else if (pendingChannel === "officeace") startOfficeAceWebLogin();
  else startLogin(pendingChannel, loginLabelValue());
}

// submitLoginCallback 提交手动回调地址（manual_callback 渠道）。
// 只把 URL 交给后端解析 code，凭据仍由后端兑换，前端不接触 token。
async function submitLoginCallback() {
  const raw = $("lcCallbackUrl").value.trim();
  if (!raw) { $("lcCallbackErr").textContent = "请先粘贴登录后浏览器地址栏里的完整地址"; return; }
  try {
    await api("/api/login/callback", { url: raw });
    $("lcCallbackErr").textContent = "";
    $("lcCallbackUrl").value = "";
    $("loginMsg").textContent = "已收到授权码，正在兑换凭据…";
  } catch (e) {
    $("lcCallbackErr").textContent = e.message || "提交失败";
  }
}

// importLocal 从本机已登录的官方客户端导入凭据（小浣熊 / Loomy / MonkeyCode）。
// note 只在有降级时非空（如某个凭据文件没读到）—— 必须显示出来，
// 否则用户只看到"已导入成功"，等积分不显示时才发现。
async function importLocal(channel) {
  try {
    const r = await api("/api/account/import_local", { channel });
    const head = `已导入 ${chLabel(channel)} 账号 ${r.uid || ""}`;
    if (r.note) toast(`${head}。${r.note}`, 8000);
    else toast(head);
    await loadState();
  } catch (e) {
    toast(e.message);
  }
}

// ---- OfficeAce 自助登录（华为云 OAuth 授权码 + PKCE）----
let oaPoll = null;
async function startOfficeAceWebLogin() {
  try {
    const r = await api("/api/login/officeace_auto", {});
    const url = r.auth_url;
    if (!url) { toast("无法获取登录链接"); return; }
    $("loginTitle").textContent = "添加 OfficeAce 账号";
    $("loginMsg").textContent = "已在浏览器打开华为云授权页，请在其中登录并授权；完成后本工具会自动捕获凭据。"
      + "若浏览器未自动打开，可点「复制链接」手动打开。";
    // manual_callback：授权回调落在官方域名（本机收不到），需要用户把地址栏 URL 粘回来。
    const needPaste = !!r.manual_callback;
    $("lcCallbackRow").classList.toggle("hidden", !needPaste);
    $("lcCallbackErr").textContent = "";
    if (needPaste) {
      $("loginMsg").textContent = `已在浏览器打开${chLabel(channel)}授权页，请完成登录。`
        + `登录后浏览器会跳到官方回调页（页面可能显示错误或空白，属正常），`
        + `把地址栏里的完整地址复制到下方并提交。`;
    }
    $("loginOverlay").classList.remove("hidden");
    $("btnCopyUrl").dataset.url = url;
    if (r.warning) toast(r.warning, 6000);
    startOfficeAcePoll();
  } catch (e) {
    toast(e.message);
  }
}

function startOfficeAcePoll() {
  stopOfficeAcePoll();
  oaPoll = setInterval(async () => {
    try {
      const st = await api("/api/login/officeace_auto_status");
      if (st.status === "done") {
        stopOfficeAcePoll();
        $("loginOverlay").classList.add("hidden");
        toast(`OfficeAce 账号已添加${st.nickname ? "：" + st.nickname : ""}`);
        await loadState();
        refreshFees();
      } else if (st.status === "failed" || st.status === "expired") {
        stopOfficeAcePoll();
        toast(st.error || "OfficeAce 登录失败", 8000);
      } else if (st.status === "canceled" || st.status === "idle") {
        stopOfficeAcePoll();
      }
    } catch (e) { /* 忽略瞬时错误 */ }
  }, 2000);
}

function stopOfficeAcePoll() {
  if (oaPoll) { clearInterval(oaPoll); oaPoll = null; }
}

function cancelOfficeAceLogin() {
  stopOfficeAcePoll();
  api("/api/login/officeace_auto_cancel", {}).catch(() => {});
}

// loginLabelValue 读取登录弹窗里的「账号标识」：只对需要它的渠道（CodeArts）有意义，
// 其余渠道那一行是隐藏的，恒返回空串。
function loginLabelValue() {
  const row = $("lcLabelRow");
  if (!row || row.classList.contains("hidden")) return "";
  const inp = $("lcAccountLabel");
  return inp ? inp.value.trim() : "";
}

// 登录弹层里的兜底链接：授权页没能自动打开时（后端 OpenURL 失败 / 前端被拦截），
// 用户仍能在一次真实点击里打开它。绝不让用户对着一个空弹层干等 5 分钟超时。
function showOpenLink(url) {
  const a = $("lcOpenLink");
  if (!a) return;
  a.href = url;
  a.classList.remove("hidden");
}
function resetLoginPaste() {
  const row = $("lcCallbackRow");
  if (row) row.classList.add("hidden");
  const inp = $("lcCallbackUrl");
  if (inp) inp.value = "";
  const err = $("lcCallbackErr");
  if (err) err.textContent = "";
}

function hideOpenLink() {
  const a = $("lcOpenLink");
  if (a) a.classList.add("hidden");
}

async function startLogin(channel, accountLabel) {
  try {
    const r = await api("/api/login/start", { channel, account_label: accountLabel || "" });
    const url = r.auth_url;
    // Loomy：表单由面板承载，auth_url 恒为空 ⇒ 必须在「无链接」判定之前分流。
    // 必须同时起轮询：账号是后端在 pollLogin 里落盘并刷新的，前端不起轮询就永远停在
    // 「正在保存账号…」。
    if (channel === "loomy") { openLoomyDialog(); startLoginPoll(); return; }
    if (!url) { toast("无法获取登录链接"); return; }
    $("loginTitle").textContent = `添加 ${chLabel(channel)} 账号`;
    hideOpenLink();
    // open_mode 由后端下发（授权页由谁打开）：空串 = 本渠道就该由前端开；
    // 开了但被浏览器拦成 null 时，退化成下面的可点链接，绝不静默。
    const mode = r.open_mode || "";
    if (mode === "incognito") {
      $("loginMsg").textContent = `已为你打开一个独立的无痕浏览器窗口，请在其中完成${chLabel(channel)}登录；`
        + `登录完成后无需任何操作，本工具会自动捕获凭据并添加账号。`;
    } else if (mode === "self") {
      $("loginMsg").textContent = `已为你打开一个独立的浏览器窗口，请在其中完成${chLabel(channel)}登录；`
        + `登录完成后无需任何操作，本工具会自动捕获凭据并添加账号。`;
    } else if (mode === "system") {
      $("loginMsg").textContent = `已在你的默认浏览器里打开${chLabel(channel)}授权页，请在其中完成登录；`
        + `本工具会自动捕获凭据并添加账号。没看到新标签页就点下面的链接。`;
      showOpenLink(url);
    } else {
      $("loginMsg").textContent = "请在浏览器新窗口中完成登录…";
      const w = window.open(url, "_blank", "noopener,noreferrer");
      if (!w) {
        $("loginMsg").textContent = `浏览器拦截了新窗口，请点「打开登录页」完成${chLabel(channel)}登录。`;
        showOpenLink(url);
      }
    }
    $("loginOverlay").classList.remove("hidden");
    $("btnCopyUrl").dataset.url = url;
    // 只给链接、不跑流程的渠道（GLM：凭据靠用户从 Cookie 取出后粘贴）：
    // 后端在响应里下发 needs_poll=false，此时**不得**启轮询 —— 轮询读到 login_busy=false
    // 会立刻提示「登录完成，正在同步账号…」，而实际什么都没发生（H9 假成功）。
    if (r.needs_poll === false) {
      $("loginMsg").textContent = `请在上面的链接里登录后，从浏览器 Cookie 取出凭据并粘贴到下方完成添加（${chLabel(channel)} 无编程式登录）。`;
      return;
    }
    startLoginPoll();
  } catch (e) {
    const msg = e.message || "登录发起失败";
    toast(msg);
    // 「已有登录流程进行中」时把弹层打开，让「取消」可达：
    // 否则用户只能干等到 5 分钟超时，界面上没有任何出路（2026-10-30 千问办公实测）。
    // 这里**不起轮询** —— 本渠道并没有在跑流程，轮询会误报登录完成。
    if (msg.includes("登录流程已在进行中")) {
      $("loginTitle").textContent = "登录进行中";
      $("loginMsg").textContent = msg + "　完成当前登录，或点「取消」后再发起新的登录。";
      hideOpenLink();
      $("btnCopyUrl").dataset.url = "";
      $("loginOverlay").classList.remove("hidden");
    }
  }
}

async function cancelLogin() {
  try {
    // 仅在 OfficeAce 自助流程进行中才调它的取消端点（否则对其它渠道是无谓的 400 噪音）。
    if (oaPoll) { cancelOfficeAceLogin(); }
    await api("/api/login/cancel", {});
    stopLoginPoll();
    resetLoginPaste();
    $("loginOverlay").classList.add("hidden");
    toast("登录已取消");
  } catch (e) { toast(e.message); }
}

function copyUrl() {
  const url = $("btnCopyUrl").dataset.url;
  if (!url) { toast("暂无链接"); return; }
  navigator.clipboard.writeText(url).then(() => toast("链接已复制")).catch(() => toast("复制失败，请手动复制"));
}

// 登录轮询
let loginPoll = null;
function startLoginPoll() {
  stopLoginPoll();
  loginPoll = setInterval(async () => {
    try {
      const st = await api("/api/state");
      if (!st.login_busy) {
        stopLoginPoll();
        resetLoginPaste();
        $("loginOverlay").classList.add("hidden");
        // Loomy 的短信弹层同样要收尾（它不依赖 loginOverlay）。
        const ls = $("loomyOverlay");
        if (ls) ls.classList.add("hidden");
        toast("登录完成，正在同步账号…");
        await loadState();
        refreshFees();
      }
    } catch (e) { /* 忽略 */ }
  }, 3000);
}
function stopLoginPoll() {
  if (loginPoll) { clearInterval(loginPoll); loginPoll = null; }
}

// ---------- Loomy 短信登录弹层 ----------
// 表单在面板里，而不是网关机上的 127.0.0.1 引导页：面板本来就可达（局域网/远程/手机网关都行），
// 而 127.0.0.1 在用户那台电脑上指向用户自己。msgid 全程只在服务端，前端不持有也不回传。
let loomySendTimer = null;

function openLoomyDialog() {
  $("loomyPhone").value = "";
  $("loomyCode").value = "";
  $("loomyMsg").textContent = "";
  $("btnLoomySend").disabled = false;
  $("btnLoomySend").textContent = "获取验证码";
  $("btnLoomySubmit").disabled = false;
  $("loomyOverlay").classList.remove("hidden");
  $("loomyPhone").focus();
}

function loomyDigits(el) { return (el.value || "").replace(/\D/g, ""); }

function loomySendCode() {
  const phone = loomyDigits($("loomyPhone"));
  if (phone.length !== 11) { $("loomyMsg").textContent = "请输入 11 位手机号"; return; }
  $("btnLoomySend").disabled = true;
  // 发码在途时锁住「登录」：否则用户抢在回包前提交，服务端还没有 msgid，
  // 会被误报成「没有下发记录」。
  $("btnLoomySubmit").disabled = true;
  $("loomyMsg").textContent = "正在发送验证码…";
  api("/api/login/loomy/send_code", { phone })
    .then((res) => {
      $("loomyMsg").textContent = res.message || "验证码已发送";
      $("loomyCode").focus();
      let left = 60;
      clearInterval(loomySendTimer);
      loomySendTimer = setInterval(() => {
        left -= 1;
        if (left <= 0) {
          clearInterval(loomySendTimer); loomySendTimer = null;
          $("btnLoomySend").disabled = false;
          $("btnLoomySend").textContent = "获取验证码";
          return;
        }
        $("btnLoomySend").textContent = `${left}s 后重发`;
      }, 1000);
    })
    .catch((e) => { $("loomyMsg").textContent = e.message || "验证码发送失败"; })
    .finally(() => { $("btnLoomySubmit").disabled = false; });
}

function loomySubmit() {
  const phone = loomyDigits($("loomyPhone"));
  const code = loomyDigits($("loomyCode"));
  if (phone.length !== 11) { $("loomyMsg").textContent = "请输入 11 位手机号"; return; }
  if (!code) { $("loomyMsg").textContent = "请输入短信验证码"; return; }
  $("btnLoomySubmit").disabled = true;
  $("loomyMsg").textContent = "正在登录…";
  api("/api/login/loomy/submit", { phone, code })
    .then((res) => {
      if (res.ok) {
        $("loomyMsg").textContent = res.message || "登录成功，正在保存账号…";
        return;
      }
      $("loomyMsg").textContent = res.message || "登录失败，请重试";
    })
    .catch((e) => { $("loomyMsg").textContent = e.message || "登录失败，请重试"; })
    .finally(() => { $("btnLoomySubmit").disabled = false; });
}

function bindLoomyDialog() {
  $("btnLoomySend").onclick = loomySendCode;
  $("btnLoomySubmit").onclick = loomySubmit;
  $("btnLoomyCancel").onclick = () => {
    $("loomyOverlay").classList.add("hidden");
    // 取消要通知后端收尾（否则会话与 4 分钟计时器白留着，卡片会一直显示「登录中」）。
    api("/api/login/cancel", {}).catch(() => {});
    stopLoginPoll();
  };
}

// ---------- ModelScope 添加（粘贴 ms- Access Token） ----------
// submitClineKey 提交粘贴的 Cline API Key：后端验证（/api-keys，零 token）→ 落盘 → 重载池。
async function submitClineKey() {
  const key = ($("clineKeyInput").value || "").trim();
  if (!key) {
    $("clineErr").textContent = "请先粘贴 API Key";
    return;
  }
  $("clineErr").textContent = "";
  $("clineWarn").textContent = "";
  try {
    const r = await api("/api/login/cline_key", { key });
    $("clineOverlay").classList.add("hidden");
    $("clineKeyInput").value = "";
    if (r && r.warn) alert(r.warn);
    await refreshAll();
  } catch (e) {
    $("clineErr").textContent = String(e && e.message ? e.message : e);
  }
}

// ---------- WPS Comate：粘贴 wps_sid ----------

function openComateDialog() {
  $("comateErr").textContent = "";
  $("comateSidInput").value = "";
  $("comateOverlay").classList.remove("hidden");
  setTimeout(() => $("comateSidInput").focus(), 30);
}

async function submitComateSID() {
  const sid = ($("comateSidInput").value || "").trim();
  if (!sid) {
    $("comateErr").textContent = "请先粘贴 wps_sid";
    return;
  }
  $("comateErr").textContent = "";
  try {
    const r = await api("/api/login/comate_sid", { sid });
    $("comateOverlay").classList.add("hidden");
    $("comateSidInput").value = "";
    if (r && r.warn) alert(r.warn);
    await refreshAll();
  } catch (e) {
    $("comateErr").textContent = String(e && e.message ? e.message : e);
  }
}

// ---------- 自定义模型渠道 ----------

// 表单里「模型行」的解析：支持 `id` 与 `id,上下文,最大输出`（上下文/输出支持 1M/64k）。
function parseCustomModelLines(raw) {
  const out = [];
  for (const line of String(raw || "").split("\n")) {
    const parts = line.split(",").map((s) => s.trim());
    if (!parts[0]) continue;
    const m = { id: parts[0] };
    if (parts[1]) m.context_window = parseTokens(parts[1], 0);
    if (parts[2]) m.max_tokens = parseTokens(parts[2], 0);
    out.push(m);
  }
  return out;
}

function customModelLines(models) {
  return (models || []).map((m) => {
    const parts = [m.id];
    if (m.context_window) parts.push(String(m.context_window));
    if (m.max_tokens) parts.push(String(m.max_tokens));
    return parts.join(",");
  }).join("\n");
}

function customChannels() {
  return ((state && state.custom_channels) || []).slice();
}

function renderCustomList() {
  const box = $("customList");
  const chs = customChannels();
  if (!chs.length) {
    box.innerHTML = "还没有自定义渠道。填写下面的表单即可添加。";
    return;
  }
  box.innerHTML = chs.map((c, i) =>
    `<div class="hint" style="margin-bottom:6px">` +
    `<b>${esc(c.name)}</b> · ${esc(c.base_url)} · ${(c.models || []).length} 个模型 ` +
    `<button class="btn small" data-custom-edit="${i}">编辑</button> ` +
    `<button class="btn small" data-custom-del="${i}">删除</button></div>`
  ).join("");
  box.querySelectorAll("[data-custom-edit]").forEach((b) => {
    b.onclick = () => fillCustomForm(Number(b.dataset.customEdit));
  });
  box.querySelectorAll("[data-custom-del]").forEach((b) => {
    b.onclick = () => deleteCustomChannel(Number(b.dataset.customDel));
  });
}

function fillCustomForm(i) {
  const c = customChannels()[i];
  if (!c) return;
  $("customFormTitle").textContent = "编辑渠道：" + c.name;
  $("customName").value = c.name || "";
  $("customBase").value = c.base_url || "";
  $("customKey").value = c.api_key || "";
  $("customModels").value = customModelLines(c.models);
  $("customErr").textContent = "";
}

function resetCustomForm() {
  $("customFormTitle").textContent = "新增渠道";
  $("customName").value = "";
  $("customBase").value = "";
  $("customKey").value = "";
  $("customModels").value = "";
  $("customErr").textContent = "";
}

async function saveCustomChannel() {
  const name = ($("customName").value || "").trim().toLowerCase();
  const base = ($("customBase").value || "").trim();
  const key = ($("customKey").value || "").trim();
  const models = parseCustomModelLines($("customModels").value);
  $("customErr").textContent = "";
  if (!name) { $("customErr").textContent = "请填写渠道标识"; return; }
  if (!base) { $("customErr").textContent = "请填写接入点 base_url"; return; }
  const chs = customChannels();
  const idx = chs.findIndex((c) => c.name === name);
  const next = { name, base_url: base, api_key: key, models };
  if (idx >= 0) chs[idx] = next; else chs.push(next);
  try {
    const r = await api("/api/custom_channels", { channels: chs });
    if (state) state.custom_channels = (r && r.channels) || [];
    renderCustomList();
    resetCustomForm();
    toast("自定义渠道已保存");
    await loadState();
    refreshFees();
  } catch (e) {
    $("customErr").textContent = e.message || "保存失败";
  }
}

async function deleteCustomChannel(i) {
  const chs = customChannels();
  const c = chs[i];
  if (!c) return;
  if (!confirm("删除自定义渠道 " + c.name + "？其模型与账号卡片会一并移除。")) return;
  chs.splice(i, 1);
  try {
    const r = await api("/api/custom_channels", { channels: chs });
    if (state) state.custom_channels = (r && r.channels) || [];
    renderCustomList();
    toast("已删除 " + c.name);
    await loadState();
    refreshFees();
  } catch (e) {
    $("customErr").textContent = e.message || "删除失败";
  }
}

// probeCustomModels 只探一次上游 /models（用户主动点「导入模型」时）。
async function probeCustomModels() {
  const base = ($("customBase").value || "").trim();
  const name = ($("customName").value || "").trim().toLowerCase();
  const key = ($("customKey").value || "").trim();
  $("customErr").textContent = "";
  if (!base) { $("customErr").textContent = "请先填写接入点 base_url"; return; }
  const btn = $("btnCustomProbe");
  btn.disabled = true;
  $("customErr").textContent = "探测中…";
  try {
    const r = await api("/api/custom_models", { base_url: base, api_key: key, name });
    const ids = (r && r.models) || [];
    const known = new Set(parseCustomModelLines($("customModels").value).map((m) => m.id));
    const merged = parseCustomModelLines($("customModels").value);
    for (const id of ids) if (!known.has(id)) merged.push({ id });
    $("customModels").value = customModelLines(merged);
    $("customErr").textContent = "";
    toast("已导入 " + ids.length + " 个模型");
  } catch (e) {
    $("customErr").textContent = e.message || "探测失败";
  } finally {
    btn.disabled = false;
  }
}

// ---------- ChatGPT Web：粘贴两段网页凭据 ----------

// submitChatGPTAuth 提交两段凭据：后端先打一次零配额 /backend-api/me 校验，通过才落盘。
async function submitChatGPTAuth() {
  const cookie = ($("cgptCookieInput").value || "").trim();
  const authorization = ($("cgptAuthInput").value || "").trim();
  // 本地先点名缺哪一段（不打上游）：后端的同类报错也这么写，但少一次往返。
  if (!cookie) { $("cgptErr").textContent = "请粘贴 Cookie 头（整段）"; return; }
  if (!authorization) { $("cgptErr").textContent = "请粘贴 Authorization 头（Bearer eyJ…）"; return; }
  const btn = $("btnCgptSubmit");
  btn.disabled = true;
  $("cgptErr").textContent = "验证中…";
  try {
    const r = await api("/api/login/chatgpt_auth", { cookie, authorization });
    // 成功：先清空输入框再关弹层（凭据不得留在 DOM 里）
    $("cgptCookieInput").value = "";
    $("cgptAuthInput").value = "";
    $("chatgptOverlay").classList.add("hidden");
    if (r && r.warn) toast(r.warn, 8000);
    toast("ChatGPT Web 账号已添加");
    await loadState();
    refreshFees();
  } catch (e) {
    // 失败：错误留在弹层里（不关、不清），用户只需改其中一段
    $("cgptErr").textContent = e.message || "验证失败";
  } finally {
    btn.disabled = false;
  }
}

// ---------- DeepAI Code：粘贴 API Key ----------

async function submitDeepAIKey() {
  const key = ($("deepaiKeyInput").value || "").trim();
  if (!key) { $("deepaiErr").textContent = "请粘贴桌面端 API Key"; return; }
  const btn = $("btnDeepAIKeySubmit");
  btn.disabled = true;
  $("deepaiErr").textContent = "验证中…";
  try {
    const r = await api("/api/login/deepai_key", { api_key: key });
    $("deepaiKeyInput").value = "";
    $("deepaiOverlay").classList.add("hidden");
    if (r && r.warn) toast(r.warn, 8000);
    toast("DeepAI Code 账号已添加");
    await loadState();
    refreshFees();
  } catch (e) {
    // 失败：错误留在弹层里（不关、不清），用户只需换一枚 Key。
    $("deepaiErr").textContent = e.message || "验证失败";
  } finally {
    btn.disabled = false;
  }
}

// ---------- TeleAgent：粘贴 X-Token ----------

// submitTeleAgentToken 提交官方桌面端的 X-Token：后端先解 JWT 取身份、再调一次只读用户中心探针。
async function submitTeleAgentToken() {
  const token = ($("teleAgentTokenInput").value || "").trim();
  if (!token) { $("teleAgentErr").textContent = "请粘贴 X-Token"; return; }
  if (token.split(".").length !== 3) {
    $("teleAgentErr").textContent = "X-Token 应为三段式 JWT（形如 xxx.yyy.zzz）";
    return;
  }
  const btn = $("btnTeleAgentSubmit");
  btn.disabled = true;
  $("teleAgentErr").textContent = "验证中…";
  try {
    await api("/api/login/teleagent_token", { token });
    $("teleAgentOverlay").classList.add("hidden");
    $("teleAgentTokenInput").value = "";
    toast("TeleAgent 账号已添加");
    await loadState();
    refreshFees();
  } catch (e) {
    $("teleAgentErr").textContent = e.message || "验证失败";
  } finally {
    btn.disabled = false;
  }
}

// ---------- WPS 灵犀：粘贴 wps_sid ----------

function openLingxiDialog() {
  $("lingxiErr").textContent = "";
  $("lingxiSidInput").value = "";
  $("lingxiOverlay").classList.remove("hidden");
  setTimeout(() => $("lingxiSidInput").focus(), 30);
}

// submitLingxiSID 提交用户粘贴的 wps_sid：后端只做「GET plans 验证 + 落盘」，零智点消耗。
async function submitLingxiSID() {
  const sid = ($("lingxiSidInput").value || "").trim();
  if (!sid) { $("lingxiErr").textContent = "请粘贴 wps_sid Cookie"; return; }
  const btn = $("btnLingxiSubmit");
  btn.disabled = true;
  $("lingxiErr").textContent = "验证中…";
  try {
    const r = await api("/api/login/lingxi_sid", { sid });
    $("lingxiOverlay").classList.add("hidden");
    $("lingxiSidInput").value = "";
    if (r && r.warning) toast(r.warning);
    if (r && r.warn) toast(r.warn);
    toast("WPS 灵犀账号已添加");
    await loadState();
    refreshFees();
  } catch (e) {
    $("lingxiErr").textContent = e.message || "验证失败";
  } finally {
    btn.disabled = false;
  }
}

// ---------- 豆包：扫码登录 ----------

function openDoubaoDialog() {
  $("doubaoErr").textContent = "";
  $("doubaoCookieErr").textContent = "";
  $("doubaoCookieInput").value = "";
  $("doubaoManual").classList.add("hidden");
  $("btnDoubaoManualToggle").textContent = "展开手工方式";
  $("doubaoQrImg").classList.add("hidden");
  $("doubaoQrEmpty").classList.remove("hidden");
  $("doubaoQrStatus").textContent = "正在申请二维码…";
  $("doubaoOverlay").classList.remove("hidden");
  startDoubaoQr();
}

function closeDoubaoDialog() {
  stopDoubaoPoll();
  $("doubaoOverlay").classList.add("hidden");
  // 没有进行中的会话时后端会回 400，属正常情况，静默即可。
  api("/api/login/doubao_qr_cancel", {}).catch(() => {});
}

// startDoubaoQr 申请（或重新申请）一张二维码并开始轮询扫码状态。
function startDoubaoQr() {
  stopDoubaoPoll();
  $("doubaoErr").textContent = "";
  $("doubaoQrStatus").textContent = "正在申请二维码…";
  $("doubaoQrImg").classList.add("hidden");
  $("doubaoQrEmpty").classList.remove("hidden");
  api("/api/login/doubao_qr", {})
    .then((st) => { renderDoubaoQr(st); startDoubaoPoll(); })
    .catch((e) => {
      $("doubaoQrStatus").textContent = "";
      $("doubaoQrEmpty").textContent = "二维码申请失败";
      $("doubaoErr").textContent = (e.message || "申请二维码失败") + "（可用下方手工粘贴 Cookie）";
      $("doubaoManual").classList.remove("hidden");
    });
}

// renderDoubaoQr 把后端状态画到弹层上（二维码图片、扫码进度）。
function renderDoubaoQr(st) {
  if (!st) return;
  if (st.qr) {
    const img = $("doubaoQrImg");
    // 上游每次换新二维码都是一个新地址，直接按值比较判断是否要重载。
    if (img.getAttribute("src") !== st.qr) img.setAttribute("src", st.qr);
    img.classList.remove("hidden");
    $("doubaoQrEmpty").classList.add("hidden");
  }
  if (st.state === "scanned") {
    $("doubaoQrStatus").textContent = st.hint || "已扫码，请在手机上确认登录";
  } else if (st.state === "pending") {
    $("doubaoQrStatus").textContent = "用手机豆包 App「扫一扫」扫描二维码";
  }
}

let doubaoPoll = null;

function startDoubaoPoll() {
  stopDoubaoPoll();
  doubaoPoll = setInterval(async () => {
    try {
      const st = await api("/api/login/doubao_qr_status");
      renderDoubaoQr(st);
      if (st.state === "success") {
        stopDoubaoPoll();
        $("doubaoQrStatus").textContent = `✅ 已添加账号：${st.uid}`;
        toast("豆包账号已添加");
        await loadState();
        refreshFees();
        setTimeout(() => closeDoubaoDialog(), 1200);
      } else if (st.state === "failed") {
        stopDoubaoPoll();
        $("doubaoQrStatus").textContent = "";
        $("doubaoErr").textContent = (st.error || "登录失败") + "（可用下方手工粘贴 Cookie）";
        $("doubaoManual").classList.remove("hidden");
      } else if (st.state === "cancelled" || st.state === "idle") {
        stopDoubaoPoll();
      }
    } catch (e) { /* 忽略瞬时错误 */ }
  }, 1500);
}

function stopDoubaoPoll() {
  if (doubaoPoll) { clearInterval(doubaoPoll); doubaoPoll = null; }
}

// submitDoubaoCookie 手工粘贴 Cookie：与扫码共用后端的同一条校验/落盘通道。
async function submitDoubaoCookie() {
  const raw = $("doubaoCookieInput").value || "";
  $("doubaoCookieErr").textContent = "";
  try {
    const r = await api("/api/login/doubao_cookie", { cookie: raw });
    if (r && r.warning) toast(r.warning);
    toast("豆包账号已添加");
    await loadState();
    refreshFees();
    closeDoubaoDialog();
  } catch (e) {
    $("doubaoCookieErr").textContent = e.message || "验证失败";
  }
}

function openModelScopeImport(international) {
  $("msErr").textContent = "";
  $("msTokenInput").value = "";
  $("msRegion").value = international ? "ai" : "cn";
  $("msOverlay").classList.remove("hidden");
  $("msTokenInput").focus();
}

async function submitModelScopeToken() {
  const token = ($("msTokenInput").value || "").trim();
  const region = $("msRegion").value;
  if (!token) { $("msErr").textContent = "请粘贴 ms- 开头的 Access Token"; return; }
  const btn = $("btnMSSubmit");
  btn.disabled = true;
  $("msErr").textContent = "验证中…";
  try {
    await api("/api/login/modelscope_token", { token, region });
    $("msOverlay").classList.add("hidden");
    toast("ModelScope 账号已添加");
    await loadState();
    refreshFees();
  } catch (e) {
    $("msErr").textContent = e.message || "验证失败";
  } finally {
    btn.disabled = false;
  }
}

// ---------- 智谱清言登录（自动捕获 Cookie，手工粘贴为兜底） ----------
// 自动路径：wild-view 拉起独立 profile 的浏览器 → 用户正常登录 → CDP 捕获 Cookie。
// 独立 profile 天然隔离，多账号逐个添加互不干扰（无需手动开无痕）。
let glmPoll = null;

function startGLMLogin() {
  $("glmErr").textContent = "";
  $("glmStatus").textContent = "正在启动浏览器…";
  $("glmManual").classList.add("hidden");
  $("glmAuto").classList.remove("hidden");
  $("glmOverlay").classList.remove("hidden");
  api("/api/login/glm_auto", {})
    .then(() => {
      $("glmStatus").textContent = "浏览器已打开，请在其中登录智谱清言…";
      startGLMPoll();
    })
    .catch((e) => {
      $("glmStatus").textContent = "";
      $("glmErr").textContent = (e.message || "启动失败") + "（可展开下方手工方式）";
      $("glmManual").classList.remove("hidden");
    });
}

function startGLMPoll() {
  stopGLMPoll();
  glmPoll = setInterval(async () => {
    try {
      const st = await api("/api/login/glm_auto_status");
      if (st.status === "success") {
        stopGLMPoll();
        $("glmStatus").textContent = `✅ 已添加账号：${st.nickname || st.uid}`;
        toast("智谱清言账号已添加");
        await loadState();
        refreshFees();
        setTimeout(() => $("glmOverlay").classList.add("hidden"), 1200);
      } else if (st.status === "failed") {
        stopGLMPoll();
        $("glmStatus").textContent = "";
        $("glmErr").textContent = (st.error || "登录失败") + "（可展开下方手工方式）";
        $("glmManual").classList.remove("hidden");
      } else if (st.status === "cancelled" || st.status === "idle") {
        stopGLMPoll();
      }
    } catch (e) { /* 忽略瞬时错误 */ }
  }, 2000);
}

function stopGLMPoll() {
  if (glmPoll) { clearInterval(glmPoll); glmPoll = null; }
}

function cancelGLMLogin() {
  stopGLMPoll();
  api("/api/login/glm_auto_cancel", {}).catch(() => {});
  $("glmOverlay").classList.add("hidden");
}

// 手工兜底：粘贴 refresh_token
async function submitGLMToken() {
  const token = ($("glmTokenInput").value || "").trim();
  if (!token) { $("glmErr").textContent = "请粘贴 refresh_token"; return; }
  const btn = $("btnGLMSubmit");
  btn.disabled = true;
  $("glmErr").textContent = "验证中…";
  try {
    await api("/api/login/glm_token", { refresh_token: token });
    stopGLMPoll();
    $("glmOverlay").classList.add("hidden");
    toast("智谱清言账号已添加");
    await loadState();
    refreshFees();
  } catch (e) {
    $("glmErr").textContent = e.message || "验证失败";
  } finally {
    btn.disabled = false;
  }
}

// ---------- 签到时间（设置弹层内编辑；单次变更立即保存） ----------
function delTime(t) {
  const times = (state.checkin_times || []).filter((x) => x !== t);
  saveTimes(times);
}

function addTime() {
  // 点「＋」不再**直接**塞入当前时刻（旧行为：想加 21:30 只能先加「现在」再删，
  // 用户 2026-10-21 报「签到时间添加没法手动选」）。改为就地展开一个原生
  // <input type="time">，选好再点「确定」；取消 / Esc / 点别处即收起，且不发请求。
  const box = $("timeEditor");
  if (!box.hidden) { closeTimeEditor(); return; }
  const now = new Date();
  $("timePicker").value = `${String(now.getHours()).padStart(2, "0")}:${String(now.getMinutes()).padStart(2, "0")}`;
  box.hidden = false;
  $("timePicker").focus();
}

function closeTimeEditor() {
  $("timeEditor").hidden = true;
}

function commitTime() {
  const v = ($("timePicker").value || "").trim();
  if (!v) { toast("请先选择时间"); return; }
  const times = (state.checkin_times || []).slice();
  if (times.includes(v)) { toast(`${v} 已在列表中`); closeTimeEditor(); return; }
  times.push(v);
  closeTimeEditor();
  saveTimes(times.sort());
}

async function saveTimes(times) {
  try {
    await api("/api/config/checkin_times", { times });
    toast("签到时间已更新");
    loadState();
  } catch (e) { toast(e.message); }
}

// ---------- 纯签到开关（设置弹层内，切换立即保存） ----------
async function toggleCheckinEnabled() {
  try {
    await api("/api/config/checkin_enabled", { enabled: $("chkCheckinEnabled").checked });
    state.checkin_enabled = $("chkCheckinEnabled").checked;
    toast("设置已保存");
  } catch (e) { toast(e.message); loadState(); }
}

// ---------- 开机自启（设置弹层内，切换立即保存） ----------
async function toggleAutostart() {
  try {
    await api("/api/config/autostart", { on: $("chkAutostart").checked });
    toast("设置已保存");
  } catch (e) { toast(e.message); loadState(); }
}

// ---------- 设置弹层（统一配置：监听、管理密码、纯签到、开机自启、临期阈值） ----------
function selectedHost() {
  const v = $("selHost").value;
  if (v !== "__custom__") return v;
  return $("inHost").value.trim();
}

// isLoopbackHost 判定是否「仅本机可访问」：环回 IP / localhost。
// 对应后端 config.Listen.IsLoopback：**显式写环回才算安全**，空主机名视为对外暴露。
function isLoopbackHost(h) {
  const s = (h || "").trim().toLowerCase().replace(/^\[|\]$/g, "");
  if (s === "localhost") return true;
  return s === "127.0.0.1" || s === "::1" || /^127\./.test(s);
}

// syncListenRisk 按当前选定的监听地址，动态显示/隐藏黄色警告条与管理密码的必填星号。
// 默认 127.0.0.1（本机）时两者均不显示——本机监听无需密码，提示只会干扰。
function syncListenRisk() {
  const needPass = !isLoopbackHost(selectedHost());
  $("listenRiskTip").classList.toggle("hidden", !needPass);
  $("adminPassReq").classList.toggle("hidden", !needPass);
}

function openSettings() {
  // 监听
  $("inPort").value = state.listen_port;
  $("selHost").value = state.listen_host === "127.0.0.1" ? "127.0.0.1"
    : (state.listen_host === "0.0.0.0" || state.listen_host === "" || state.listen_host === "::") ? "0.0.0.0"
    : "__custom__";
  if ($("selHost").value === "__custom__") {
    $("inHost").value = state.listen_host;
    $("customHostRow").classList.remove("hidden");
  } else {
    $("customHostRow").classList.add("hidden");
  }
  // 管理密码：后端不回显，只提示是否已设置（留空 = 不改动）
  $("adminPassInput").value = "";
  $("adminPassInput").placeholder = state.admin_pass_set
    ? "已设置（留空 = 不改动；填入新值 = 修改）"
    : (state.auth_required ? "必填：监听非 127.0.0.1 时面板必须鉴权" : "留空 = 面板不鉴权（仅本机监听时允许）");
  // 纯签到 + 开机自启 + 临期阈值
  $("chkCheckinEnabled").checked = !!state.checkin_enabled;
  $("chkAutostart").checked = !!state.autostart;
  $("inExpiring").value = String(state.expiring_days || 1);
  syncListenRisk(); // 按当前监听地址初始化警告条与必填星号
  $("settingsOverlay").classList.remove("hidden");
}

function closeSettings() {
  closeTimeEditor(); // 弹层关掉时不留半开的时间选择器
  $("settingsOverlay").classList.add("hidden");
}

// toHalfWidthAscii 规整输入：全角 ！～（U+FF01–U+FF5E）与全角空格自动折成半角，
// 其余非 ASCII（中文、假名、带重音字母）直接丢弃。
// 折而不丢：全角/半角由输入法状态决定，同一个键位两种码位，没必要为此打断输入。
function toHalfWidthAscii(v) {
  const s = String(v == null ? "" : v);
  let out = "";
  for (const ch of s) {
    const c = ch.codePointAt(0);
    if (c >= 0xff01 && c <= 0xff5e) { out += String.fromCharCode(c - 0xfee0); continue; }
    if (c === 0x3000) { out += " "; continue; }
    if (c >= 0x20 && c <= 0x7e) { out += ch; }
  }
  return out;
}

// asciiOnlyInput 让输入框只保留半角可打印 ASCII。
// 组合输入（拼音候选）期间不干预，compositionend / input 时再规整，避免打断输入法；
// 粘贴同样兜底。被改动过时回调一次，供调用方提示。
function asciiOnlyInput(el, onFiltered) {
  if (!el) return;
  let composing = false;
  const clean = () => {
    const v = el.value;
    const next = toHalfWidthAscii(v);
    if (next === v) return;
    const pos = el.selectionStart == null ? next.length : el.selectionStart;
    const shift = v.length - next.length;
    el.value = next;
    try { el.setSelectionRange(Math.max(0, pos - shift), Math.max(0, pos - shift)); } catch (e) { /* 不支持则忽略 */ }
    if (onFiltered) onFiltered();
  };
  el.addEventListener("compositionstart", () => { composing = true; });
  el.addEventListener("compositionend", () => { composing = false; clean(); });
  el.addEventListener("input", () => { if (!composing) clean(); });
  el.addEventListener("paste", () => setTimeout(clean, 0));
}

async function saveSettings() {
  const expDays = Number($("inExpiring").value);
  if (!Number.isInteger(expDays) || expDays < 1 || expDays > 365) {
    toast("临期阈值请输入 1–365 天的整数");
    return;
  }
  // 1) 监听地址 + 管理密码（保存即热切换；改密码会使旧会话失效）
  const body = { host: selectedHost(), port: parseInt($("inPort").value, 10) || 0 };
  const adminPass = $("adminPassInput").value.trim();
  // 只允许可打印 ASCII：中文与全角字符在切换输入法后极易输错（后端同样会拒）。
  if (adminPass && /[^\x20-\x7e]/.test(adminPass)) {
    toast("管理密码只能使用英文、数字和半角符号（不支持中文与全角字符）");
    return;
  }
  if (adminPass) body.admin_password = adminPass; // 空 = 不改动，避免覆盖已设密码
  try {
    await api("/api/config/listen", body);
  } catch (e) { toast(e.message); return; }
  // 刚设置/修改密码：旧会话已被作废，立即用新密码重新登录，保证本次保存的后续步骤可用。
  if (adminPass) {
    try {
      const r = await api("/api/auth/login", { password: adminPass });
      authSession = r.session || "";
    } catch (e) { toast(e.message); closeSettings(); showLogin("管理密码已变更，请重新登录"); return; }
  }

  // 2) 临期阈值（自定义自然日数，独立端点即时生效）
  if (expDays !== (state.expiring_days || 1)) {
    try {
      await api("/api/config/expiring_days", { days: expDays });
    } catch (e) { toast(e.message); return; }
  }

  toast(adminPass ? "设置已保存，管理密码已生效" : "设置已保存");
  closeSettings();
  loadState();
}

async function clearAdminPassword() {
  if (!confirm("确定清除管理密码？清除后面板将不再鉴权（仅允许监听 127.0.0.1）。")) return;
  try {
    await api("/api/config/admin_password", { password: "" });
  } catch (e) { toast(e.message); return; }
  authSession = "";
  toast("管理密码已清除，面板鉴权已关闭");
  closeSettings();
  await ensureSession();
}

// ---------- 显示名修改弹层 ----------
let renameUid = null;

function openRename(uid, currentName) {
  renameUid = uid;
  $("rnUid").textContent = shortUid(uid);
  $("rnInput").value = currentName === shortUid(uid) ? "" : (currentName || "");
  $("renameOverlay").classList.remove("hidden");
  $("rnInput").focus();
}

function closeRename() {
  $("renameOverlay").classList.add("hidden");
  renameUid = null;
}

async function saveRename() {
  if (!renameUid) return;
  const nickname = $("rnInput").value.trim();
  if (!nickname) { toast("显示名不能为空"); return; }
  try {
    await api("/api/account/nickname", { uid: renameUid, nickname });
    toast("显示名已更新");
    closeRename();
    loadState();
  } catch (e) { toast(e.message); }
}

async function copyText(text, label) {
  try {
    await navigator.clipboard.writeText(text);
    toast(`${label}已复制到剪贴板`);
  } catch (e) {
    // 降级方案：execCommand
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    try {
      document.execCommand("copy");
      toast(`${label}已复制到剪贴板`);
    } catch (err) {
      toast("复制失败，请手动复制");
    }
    document.body.removeChild(ta);
  }
}
function openHelp() { $("helpOverlay").classList.remove("hidden"); }
function closeHelp() { $("helpOverlay").classList.add("hidden"); }
function openAbout() { $("aboutOverlay").classList.remove("hidden"); }
function closeAbout() { $("aboutOverlay").classList.add("hidden"); }

// ---------- 通用确认框 ----------
function confirmDialog(msg, onOk) {
  $("confirmMsg").textContent = msg;
  $("confirmOverlay").classList.remove("hidden");
  $("btnConfirmOk").onclick = () => { $("confirmOverlay").classList.add("hidden"); onOk(); };
  $("btnConfirmCancel").onclick = () => $("confirmOverlay").classList.add("hidden");
}

// ---------- 事件绑定 ----------
function bind() {
  $("btnAddWB").onclick = () => promptLogin("workbuddy");
  $("btnAddWBAI").onclick = () => promptLogin("workbuddyai");
  $("btnAddTrae").onclick = () => promptLogin("traework");
  $("btnAddQoderCN").onclick = () => promptLogin("qodercn");
  $("btnAddQoderCOM").onclick = () => promptLogin("qodercom");
  $("btnAddQwen").onclick = () => promptLogin("qwenwork");
  $("btnAddRaccoon").onclick = () => promptLogin("raccoon");
  $("btnAddLoomy").onclick = () => promptLogin("loomy");
  $("btnAddMonkeyCode").onclick = () => promptLogin("monkeycode");
  $("btnAddOfficeAce").onclick = () => promptLogin("officeace");
  $("btnAddMiniMax").onclick = () => promptLogin("minimax");
  $("btnAddLobsterAI").onclick = () => promptLogin("lobsterai");
  $("btnAddZCode").onclick = () => promptLogin("zcode");
  $("btnAddGemini").onclick = () => promptLogin("gemini");
  $("btnAddCodeArts").onclick = () => promptLogin("codearts");
  $("btnAddModelScope").onclick = () => openModelScopeImport(false);
  $("btnAddModelScopeAI").onclick = () => openModelScopeImport(true);
  $("btnAddCline").onclick = () => {
    $("clineKeyInput").value = "";
    $("clineErr").textContent = "";
    $("clineWarn").textContent = "";
    $("clineOverlay").classList.remove("hidden");
    setTimeout(() => $("clineKeyInput").focus(), 30);
  };
  $("btnClineCancel").onclick = () => $("clineOverlay").classList.add("hidden");
  $("btnClineSubmit").onclick = submitClineKey;
  $("btnAddComate").onclick = () => openComateDialog();
  $("btnComateSubmit").onclick = submitComateSID;
  $("btnComateCancel").onclick = () => $("comateOverlay").classList.add("hidden");
  $("btnAddLingxi").onclick = () => openLingxiDialog();
  $("btnLingxiSubmit").onclick = submitLingxiSID;
  $("btnLingxiCancel").onclick = () => $("lingxiOverlay").classList.add("hidden");
  $("btnAddTeleAgent").onclick = () => {
    $("teleAgentErr").textContent = "";
    $("teleAgentTokenInput").value = "";
    $("teleAgentOverlay").classList.remove("hidden");
    setTimeout(() => $("teleAgentTokenInput").focus(), 30);
  };
  $("btnTeleAgentSubmit").onclick = submitTeleAgentToken;
  $("btnTeleAgentCancel").onclick = () => $("teleAgentOverlay").classList.add("hidden");
  $("btnAddDeepAI").onclick = () => {
    $("deepaiErr").textContent = "";
    $("deepaiKeyInput").value = "";
    $("deepaiOverlay").classList.remove("hidden");
    setTimeout(() => $("deepaiKeyInput").focus(), 30);
  };
  $("btnDeepAIKeySubmit").onclick = submitDeepAIKey;
  $("btnDeepAICancel").onclick = () => $("deepaiOverlay").classList.add("hidden");
  $("btnAddCustom").onclick = () => {
    resetCustomForm();
    renderCustomList();
    $("customOverlay").classList.remove("hidden");
  };
  $("btnCustomSave").onclick = saveCustomChannel;
  $("btnCustomProbe").onclick = probeCustomModels;
  $("btnCustomReset").onclick = resetCustomForm;
  $("btnCustomClose").onclick = () => $("customOverlay").classList.add("hidden");
  $("btnAddChatGPT").onclick = () => {
    $("cgptErr").textContent = "";
    $("cgptCookieInput").value = "";
    $("cgptAuthInput").value = "";
    $("chatgptOverlay").classList.remove("hidden");
    setTimeout(() => $("cgptCookieInput").focus(), 30);
  };
  $("btnCgptSubmit").onclick = submitChatGPTAuth;
  $("btnCgptCancel").onclick = () => $("chatgptOverlay").classList.add("hidden");
  $("btnAddDoubao").onclick = () => openDoubaoDialog();
  $("btnDoubaoQrStart").onclick = () => startDoubaoQr();
  $("btnDoubaoCancel").onclick = () => closeDoubaoDialog();
  $("btnDoubaoManualToggle").onclick = () => {
    const box = $("doubaoManual");
    const show = box.classList.contains("hidden");
    box.classList.toggle("hidden", !show);
    $("btnDoubaoManualToggle").textContent = show ? "收起手工方式" : "展开手工方式";
    if (show) setTimeout(() => $("doubaoCookieInput").focus(), 30);
  };
  $("btnDoubaoCookie").onclick = () => submitDoubaoCookie();
  $("btnMSSubmit").onclick = submitModelScopeToken;
  $("btnMSCancel").onclick = () => $("msOverlay").classList.add("hidden");
  $("btnAddGLM").onclick = () => startGLMLogin();
  $("btnGLMSubmit").onclick = submitGLMToken;
  $("btnGLMCancel").onclick = cancelGLMLogin;
  $("btnGLMToggleManual").onclick = () => $("glmManual").classList.toggle("hidden");
  $("acctViewSeg").querySelectorAll(".seg-btn").forEach((b) => {
    b.onclick = () => setAcctView(b.dataset.view);
  });
  syncAcctViewSeg();
  $("btnShowHiddenChannels").onclick = (e) => { e.stopPropagation(); toggleHiddenChannelPicker(); };
  // 汇总条末尾的「已隐藏 N 渠道」chip 点击打开设置（事件委托到容器上）。
  const csEl = $("creditSummary");
  if (csEl) csEl.addEventListener("click", (e) => {
    const chip = e.target.closest ? e.target.closest("[data-hidden-toggle]") : null;
    if (chip) toggleHiddenChannelPicker();
  });
  $("btnCheckinAll").onclick = checkinAll;
  $("btnRefreshAll").onclick = refreshAll;
  $("btnAddTime").onclick = addTime;
  $("btnTimeOk").onclick = commitTime;
  $("btnTimeCancel").onclick = closeTimeEditor;
  $("timePicker").onkeydown = (e) => {
    if (e.key === "Enter") { e.preventDefault(); commitTime(); }
    else if (e.key === "Escape") { e.preventDefault(); closeTimeEditor(); }
  };
  // 点选择器之外的地方即收起（与其它浮层同口径：不落库、不留半开状态）
  document.addEventListener("click", (e) => {
    const ed = $("timeEditor");
    if (ed.hidden) return;
    const t = e.target;
    if (ed.contains(t) || t === $("btnAddTime")) return;
    closeTimeEditor();
  });
  $("btnCopyUrl").onclick = copyUrl;
  $("btnSubmitCallback").onclick = submitLoginCallback;
  $("lcCallbackUrl").addEventListener("keydown", (e) => { if (e.key === "Enter") submitLoginCallback(); });
  $("btnCancelLogin").onclick = cancelLogin;
  bindLoomyDialog(); // Loomy 短信登录弹层（表单在面板里，不再 window.open 本机引导页）
  $("btnRefreshFees").onclick = refreshFees;
  // 模型查找面板（纯前端）：入口按钮 + 关闭 + 输入即过滤 + 结果点击复制完整 ID。
  $("btnModelSearch").onclick = openModelSearch;
  $("modelSearchOverlay").onclick = (e) => { if (e.target === $("modelSearchOverlay")) closeModelSearch(); };
  $("modelSearchInput").oninput = (e) => renderModelSearch(e.target.value);
  $("modelSearchInput").onkeydown = (e) => { if (e.key === "Escape") closeModelSearch(); };
  $("modelSearchList").onclick = (e) => {
    const row = e.target.closest(".ms-row");
    if (row) copyText(row.dataset.mid, "模型 ID");
  };
  $("modelSearchList").onkeydown = (e) => {
    if (e.key !== "Enter" && e.key !== " ") return;
    const row = e.target.closest(".ms-row");
    if (row) { e.preventDefault(); copyText(row.dataset.mid, "模型 ID"); }
  };
  $("chkCheckinEnabled").onchange = toggleCheckinEnabled;
  $("chkAutostart").onchange = toggleAutostart;
  $("btnAdminLogout").onclick = () => logout();
  $("btnClearAdminPass").onclick = clearAdminPassword;
  $("btnAdminLogin").onclick = submitLogin;
  $("adminLoginPass").onkeydown = (e) => { if (e.key === "Enter") submitLogin(); };
  // 设置新密码时即时规整（登录框不过滤：老配置若已有非 ASCII 密码，仍要能登进来）。
  let asciiHintAt = 0;
  asciiOnlyInput($("adminPassInput"), () => {
    const now = Date.now();
    if (now - asciiHintAt < 3000) return;
    asciiHintAt = now;
    toast("全角已自动转半角；中文等非 ASCII 字符已过滤（仅支持英文、数字、半角符号）");
  });

  // 顶栏齿轮进入统一设置（点击地址/Key 文本仍为复制）
  $("btnSettings").onclick = openSettings;

  // 统一设置弹层
  $("btnSettingsSave").onclick = saveSettings;
  $("btnSettingsCancel").onclick = closeSettings;
  $("selHost").onchange = () => {
    $("customHostRow").classList.toggle("hidden", $("selHost").value !== "__custom__");
    syncListenRisk(); // 监听地址变化 → 实时间同步警告条与必填星号
  };
  // 自定义主机名边输边判（可能一开始就填着非本机地址）
  $("inHost").addEventListener("input", syncListenRisk);

  // 显示名修改弹层
  $("btnRenameSave").onclick = saveRename;
  $("btnRenameCancel").onclick = closeRename;
  $("rnInput").addEventListener("keydown", (e) => { if (e.key === "Enter") saveRename(); });

  // 点击弹层空白处关闭
  $("settingsOverlay").onclick = (e) => { if (e.target === $("settingsOverlay")) closeSettings(); };
  $("renameOverlay").onclick = (e) => { if (e.target === $("renameOverlay")) closeRename(); };
  $("helpOverlay").onclick = (e) => { if (e.target === $("helpOverlay")) closeHelp(); };

  $("btnHelp").onclick = openHelp;
  $("btnAbout").onclick = openAbout;
  $("btnHelpClose").onclick = closeHelp;
  $("btnAboutClose").onclick = closeAbout;

  // 登录确认弹层
  $("btnLoginConfirm").onclick = confirmLogin;
  $("btnLoginConfirmCancel").onclick = () => $("loginConfirmOverlay").classList.add("hidden");
  $("loginConfirmOverlay").onclick = (e) => { if (e.target === $("loginConfirmOverlay")) $("loginConfirmOverlay").classList.add("hidden"); };

  $("aboutOverlay").onclick = (e) => { if (e.target === $("aboutOverlay")) closeAbout(); };
}

// ---------- 初始化 ----------
(async function init() {
  bind();
  bindMainTabs();
  bindUsage();
  // 会话探针（不返回 401）：未登录状态下只拉这接口，避免控制台报错
  try {
    const st = await api("/api/auth/state");
    if (st.auth_enabled && !st.auth_session) { showLogin(); return; }
    authSession = st.auth_session || "";
  } catch (e) { /* 探针失败走下面的常规加载（如代理拦截） */ }  loadUsage(); // 页面加载即拉取（首次渲染自动刷新，不依赖手动点击）
  await loadState(); // 状态瞬间返回
  await loadFees();  // 费率表用缓存/静态兜底，秒开
})();

// ---------- 用量与流水面板 ----------
let usageDays = 7;
let usageChart = null;    // token 折线图（echarts 实例）
let creditChart = null;   // 积分消耗折线图（echarts 实例）
let balanceChart = null;  // 余额变化折线图（真实余额采样，echarts 实例）
let recentAll = [];       // 全量最近流水（分页源，时间升序）
let recentPage = 0;
let lastNames = {};       // 最近一次渲染的 uid→昵称表（翻页时复用）
const RECENT_PAGE_SIZE = 20;
const MODEL_TOP_N = 20;   // 模型榜只保留前 N 名

function fmtCredits(n) {
  if (n == null) return "-";
  return Number(n).toLocaleString("zh-CN");
}

function fmtTokensFull(n) {
  if (!n) return "0";
  if (n >= 1e8) return (n / 1e8).toFixed(2) + "亿";
  if (n >= 1e4) return (n / 1e4).toFixed(1) + "万";
  return Number(n).toLocaleString("zh-CN");
}

// 渠道显示名统一走 chLabel（CH_LABEL）。此处原有第二份副本 CH_NAMES，
// 新增渠道只改一处必然漏（raccoon / loomy / monkeycode / traecode 曾在使用面板显示成英文 id）。

async function loadUsage() {
  try {
    const st = await api(`/api/usage?days=${usageDays}`);
    if (st.disabled) {
      $("usageSince").textContent = "（统计不可用）";
      return;
    }
    renderUsage(st);
    loadBalance();
  } catch (e) { /* 统计加载失败不阻塞 */ }
}

function renderUsage(st) {
  // 角标：已记录起始日
  if (st.recorded_since) {
    const days = Math.max(1, Math.round((Date.now() - new Date(st.recorded_since + "T00:00:00")) / 86400000) + 1);
    $("usageSince").textContent = `已记录 ${days} 天`;
  } else {
    $("usageSince").textContent = "暂无记录";
  }
  $("ucTokens").textContent = fmtTokensFull(st.token.total);
  $("ucReqs").textContent = fmtCredits(st.token.requests);
  $("ucSpend").textContent = fmtCredits(st.credit.spend);
  $("ucEarn").textContent = fmtCredits(st.credit.earn);

  renderModelTable(st.token.by_model || [], usageDays);
  renderCreditTab(st.credit || {});
  renderUsageChart(st);
  renderCreditChart(st.credit || {});
}

function renderModelTable(rows, days) {
  const tb = $("tblModels").querySelector("tbody");
  if (!rows.length) { tb.innerHTML = `<tr><td colspan="5" class="empty-cell">暂无数据（流水自本功能上线后开始记录）</td></tr>`; return; }
  const top = rows.slice(0, MODEL_TOP_N); // 前 20 名，已按 token 降序
  tb.innerHTML = top.map((r) => {
    const avg = days > 1 ? Math.round((r.pt + r.ct) / days) : (r.pt + r.ct);
    return `<tr>
      <td>${esc(r.model)}</td><td><span class="badge ${chClass(r.channel)}">${esc(chLabel(r.channel))}</span></td>
      <td class="num">${fmtCredits(r.requests)}</td><td class="num">${fmtTokensFull(r.pt + r.ct)}</td>
      <td class="num">${fmtTokensFull(avg)}</td></tr>`;
  }).join("");
}

function renderCreditTab(credit) {
  const entries = credit.entries || [];
  const names = credit.name_map || {};
  // 分页渲染流水（折线图由 renderCreditChart 基于同一份条目自算）
  recentAll = entries;
  recentPage = 0;
  lastNames = names;
  renderRecentPage(names);
  renderCreditChart(entries, names);
}

function renderRecentPage(names) {
  const kinds = { earn: "↑签到/发放", spend: "↓消耗", expire: "✖过期" };
  const pages = Math.max(1, Math.ceil(recentAll.length / RECENT_PAGE_SIZE));
  if (recentPage >= pages) recentPage = pages - 1;
  // 倒序展示（最新在前）：从尾部往前取当前页
  const end = recentAll.length - recentPage * RECENT_PAGE_SIZE;
  const start = Math.max(0, end - RECENT_PAGE_SIZE);
  const slice = recentAll.slice(start, end).reverse();
  $("recentList").innerHTML = slice.length
    ? slice.map((r) => `<div class="rline ${r.kind}">
        <span class="rtime">${new Date(r.ts * 1000).toLocaleString("zh-CN", { month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit" })}</span>
        <span class="rkind">${kinds[r.kind] || r.kind}</span>
        <span class="ramount">${fmtCredits(r.amount)}</span>
        <span class="racct"><span class="badge ${chClass(r.channel)}">${esc(chLabel(r.channel))}</span> ${esc((names || {})[r.uid] || shortUid(r.uid))}</span>
        <span class="rname">${esc(r.note || "")}</span>
        <span class="rbal">余额 ${fmtCredits(r.balance)}</span></div>`).join("")
    : `<div class="muted" style="padding:8px">暂无流水</div>`;
  $("pgInfo").textContent = `${recentPage + 1} / ${pages}`;
  $("pgPrev").disabled = recentPage === 0;
  $("pgNext").disabled = recentPage >= pages - 1;
}

// makeChart 懒建 echarts 实例；图表库未就绪时在容器里显示提示并返回 null。
// 两种原因都会走这里：CDN 不可达，或 integrity 校验不通
// （内容被篡改时浏览器会拒绝执行脚本，变成 typeof echarts === "undefined"）。
function makeChart(box, existing) {
  if (typeof echarts === "undefined") {
    box.textContent = "图表库未加载（CDN 不可达或校验不通），表格不受影响";
    return null;
  }
  return existing || echarts.init(box);
}

function renderUsageChart(st) {
  const box = $("usageChart");
  usageChart = makeChart(box, usageChart);
  if (!usageChart) return;
  const byDay = (st.token.by_day || []);
  const dates = byDay.map((d) => d.date);
  // 渠道系列：取所有出现过的渠道并集
  const chans = [...new Set(byDay.flatMap((d) => Object.keys(d.by_channel || {})))];
  const series = chans.map((ch) => ({
    name: chNameOf(ch), type: "line", smooth: true,
    data: byDay.map((d) => d.by_channel[ch] || 0),
  }));
  usageChart.setOption({
    tooltip: { trigger: "axis" },
    legend: { data: series.map((s) => s.name) },
    grid: { left: 50, right: 20, top: 36, bottom: 28 },
    xAxis: { type: "category", data: dates },
    yAxis: { type: "value", axisLabel: { formatter: (v) => fmtTokensFull(v) } },
    series,
  }, true);
  usageChart.resize();
}

// renderCreditChart 积分消耗折线图：按日聚合各账号 spend（原始条目自算），
// 只画消耗总量前 10 的账号；不含入项/过期。
// 余额变化曲线：数据来自 /api/balance（每次额度查询成功后的真实余额）。
// 与下方积分流水图并列展示，口径不同：曲线是绝对值，流水是分类增减。
async function loadBalance() {
  try {
    const st = await api(`/api/balance?days=${usageDays}`);
    renderBalanceChart(st);
  } catch (e) { /* 曲线失败不阻塞流水 */ }
}

function renderBalanceChart(st) {
  const box = $("balanceChart");
  if (!box) return;
  const series = (st && st.series) || [];
  if ((st && st.disabled) || !series.length) {
    box.style.display = "none";
    if (balanceChart) { balanceChart.dispose(); balanceChart = null; }
    return;
  }
  box.style.display = "";
  balanceChart = makeChart(box, balanceChart);
  if (!balanceChart) return;
  const lastCredits = (s) => {
    const pts = s.points || [];
    return pts.length ? pts[pts.length - 1].credits : 0;
  };
  // 只画余额最高的 10 个账号，避免图例与折线过多。
  const top = series.slice().sort((a, b) => lastCredits(b) - lastCredits(a)).slice(0, 10);
  const data = top.map((s) => ({
    name: `${chLabel(s.channel)} ${s.nickname || shortUid(s.uid)}`,
    type: "line", smooth: true, showSymbol: false,
    data: (s.points || []).map((p) => [p.ts * 1000, p.credits]),
  }));
  balanceChart.setOption({
    tooltip: { trigger: "axis", valueFormatter: (v) => fmtCredits(v) },
    legend: { type: "scroll", data: data.map((s) => s.name) },
    grid: { left: 56, right: 20, top: 36, bottom: 28 },
    xAxis: { type: "time", axisLabel: { formatter: (v) => fmtDay(Math.floor(v / 1000)) } },
    yAxis: { type: "value", scale: true, axisLabel: { formatter: (v) => fmtCredits(v) } },
    series: data,
  }, true);
  balanceChart.resize();
}

function renderCreditChart(entries, names) {
  const box = $("creditChart");
  const spends = entries.filter((e) => e.kind === "spend");
  if (!spends.length) { box.style.display = "none"; if (creditChart) { creditChart.dispose(); creditChart = null; } return; }
  box.style.display = "";
  creditChart = makeChart(box, creditChart);
  if (!creditChart) return;
  // 按日 × 账号聚合
  const dates = [...new Set(spends.map((e) => fmtDay(e.ts)))].sort();
  const byAcct = {}; // uid -> {date: spend}
  const totals = {}; // uid -> 总消耗
  for (const e of spends) {
    const d = fmtDay(e.ts);
    (byAcct[e.uid] ||= {})[d] = (byAcct[e.uid][d] || 0) + -e.amount;
    totals[e.uid] = (totals[e.uid] || 0) + -e.amount;
  }
  const top10 = Object.keys(totals).sort((a, b) => totals[b] - totals[a]).slice(0, 10);
  // 系列名带渠道前缀（跨渠道同名昵称可区分）：取该账号消耗条目中最多的渠道
  const mainChOf = (uid) => {
    const cnt = {};
    for (const e of spends) if (e.uid === uid) cnt[e.channel] = (cnt[e.channel] || 0) + 1;
    return Object.keys(cnt).sort((a, b) => cnt[b] - cnt[a])[0] || "";
  };
  const series = top10.map((uid) => ({
    name: `${chLabel(mainChOf(uid))} ${names[uid] || shortUid(uid)}`, type: "line", smooth: true,
    data: dates.map((d) => byAcct[uid][d] || 0),
  }));
  creditChart.setOption({
    tooltip: { trigger: "axis", valueFormatter: (v) => fmtCredits(v) },
    legend: { data: series.map((s) => s.name) },
    grid: { left: 50, right: 20, top: 36, bottom: 28 },
    xAxis: { type: "category", data: dates },
    yAxis: { type: "value", axisLabel: { formatter: (v) => fmtCredits(v) } },
    series,
  }, true);
  creditChart.resize();
}

// fmtDay 时间戳 → "09-21"（与 token 图 X 轴口径一致）
function fmtDay(ts) {
  const d = new Date(ts * 1000);
  return `${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
}

// 主面板 tab 切换（账号管理 / 用量与流水）
function bindMainTabs() {
  document.querySelectorAll(".main-tabs .mtab").forEach((b) => {
    b.onclick = () => {
      document.querySelectorAll(".main-tabs .mtab").forEach((x) => x.classList.toggle("active", x === b));
      $("mtabAccounts").classList.toggle("hidden", b.dataset.mtab !== "accounts");
      $("mtabUsage").classList.toggle("hidden", b.dataset.mtab !== "usage");
      if (b.dataset.mtab === "usage") {
        loadUsage(); // 切到用量 tab 时拉最新（首次渲染自动刷新）
        if (usageChart) usageChart.resize();
        if (creditChart) creditChart.resize();
      }
    };
  });

  bindFeesTabs(); // 费率面板渠道标签切换（事件委托一次绑定）
}

// 面板 tab / 范围切换事件（bind 末尾调用）
function bindUsage() {
  $("btnRefreshUsage").onclick = loadUsage;
  $("usageRange").querySelectorAll(".seg-btn").forEach((b) => {
    b.onclick = () => {
      usageDays = parseInt(b.dataset.days, 10);
      $("usageRange").querySelectorAll(".seg-btn").forEach((x) => x.classList.toggle("active", x === b));
      loadUsage();
    };
  });
  document.querySelectorAll(".tabs .tab").forEach((b) => {
    b.onclick = () => {
      document.querySelectorAll(".tabs .tab").forEach((x) => x.classList.toggle("active", x === b));
      $("tabToken").classList.toggle("hidden", b.dataset.tab !== "token");
      $("tabCredit").classList.toggle("hidden", b.dataset.tab !== "credit");
      if (b.dataset.tab === "token" && usageChart) usageChart.resize();
      if (b.dataset.tab === "credit" && creditChart) creditChart.resize();
    };
  });
  $("pgPrev").onclick = () => { if (recentPage > 0) { recentPage--; renderRecentPage(lastNames); } };
  $("pgNext").onclick = () => { recentPage++; renderRecentPage(lastNames); };
  window.addEventListener("resize", () => { if (usageChart) usageChart.resize(); if (creditChart) creditChart.resize(); });
}

