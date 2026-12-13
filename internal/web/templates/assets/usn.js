// UnionStudioNode 的业务脚本，挂在 US 平台骨架上：
// 壳子、导航、主题、语言、i18n 字典、下载中心都由平台给，这里只做业务。
const esc = s => String(s ?? '').replace(/[&<>"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]));
const fmtDur = s => {
  if (s < 60) return s + 's';
  const m = Math.floor(s / 60), h = Math.floor(m / 60);
  return h ? `${h}h${m % 60}m` : `${m}m${s % 60}s`;
};
const fmtTime = iso => {
  const d = new Date(iso);
  // 0001-01-01 这类零值时间不显示，否则会渲染成一个莫名其妙的时刻
  if (isNaN(d) || d.getFullYear() < 1970) return '-';
  return d.toLocaleTimeString(LOCALE[LANG] || 'en-GB', {hour12:false});
};
const fmtBytes = n => {
  if (!n) return '0 B';
  if (n < 1024) return n + ' B';
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
  return (n / 1024 / 1024).toFixed(2) + ' MB';
};
// 状态码配色：2xx 绿、3xx 蓝、4xx 黄、5xx 红
const codeCls = s => s >= 500 ? 's5' : s >= 400 ? 's4' : s >= 300 ? 's3' : 's2';
// 探活失败的原始错误是 Go 的英文 errno，表格里只放一句人话，原文留在 title
function probeErr(raw) {
  const s = String(raw || '');
  if (!s) return '';
  if (/refused|actively refused/i.test(s)) return t('连接被拒绝');
  if (/certificate|x509|tls:/i.test(s)) return t('证书错误');
  if (/\b401\b|\b403\b/.test(s)) return t('鉴权失败');
  if (/\b404\b/.test(s)) return t('地址不存在');
  if (/timeout|deadline exceeded|timed out/i.test(s)) return t('连接超时');
  if (/no such host|lookup |dns/i.test(s)) return t('域名解析失败');
  if (/EOF|reset by peer|broken pipe|connection closed/i.test(s)) return t('连接中断');
  return t('探活失败');
}

// ---------- 语言与文案 ----------
// 字典由平台注入（window.__i18n，key 是中文原文），这里不再自带一份。
const LANG = window.__lang || 'zh';
const LOCALE = { zh: "zh-CN", en: "en-GB", ru: "ru-RU", fr: "fr-FR", de: "de-DE", ja: "ja-JP", ko: "ko-KR" };

function t(s, vars) {
  if (s === undefined || s === null) return "";
  const d = window.__i18n || {};
  let out = d[s] !== undefined ? d[s] : s;
  if (vars) for (const k in vars) out = out.split("{" + k + "}").join(vars[k]);
  return out;
}

// ---------- DOM ----------
// 页面按骨架拆成三片，同一时刻只有一片在文档里。
// 轮询与状态渲染是全站共用的，碰到不属于当前页的节点时就写进这个空节点，不抛错。
const EMPTY_NODE = {
  textContent: '', innerHTML: '', value: '', checked: false, hidden: false, disabled: false,
  className: '', title: '', placeholder: '', dataset: {}, style: {},
  classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
  addEventListener() {}, removeEventListener() {}, appendChild() {}, remove() {},
  querySelectorAll() { return []; }, querySelector() { return null; },
  setAttribute() {}, getAttribute() { return null; }, focus() {}, click() {}, closest() { return null; }
};
const $ = id => document.getElementById(id) || EMPTY_NODE;
let cfgLoaded = false;
let logDirty = false;
let logDir = 'logs';     // 配置里写的日志目录（可能相对），界面显示走 log_dir_abs
let recentDirty = false;
let lastStatus = null;
let lastAdmin = '';      // 最近一次读到的控制台地址，弹层用它做默认值
let rTimer = null;


function setConn(kind, text) {
  const el = $('conn');
  if (!el) return;
  el.className = 'pill' + (kind ? ' ' + kind : '');
  el.title = t(text);
  const txt = $('connText');
  if (txt) txt.textContent = t(text);
}

// 监听开关在途时先按用户的意图显示，免得轮询把勾选状态刷回去
let listenBusyUntil = 0;

// on / addr 是「外部访问」的，adm 是常驻的控制台地址。
// 开关只剩设置页一个：面板与侧栏只显示状态，控制集中在设置里。
function syncListenUI(on, addr, adm) {
  const busy = Date.now() < listenBusyUntil;
  const el = $('swSet');
  if (el) {
    if (!busy) el.checked = on;
    const wrap = el.closest('.sw');
    if (wrap) wrap.classList.toggle('busy', busy);
  }
  if ($('lisBar')) $('lisBar').classList.toggle('on', on);
  if ($('lisAdmin')) $('lisAdmin').textContent = adm || '-';
  if ($('lisAddr')) {
    $('lisAddr').textContent = on ? addr : t('已停止');
    $('lisAddr').classList.toggle('off', !on);
  }
  if ($('lisSub')) {
    $('lisSub').textContent = on
      ? t('OpenAI 兼容端点在 {a}', {a: addr})
      : t('面板不受影响，随时可以再打开');
  }
  if ($('lisState')) {
    $('lisState').textContent = on ? t('正在监听 {a}', {a: addr}) : t('已停止');
    $('lisState').className = 'lisstate ' + (on ? 'on' : 'off');
  }
  if ($('adminNow')) $('adminNow').textContent = adm || '-';
  if (adm) lastAdmin = adm;
}

// 开关只影响对外服务；面板是另一条监听，关了也照常刷。
// 例外是从对外端口打开的面板：那条连接会断，转去控制台地址继续用。
async function toggleListen(on) {
  listenBusyUntil = Date.now() + 2600;
  syncListenUI(on, (lastStatus && lastStatus.listen) || '', (lastStatus && lastStatus.admin_listen) || '');
  const r = await fetch('/api/listen', {
    method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({on: !!on})
  });
  const j = await r.json().catch(() => ({}));
  if (!r.ok) {
    listenBusyUntil = 0;
    alert(j.error?.message || t('操作失败'));
    poll();
    return false;
  }
  listenBusyUntil = 0;
  if (!on) {
    const adm = j.admin_listen || '';
    if ($('listenHint')) $('listenHint').textContent = t('对外服务已停止，面板仍在 {a}', {a: adm || location.host});
    // 从对外端口打开的页面马上会断，转到控制台地址。
    if (adm && location.host !== adm) setTimeout(function () { location.href = 'http://' + adm; }, 700);
  } else {
    setTimeout(poll, 300);
  }
  return true;
}

// 开关为关闭时，把子参数整块收起，避免误以为可以调
function syncVis() {
  $('logdetail').classList.toggle('hidden', !$('c_log').checked);
  $('recentLimitCell').classList.toggle('hidden', $('c_recent').value !== '1');
}

function render(st) {
  lastStatus = st;
  const onAir = st.listening !== false;
  const addr = st.listen || '';
  const adm = st.admin_listen || '';
  // 版本、运行时长由壳子的顶栏 chip 负责，这里只画面板自己的状态条。
  $('lisAdmin').textContent = adm || '-';
  $('lisAddr').textContent = onAir ? addr : t('已停止');
  $('lisSub').textContent = onAir ? '' : t('已停止');
  $('lisAdmin').title = adm || '';
  $('lisAddr').title = addr || '';
  $('total').textContent = st.requests_total;
  syncListenUI(onAir, addr, adm);

  const lg = st.log || {};
  const logOn = !!lg.enabled;
  $('logstate').textContent = logOn ? t("开启 · {n} 条", {n: lg.written || 0}) : t("关闭");
  $('logstate').className = logOn ? 'on' : 'off';
  $('logstate2').textContent = logOn
    ? t("已写 {n} 条 · {sz}", {n: lg.written || 0, sz: fmtBytes(lg.bytes || 0)})
    : t("未启用");
  if (!logDirty) $('c_log').checked = logOn;
  if (!recentDirty) $('c_recent').value = st.recent_enabled ? '1' : '0';
  syncVis();
  $('recstate2').textContent = st.recent_enabled
    ? (st.recent_limit ? t("保留 {n} 条", {n: st.recent_limit}) : t("滚动显示"))
    : t("已关闭");
  $('logstat').textContent = logOn
    ? t("单条上限 {cap} · 已写 {n} 条 · 丢弃 {drop} 条 · 累计 {sz}", {
        cap: lg.max_body_bytes ? fmtBytes(lg.max_body_bytes) : t("不截断"),
        n: lg.written || 0, drop: lg.dropped || 0, sz: fmtBytes(lg.bytes || 0)
      })
    : '';

  const ups = st.upstreams || [];
  const models = st.models || [];
  const flightList = st.inflight || [];
  const recentList = st.recent || [];

  // ---- KPI ----
  const online = ups.filter(u => u.enabled && u.healthy).length;
  const disabled = ups.filter(u => !u.enabled).length;
  $('kUps').textContent = `${online} / ${ups.length}`;
  $('kUpsSub').textContent = !ups.length ? t('还没有配置上游')
    : disabled ? t('{n} 台停用', {n: disabled}) : t('全部启用');
  // 0 表示不限并发，不计入总并发，改为统计有多少条「不限」的路线
  const totalConc = models.reduce((a, m) => a + m.concurrency, 0);
  const freeRoutes = models.reduce((a, m) => a + m.routes.filter(r => !(r.concurrency > 0)).length, 0);
  $('kModels').textContent = models.length;
  $('kModelsSub').textContent = !models.length ? t('暂无可用模型')
    : (totalConc ? t('限流额度 {n}', {n: totalConc}) + (freeRoutes ? t(' · {n} 条不限', {n: freeRoutes}) : '')
                 : t('全部不限并发'));
  $('kFlight').textContent = flightList.length;
  $('kFlightSub').textContent = t('累计开始 {n}', {n: st.requests_total});
  $('kRecent').textContent = st.recent_enabled ? recentList.length : '—';
  $('kRecentSub').textContent = st.recent_enabled ? t('已完成 {n}', {n: st.requests_done}) : t('面板已关闭');

  // ---- 上游实例 ----
  $('upsCount').textContent = ups.length;
  lastUp = new Map(ups.map(u => [u.id, u]));
  $('ups').innerHTML = ups.map(u => {
    const state = !u.enabled ? ['idle', t('停用')] : (u.healthy ? ['ok', t('在线')] : ['bad', t('离线')]);
    const concOf = m => (u.model_concurrency && u.model_concurrency[m]) || u.concurrency || 0;
    const inflightOf = m => (u.inflight || {})[m] || 0;
    const caps = (u.models || []).map(m => concOf(m));
    // 有任一模型不限并发时，总占用率没有意义，进度条只反映在飞数量
    const anyFree = caps.some(c => !(c > 0));
    const totalCap = caps.reduce((a, c) => a + (c > 0 ? c : 0), 0);
    const inflight = Object.values(u.inflight || {}).reduce((a, b) => a + b, 0);
    const pct = anyFree || !totalCap ? 0 : Math.min(100, inflight / totalCap * 100);

    const chips = (u.models || []).map(m => {
      const cap = concOf(m), n = inflightOf(m), limited = cap > 0;
      const hot = limited && n >= cap;
      const bar = limited
        ? `<span class="bar mini"><i class="${hot ? 'full' : ''}" style="width:${Math.min(100, n / cap * 100)}%"></i></span>`
        : '';
      return `<span class="chip-model" title="${limited ? t('在飞 {n} / 并发 {cap}', {n: n, cap: cap}) : t('在飞 {n} · 不限并发', {n: n})}">
        <span class="nm">${esc(m)}</span>
        <span class="rt${hot ? ' hot' : ''}">${limited ? `${n}/${cap}` : `${n} · ${t('不限')}`}</span>
        ${bar}
      </span>`;
    }).join('');
    // 配置过、但这台实例当前不再提供的模型：保留配置，标为失联，不参与聚合
    const lost = (u.lost_models || []).map(m =>
      `<span class="chip-model lost" title="${t('该模型在这台实例上已不可用；恢复后自动回到池里')}">
        <span class="nm">${esc(m)}</span><span class="rt">${t('失联')}</span></span>`
    ).join('');
    const modelCell = (chips + lost) || `<span class="empty" style="padding:0">${t('无')}</span>`;
    const latency = u.enabled
      ? (u.last_error
        ? `<span class="err" title="${esc(u.last_error)}">${probeErr(u.last_error)}</span>`
        : `${u.latency_ms || 0}ms`)
      : '<span class="sub">—</span>';

    return `<tr>
      <td><span class="state ${state[0]}"><span class="dot ${state[0]}"></span>${state[1]}</span></td>
      <td><b>${esc(u.id)}</b><br><span class="tag">${esc(u.name)}</span></td>
      <td class="mono">${esc(u.base_url)}</td>
      <td class="num" style="white-space:nowrap">${Object.keys(u.model_concurrency || {}).length ? `<span class="tag">${t('按模型')}</span>` : (u.concurrency > 0 ? u.concurrency : `<span class="sub">${t('不限')}</span>`)}</td>
      <td><div class="bar" title="${anyFree ? t('在飞 {n} · 不限并发', {n: inflight}) : t('在飞 {n} / 总并发 {cap}', {n: inflight, cap: totalCap})}"><i class="${!anyFree && totalCap && inflight >= totalCap ? 'full' : ''}" style="width:${pct}%"></i></div></td>
      <td>${modelCell}</td>
      <td class="num">${latency}</td>
      <td><div class="btnrow">
        <button class="mini" onclick="openUp('${esc(u.id)}')">${t('编辑')}</button>
        <button class="mini" onclick="probe('${esc(u.id)}')">${t('探活')}</button>
        <button class="mini danger" onclick="delUp('${esc(u.id)}')">${t('删除')}</button>
      </div></td></tr>`;
  }).join('') || `<tr><td colspan="8" class="empty">${t('还没有配置上游，点右上角「新建上游」开始')}</td></tr>`;

  // ---- 聚合模型 ----
  $('models').innerHTML = models.map(m => {
    const dist = m.routes.map(r => {
      const limited = r.concurrency > 0;
      const pct = limited ? Math.min(100, r.inflight / r.concurrency * 100) : 0;
      const hot = limited && r.inflight >= r.concurrency;
      return `<span class="chip-model" title="${limited ? `${r.inflight}/${r.concurrency}` : t('在飞 {n} · 不限并发', {n: r.inflight})}">
        <span class="nm">${esc(r.upstream_id)}</span>
        <span class="rt${hot ? ' hot' : ''}">${limited ? `${r.inflight}/${r.concurrency}` : `${r.inflight} · ${t('不限')}`}</span>
        ${limited ? `<span class="bar mini"><i class="${hot ? 'full' : ''}" style="width:${pct}%"></i></span>` : ''}
      </span>`;
    }).join('');
    return `<tr>
      <td><b>${esc(m.id)}</b></td>
      <td class="num" style="white-space:nowrap">${m.concurrency > 0 ? m.concurrency : `<span class="sub">${t('不限')}</span>`}</td>
      <td class="num">${m.inflight}</td>
      <td>${dist}</td></tr>`;
  }).join('') || `<tr><td colspan="4" class="empty">${t('没有可用模型，检查上游是否加载了模型')}</td></tr>`;

  $('q').textContent = models.length
    ? t('{n} 个模型', {n: models.length}) + (totalConc ? t(' · 限流额度 {c}', {c: totalConc}) : t(' · 全部不限并发')) : '';

  // ---- 进行中：不受「最近请求」开关影响 ----
  if (flightList.length) {
    $('flightSec').classList.remove('hidden');
    $('flightcount').textContent = flightList.length;
    $('flightinfo').textContent = t('实时刷新 · 2s');
    $('flight').innerHTML = flightList.map(r => `<tr>
      <td><b>${esc(r.model)}</b></td>
      <td>${esc(r.upstream_id || '-')}</td>
      <td><span class="mono">${esc(r.path)}</span>${r.stream ? ' <span class="tag sse">SSE</span>' : ''}</td>
      <td class="num">${(r.elapsed_ms / 1000).toFixed(1)}s</td>
      <td class="num">${fmtBytes(r.bytes || 0)}</td></tr>`).join('');
  } else {
    $('flightSec').classList.add('hidden');
    $('flight').innerHTML = '';
  }

  // ---- 最近请求 ----
  $('recentSec').classList.toggle('hidden', !st.recent_enabled);
  if (!st.recent_enabled) {
    $('recent').innerHTML = '';
  } else {
    const limit = st.recent_limit || 0;
    $('recentinfo').textContent = limit
      ? t('保留最近 {n} 条 · 表格最多显示 200 条', {n: limit})
      : t('滚动显示 · 默认 {n} 条窗口', {n: Math.max(recentList.length, 200)});
    $('recent').innerHTML = recentList.slice(0, 200).map(r => `<tr>
        <td class="mono">${fmtTime(r.at)}</td>
        <td>${esc(r.model)}</td>
        <td>${esc(r.upstream_id || '-')}</td>
        <td><span class="mono">${esc(r.path)}</span>${r.stream ? ' <span class="tag sse">SSE</span>' : ''}</td>
        <td class="num"><span class="code ${codeCls(r.status)}">${r.status}</span></td>
        <td class="num">${r.queue_ms != null ? r.queue_ms + 'ms' : '-'}</td>
        <td class="num">${r.ttft_ms >= 0 ? r.ttft_ms + 'ms' : '-'}</td>
        <td class="num">${r.duration_ms}ms</td>
        <td class="num">${fmtBytes(r.bytes || 0)}</td></tr>`).join('')
      || `<tr><td colspan="9" class="empty">${t('暂无请求')}</td></tr>`;
  }

  if (logOn) {
    $('recenthint').textContent = t('日志开启：完整请求与响应写入 {f}，已写 {n} 条，丢弃 {d} 条',
      {f: lg.file || lg.dir, n: lg.written || 0, d: lg.dropped || 0});
  } else {
    $('recenthint').textContent = st.recent_enabled
      ? t('日志关闭：本表只在内存里，重启即清空。需要留存完整请求与响应请到「请求日志」里开启。')
      : t('面板已关闭：不记录已完成请求，进程内不保留表格数据。「进行中」不受影响，仍在跑的请求照常显示。');
  }

  const bad = $('cfgbad');
  if (st.config_error) {
    bad.classList.remove('hidden');
    bad.textContent = t('配置文件改动被拒绝，已回滚到上一份合法配置：{e}', {e: st.config_error});
  } else {
    bad.classList.add('hidden');
  }

  if (!cfgLoaded) {
    cfgLoaded = true;
    loadCfg();
  }
}

async function loadCfg() {
  try {
    const r = await fetch('/api/config');
    const d = await r.json();
    const c = d.config || {};
    const lv = String(c.listen || '127.0.0.1:8080');
    const colon = lv.lastIndexOf(':');
    $('c_host').value = colon > 0 ? lv.slice(0, colon) : lv;
    $('c_port').value = colon > 0 ? lv.slice(colon + 1) : '8080';
    const av = String(c.admin_listen || '127.0.0.1:8081');
    // 控制台地址在弹层里改，这里不覆盖输入框，避免轮询把正在编辑的值冲掉
    lastAdmin = av;
    $('c_queue').value = c.queue_timeout_sec ?? 30;
    $('c_probe').value = c.probe_interval_sec ?? 5;
    $('c_log').checked = !!c.log?.enabled;
    // 目录只显示解析后的绝对路径；真正保存的值放在 logDir 里，改目录走弹层。
    logDir = c.log?.dir ?? 'logs';
    $('c_logdir').textContent = d.log_dir_abs || logDir;
    $('c_logdir').title = d.log_dir_abs || logDir;
    $('c_logmax').value = Math.round((c.log?.max_body_bytes ?? 0) / 1024);
    $('c_logdays').value = c.log?.keep_days ?? 7;
    $('c_recent').value = c.recent?.enabled ? '1' : '0';
    $('c_recentlimit').value = c.recent?.limit ?? 0;
    syncVis();
  } catch (e) { /* 状态轮询会把连接状态显示出来 */ }
}

async function poll() {
  if (document.hidden) return; // 页面在后台时不做无谓轮询，切回来立刻补一次
  try {
    const r = await fetch('/api/status');
    render(await r.json());
    setConn('ok', '已连接');
  } catch (e) {
    setConn('bad', '连接中断');
  }
}

async function postCfg(body) {
  const r = await fetch('/api/config', {method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify(body)});
  if (!r.ok) { const j = await r.json(); alert(j.error?.message || t('保存失败')); return false; }
  await r.json();
  poll();
  return true;
}

async function saveCore() {
  await postCfg({
    queue_timeout_sec: parseInt($('c_queue').value || '30', 10),
    probe_interval_sec: parseInt($('c_probe').value || '5', 10)
  });
}

async function saveListen() {
  const host = $('c_host').value.trim() || '127.0.0.1';
  const port = parseInt($('c_port').value || '8080', 10);
  if (!(port > 0 && port < 65536)) { alert(t('端口需在 1..65535 之间')); return; }
  await applyListen(host + ':' + port);
}

// 恢复本机默认监听，等同手动把地址端口填回 127.0.0.1:8080 再应用。
function resetListen() {
  $('c_host').value = '127.0.0.1';
  $('c_port').value = '8080';
  applyListen('127.0.0.1:8080');
}

// 控制台地址在弹层里改：打开时按当前地址回填，关上不影响任何状态
function openAdmin() {
  const av = String(lastAdmin || location.host || '127.0.0.1:8081');
  const ac = av.lastIndexOf(':');
  $('c_ahost').value = ac > 0 ? av.slice(0, ac) : av;
  $('c_aport').value = ac > 0 ? av.slice(ac + 1) : '8081';
  if ($('aNow')) $('aNow').textContent = av || '-';
  if ($('adminHint')) $('adminHint').textContent = '';
  $('amodal').classList.remove('hidden');
  setTimeout(() => $('c_aport').focus(), 30);
}

function closeAdmin() {
  $('amodal').classList.add('hidden');
}

// 控制台地址走普通配置接口：切成功才落盘，失败原样不动。
async function saveAdmin() {
  const host = $('c_ahost').value.trim() || '127.0.0.1';
  const port = parseInt($('c_aport').value || '8080', 10);
  if (!(port > 0 && port < 65536)) { alert(t('端口需在 1..65535 之间')); return false; }
  const addr = host + ':' + port;
  const r = await fetch('/api/config', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({admin_listen: addr})});
  const j = await r.json().catch(() => ({}));
  if (!r.ok) {
    if ($('adminHint')) $('adminHint').textContent = j.error?.message || t('保存失败');
    return false;
  }
  const now = j.admin_listen || addr;
  if ($('adminHint')) $('adminHint').textContent = t('控制台现在在 {a}', {a: now});
  lastAdmin = now;
  if (now !== location.host) alert(t('控制台已切到 {a}，请改用该地址打开面板', {a: now}));
  else closeAdmin();
  poll();
  return true;
}

// 切监听是独立动作：后端先在新地址上起来，成了才写配置，失败则原样不动。
async function applyListen(addr) {
  const hint = $('listenHint');
  const r = await fetch('/api/listen', {method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({listen: addr})});
  const j = await r.json().catch(() => ({}));
  if (!r.ok) {
    if (hint) hint.textContent = j.error?.message || t('切换监听失败');
    return false;
  }
  const now = j.listen || '';
  if (!now) {
    // 对外服务正停着：这次只把地址存下来，不顺手打开。
    if (hint) hint.textContent = t('已保存 {a}，对外服务当前是停止状态', {a: j.saved || addr});
    loadCfg();
    poll();
    return true;
  }
  if (hint) hint.textContent = t('现在监听：{a}', {a: now});
  loadCfg();
  poll();
  // 页面在控制台上就什么都不用做——换的只是对外服务，控制台没动。
  // 只有从对外端口打开的页面会因为换地址失联，这时才提示改用控制台地址。
  const adm = (lastStatus && lastStatus.admin_listen) || '';
  if (adm && location.host !== adm && now !== location.host) {
    alert(t('本页所在的对外地址已停止，请改用控制台 {a} 打开', {a: adm}));
  }
  return true;
}

async function saveLog() {
  const kb = parseInt($('c_logmax').value || '0', 10);
  const ok = await postCfg({ log: {
    enabled: $('c_log').checked,
    dir: logDir || 'logs',
    max_body_bytes: Math.max(0, (isNaN(kb) ? 0 : kb) * 1024),
    keep_days: parseInt($('c_logdays').value || '0', 10)
  }});
  if (ok) logDirty = false;
}

// 日志目录：交给平台的本机目录选择器，不再让用户手打路径。
function openLogDir() {
  if (window.USPicker) {
    window.USPicker.pickDir({ start: logDir || '' }).then(function (r) {
      if (!r || !r.paths || !r.paths.length) return;
      logDir = r.paths[0];
      $('c_logdir').textContent = logDir;
      $('c_logdir').title = logDir;
      saveLog();
    });
    return;
  }
  $('c_logdir_input').value = logDir || 'logs';
  $('lmodal').classList.remove('hidden');
  $('c_logdir_input').focus();
}
function closeLogDir() {
  $('lmodal').classList.add('hidden');
}
function saveLogDir() {
  const v = $('c_logdir_input').value.trim();
  if (!v) return;
  logDir = v;
  $('c_logdir').textContent = v;
  $('c_logdir').title = v;
  closeLogDir();
  saveLog();
}

async function saveRecent() {
  const ok = await postCfg({ recent: {
    enabled: $('c_recent').value === '1',
    limit: parseInt($('c_recentlimit').value || '0', 10)
  }});
  if (ok) recentDirty = false;
}

// ---------- 新建 / 编辑上游 ----------

let lastUp = new Map();   // id -> 上游快照
let upRows = [];          // 弹层里启用中的模型行 {model, lost}
let upOff = [];           // 本次已排除的模型，保存时写进 disabled_models
let upSeen = [];          // 最近一次获取到的全部在线模型，用于恢复已排除项
let upCaps = {};          // 模型 -> 并发上限，0 / 缺省表示不限
let upEditing = null;     // 正在编辑的上游 id，新建时为 null

function openUp(id) {
  upEditing = id || null;
  const u = id ? lastUp.get(id) : null;
  $('mtitle').textContent = u ? t('编辑上游 {id}', {id: u.id}) : t('新建上游');
  $('mstate').textContent = u ? (u.enabled ? (u.healthy ? t('在线') : t('离线')) : t('停用')) : '';
  $('m_id').value = u ? u.id : '';
  $('m_id').disabled = !!u;
  $('m_name').value = u ? u.name : '';
  $('m_url').value = u ? u.base_url : '';
  $('m_key').value = '';
  $('m_key').placeholder = (u && u.api_key) ? t('已配置，留空则不修改') : t('可留空');
  $('m_clear').checked = false;
  $('m_clearWrap').style.display = (u && u.api_key) ? '' : 'none';
  $('m_enabled').value = u ? (u.enabled ? '1' : '0') : '1';
  $('mhint').textContent = '';
  upRows = [];
  upOff = [];
  upSeen = [];
  upCaps = {};
  if (u) {
    upRows = (u.models || []).map(m => ({model: m, lost: false}))
      .concat((u.lost_models || []).map(m => ({model: m, lost: true})));
    upOff = (u.disabled_models || []).slice();
    upSeen = (u.models || []).slice();
    upCaps = {...(u.model_concurrency || {})};
  }
  renderRows();
  $('modal').classList.remove('hidden');
  if (u) fetchModels(); // 编辑时顺手拉一次最新模型，失联的会被标出来
  else setTimeout(() => $('m_id').focus(), 30);
}

function closeUp() {
  $('modal').classList.add('hidden');
  upRows = [];
  upOff = [];
  upSeen = [];
  upCaps = {};
  upEditing = null;
}

async function fetchModels() {
  const url = $('m_url').value.trim();
  if (!url) { $('mhint').textContent = t('先填 Base URL'); return; }
  const prev = upEditing ? lastUp.get(upEditing) : null;
  const key = $('m_key').value.trim() || (prev ? (prev.api_key || '') : '');
  $('mhint').textContent = t('正在获取…');
  try {
    const r = await fetch('/api/probe-models', {method:'POST', headers:{'Content-Type':'application/json'},
      body: JSON.stringify({base_url: url, api_key: key})});
    const d = await r.json();
    if (!r.ok) { $('mhint').textContent = t('获取失败：') + (d.error?.message || r.status); return; }
    const models = d.models || [];
    const keptLost = upRows.filter(x => x.lost);
    upSeen = models.slice();
    // 已排除的模型不会自动回到列表，要恢复得点下面的「恢复」
    upRows = models.filter(m => !upOff.includes(m)).map(m => ({model: m, lost: false}));
    // 之前配置过、这次没返回的模型保留下来，标成失联
    keptLost.forEach(x => {
      if (!upRows.some(y => y.model === x.model) && !upOff.includes(x.model)) upRows.push(x);
    });
    const off = models.filter(m => upOff.includes(m)).length;
    $('mhint').textContent = t('获取到 {n} 个模型', {n: models.length})
      + (off ? t('，其中 {m} 个已排除', {m: off}) : '')
      + (keptLost.length ? t('，另有 {n} 个失联', {n: keptLost.length}) : '');
    renderRows();
  } catch (e) {
    $('mhint').textContent = t('获取失败：') + e;
  }
}

function renderRows() {
  const off = upOff.length ? `<div class="moff"><div class="hint">${t('已排除 {n} 个模型，它们不在可用池里：', {n: upOff.length})}</div>
    <div>${upOff.map(m => `<span class="chip-model"><span class="nm">${esc(m)}</span>
      <button class="mini" data-m="${esc(m)}" onclick="restoreModel(this.dataset.m)">${t('恢复')}</button></span>`).join('')}</div></div>` : '';
  if (!upRows.length) {
    $('mlist').innerHTML = `<div class="empty">${t('还没有启用的模型。先填地址，点「获取模型」；不要的可以逐个移除。')}</div>` + off;
    return;
  }
  $('mlist').innerHTML = `<table>
    <thead><tr><th>${t('模型')}</th><th>${t('状态')}</th><th class="num">${t('并发（0=不限）')}</th><th></th></tr></thead>
    <tbody>${upRows.map((r, i) => `<tr>
      <td class="mono">${esc(r.model)}</td>
      <td>${r.lost
        ? `<span class="state bad"><span class="dot bad"></span>${t('失联')}</span>`
        : `<span class="state ok"><span class="dot ok"></span>${t('在线')}</span>`}</td>
      <td class="num"><input type="number" min="0" max="64" style="width:78px" ${r.lost ? 'disabled' : ''}
        value="${upCaps[r.model] || 0}" data-m="${esc(r.model)}" onchange="setCap(this)" /></td>
      <td><div class="btnrow"><button class="mini danger" onclick="dropRow(${i})">${t('移除')}</button></div></td>
    </tr>`).join('')}</tbody></table>` + off;
}

// 每个模型各自的并发上限；0 或留空表示不限，交给上游自己排队
function setCap(el) {
  const m = el.dataset.m;
  const v = Math.max(0, Math.min(64, parseInt(el.value, 10) || 0));
  el.value = v;
  if (v > 0) upCaps[m] = v; else delete upCaps[m];
}

function dropRow(i) {
  const r = upRows[i];
  if (!r) return;
  upRows.splice(i, 1);
  // 在线模型被移除后记进排除列表，保存才会真正从池里消失；失联项本身也不在池里
  if (!r.lost && !upOff.includes(r.model)) upOff.push(r.model);
  renderRows();
}

function restoreModel(m) {
  upOff = upOff.filter(x => x !== m);
  if (upSeen.includes(m) && !upRows.some(y => y.model === m)) upRows.push({model: m, lost: false});
  renderRows();
}

async function saveUp() {
  const id = $('m_id').value.trim();
  const url = $('m_url').value.trim();
  if (!id || !url) return alert(t('ID 与 Base URL 必填'));
  if (!upEditing && lastUp.has(id)) return alert(t('ID {id} 已存在，请换一个，或在该行点「编辑」', {id}));

  const prev = upEditing ? lastUp.get(upEditing) : null;
  // 编辑时不回显密钥：留空表示沿用原来的；勾「清除已存密钥」才是真的清空
  const clearKey = $('m_clear').checked;
  const key = clearKey ? '' : ($('m_key').value.trim() || (prev ? (prev.api_key || '') : ''));

  // 只提交仍然在池里的模型额度；清成 0 的会从 map 里消失，后端就按不限处理
  const caps = {};
  upRows.forEach(r => { if (!r.lost && upCaps[r.model] > 0) caps[r.model] = upCaps[r.model]; });

  const body = {
    id, name: $('m_name').value.trim() || id, base_url: url, api_key: key,
    clear_api_key: clearKey,
    concurrency: prev ? (prev.concurrency || 0) : 0,  // 整台实例的兜底并发，模型级优先
    model_concurrency: caps,
    disabled_models: upOff.slice(),
    enabled: $('m_enabled').value === '1'
  };

  const r = await fetch('/api/upstreams', {method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify(body)});
  if (!r.ok) { const j = await r.json(); return alert(j.error?.message || t('保存失败')); }
  closeUp();
  poll();
}

async function delUp(id) {
  if (!confirm(t('删除上游 {id} ?', {id}))) return;
  await fetch('/api/upstreams/' + encodeURIComponent(id), {method:'DELETE'});
  poll();
}

async function probe(id) {
  await fetch('/api/upstreams/' + encodeURIComponent(id) + '/probe', {method:'POST'});
  poll();
}

// ---------- 导出 / 导入配置 ----------
// 导出交给浏览器下载，不碰页面状态。
function exportCfg() {
  location.href = '/api/config/export';
}

function pickCfg() { $('cfgpick').click(); }

// 选中的文件整体替换当前配置：服务端校验、落盘、重新探活，页面随后刷新。
async function importCfg(input) {
  const f = input.files && input.files[0];
  if (!f) return;
  input.value = '';              // 清空后同一个文件还能再选一次
  let text = '';
  try { text = await f.text(); } catch (e) { alert(t('导入失败')); return; }
  try {
    const r = await fetch('/api/config/import', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: text
    });
    const j = await r.json();
    if (!r.ok) { alert((j.error && j.error.message) || t('导入失败')); return; }
    $('cfghint2').textContent = t('上游实例') + ' ' + (j.upstreams || 0) +
      (j.need_restart ? ' · ' + t('监听地址已改，重启后生效') : '');
    poll();
  } catch (e) {
    alert(t('导入失败'));
  }
}

// ---------- 停止 ----------
// 进程退出后页面会显示连接中断；再启动需要在命令行重新运行一次。
function askStop() {
  if (!confirm(t('停止服务') + '?')) return;
  fetch('/api/stop', {method: 'POST'}).then(async r => {
    if (!r.ok) {
      const j = await r.json().catch(() => ({}));
      alert((j.error && j.error.message) || t('停止服务'));
    }
  }).catch(() => {});
}

// ---------- 重启 ----------
// 两道关：先点「重启服务」开弹层，再点一次带 3 秒冷静期的「确认重启」。
function askRestart() {
  const st = lastStatus;
  const n = st ? (st.inflight || []).length : 0;
  $('rtitle').textContent = n ? t('当前 {n} 条进行中', {n}) : (st ? t('当前无进行中请求') : '');
  $('rgo').disabled = true;
  let left = 3;
  $('rgo').textContent = t('确认重启（{n}）', {n: left});
  $('rmodal').classList.remove('hidden');
  clearInterval(rTimer);
  rTimer = setInterval(() => {
    left -= 1;
    if (left > 0) { $('rgo').textContent = t('确认重启（{n}）', {n: left}); return; }
    clearInterval(rTimer);
    rTimer = null;
    $('rgo').textContent = t('确认重启');
    $('rgo').disabled = false;
  }, 1000);
}

function closeRestart() {
  clearInterval(rTimer);
  rTimer = null;
  $('rmodal').classList.add('hidden');
}

async function doRestart() {
  closeRestart();
  setConn('warn', '正在重启…');
  try {
    await fetch('/api/restart', {method:'POST'});
  } catch (e) { /* 进程可能刚好在应答前退出，照常等恢复 */ }

  // 等新进程接上：先观察到一次连接失败，再等到能取到很小的 uptime，就刷新页面。
  let down = false;
  for (let i = 0; i < 120; i++) {
    await new Promise(r => setTimeout(r, 500));
    try {
      const r = await fetch('/api/status');
      const st = await r.json();
      if ((down && st.uptime_sec <= 60) || (i >= 8 && st.uptime_sec <= 20)) {
        location.reload();
        return;
      }
    } catch (e) {
      down = true;
    }
  }
  setConn('bad', '重启后未能连上');
}

// ---------- 插件 ----------
let pluginsCache = [];
let pluginsDir = '';
let cfgEditing = null;
let opEditing = null;

function pluginById(id) { return pluginsCache.find(p => p.id === id); }

function applyPlugins(j) {
  pluginsDir = (j && j.dir) || pluginsDir;
  pluginsCache = (j && j.plugins) || [];
  renderPlugins();
}

async function loadPlugins() {
  try {
    const r = await fetch('/api/plugins');
    const j = await r.json().catch(() => ({}));
    applyPlugins(j);
    const hint = $('pluginListHint');
    if (hint) hint.textContent = '';
  } catch (e) {
    const hint = $('pluginListHint');
    if (hint) hint.textContent = t('连接中断');
  }
}

function kindLabel(kind) {
  if (kind === 'repo-source') return t('来源');
  if (kind === 'repo-container') return t('容器');
  if (kind === 'app') return t('应用插件');
  return esc(kind || '');
}

function pluginStatus(p) {
  if (!p.enabled) return ['idle', t('停用'), p.error || ''];
  if (p.offline) return ['warn', t('离线冷却中'), p.offline_msg || p.error || ''];
  if (p.loaded) return ['ok', t('已加载'), ''];
  return ['bad', t('加载失败'), p.error || ''];
}

function renderNotices(notices) {
  const list = (notices || []).slice(0, 5);
  if (!list.length) return '';
  const rows = list.map(n => {
    const lv = ['info', 'warn', 'error'].indexOf(n.level) >= 0 ? n.level : 'info';
    const time = n.at ? fmtTime(n.at) : '';
    return '<div class="pnotice ' + lv + '"><span class="nt">' + esc(time) + '</span><span>' + esc(n.text || '') + '</span></div>';
  }).join('');
  return '<div class="pnotices">' + rows + '</div>';
}

function renderCard(p) {
  const st = pluginStatus(p);
  const caps = (p.capable || []).map(c => '<span class="cap-chip"><span class="nm">' + esc(c) + '</span></span>').join('');
  const capsHtml = caps || '<span class="sub">' + t('未声明能力') + '</span>';
  const meta = [
    '<span class="mono">' + esc(p.id) + '</span>',
    p.container ? t('容器') + ': ' + esc(p.container) : '',
    t('超时（秒）') + ': ' + esc(p.timeout_sec == null ? '-' : p.timeout_sec),
    t('最近探测') + ': ' + (p.checked_at ? fmtTime(p.checked_at) : '-')
  ].filter(Boolean).join(' · ');
  const errLine = (!p.loaded && p.error) ? '<div class="perr" title="' + esc(p.error) + '">' + esc(p.error) + '</div>' : '';
  const isContainer = p.kind === 'repo-container';
  const toggleLabel = p.enabled ? t('停用') : t('启用');
  // 停用后试跑按钮一起锁住，避免留下点了只报 409 的按钮
  const opDisabled = (isContainer || !p.enabled) ? ' disabled' : '';
  const opTitle = isContainer ? t('容器形态不接受自定义动作') : '';
  return '<div class="pcard" data-id="' + esc(p.id) + '">'
    + '<div class="prow">'
    + '<span class="pname">' + esc(p.name || p.id) + '</span>'
    + '<span class="pver">' + esc(p.version || '') + '</span>'
    + '<span class="tag">' + kindLabel(p.kind) + '</span>'
    + '<span class="pill ' + st[0] + '" title="' + esc(st[2]) + '">' + st[1] + '</span>'
    + '</div>'
    + '<div class="pmeta">' + meta + '</div>'
    + (p.description ? '<div class="pdesc">' + esc(p.description) + '</div>' : '')
    + errLine
    + '<div class="pchips">' + capsHtml + '</div>'
    + renderNotices(p.notices || [])
    + '<div class="pacts">'
    + '<button class="ghost mini" onclick="openPluginCfg(\'' + esc(p.id) + '\')">' + t('设置') + '</button>'
    + '<button class="ghost mini" onclick="togglePlugin(\'' + esc(p.id) + '\')">' + toggleLabel + '</button>'
    + '<button class="ghost mini" onclick="openPluginOp(\'' + esc(p.id) + '\')"' + opDisabled + ' title="' + esc(opTitle) + '">' + t('试运行动作') + '</button>'
    + '<button class="ghost danger mini" onclick="removePlugin(\'' + esc(p.id) + '\')">' + t('移除') + '</button>'
    + '</div>'
    + '</div>';
}

function renderPlugins() {
  const dirEl = $('pluginDir');
  if (dirEl) dirEl.textContent = pluginsDir || '-';
  const loaded = pluginsCache.filter(p => p.loaded).length;
  const total = pluginsCache.length;
  const cnt = $('pluginCount');
  if (cnt) cnt.textContent = t('已加载 {n} / 共 {m}', {n: loaded, m: total});
  const cards = $('pluginCards');
  const empty = $('pluginEmpty');
  if (!total) {
    if (cards) cards.classList.add('hidden');
    if (empty) empty.classList.remove('hidden');
  } else {
    if (cards) { cards.classList.remove('hidden'); cards.innerHTML = pluginsCache.map(renderCard).join(''); }
    if (empty) empty.classList.add('hidden');
  }
}

async function rescanPlugins() {
  const btn = $('pluginRescanBtn');
  const hint = $('pluginListHint');
  if (btn) btn.disabled = true;
  if (hint) hint.textContent = t('正在扫描…');
  try {
    const r = await fetch('/api/plugins/rescan', {method: 'POST'});
    const j = await r.json().catch(() => ({}));
    if (!r.ok) {
      if (hint) hint.textContent = t('扫描失败：') + (j.error && j.error.message ? j.error.message : r.status);
    } else {
      applyPlugins(j);
      if (hint) hint.textContent = '';
    }
  } catch (e) {
    if (hint) hint.textContent = t('扫描失败：') + t('连接中断');
  }
  if (btn) btn.disabled = false;
}

async function togglePlugin(id) {
  const p = pluginById(id);
  if (!p) return;
  try {
    const r = await fetch('/api/plugins/' + encodeURIComponent(id) + '/toggle', {
      method: 'POST', headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({disabled: !!p.enabled})
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) { alert((j.error && j.error.message) || t('操作失败')); return; }
    if (j.plugins) applyPlugins({dir: pluginsDir, plugins: j.plugins}); else loadPlugins();
  } catch (e) { alert(t('操作失败')); }
}

function isSecretField(f) {
  if (f.type === 'password') return true;
  return /token|key|secret|password/i.test(f.key || '');
}

function renderCfgField(f) {
  const secret = isSecretField(f);
  const inputType = f.type === 'number' ? 'number' : (secret ? 'password' : 'text');
  const req = f.required ? '<span class="pf-required">*</span>' : '';
  const qhint = f.hint ? '<span class="qhint" title="' + esc(f.hint) + '">?</span>' : '';
  const placeholder = f.placeholder || f.default || '';
  let control;
  if (f.type === 'bool') {
    const v = String(f.value ?? '').toLowerCase();
    control = '<select data-key="' + esc(f.key) + '" data-type="bool">'
      + '<option value="1"' + (v === '1' || v === 'true' ? ' selected' : '') + '>' + t('是') + '</option>'
      + '<option value="0"' + (v !== '1' && v !== 'true' ? ' selected' : '') + '>' + t('否') + '</option>'
      + '</select>';
  } else if (f.type === 'select') {
    const opts = (f.options || []).map(o => {
      const sel = String(f.value) === String(o.value) ? ' selected' : '';
      return '<option value="' + esc(o.value) + '"' + sel + '>' + esc(o.label || o.value) + '</option>';
    }).join('');
    control = '<select data-key="' + esc(f.key) + '" data-type="select">' + opts + '</select>';
  } else {
    control = '<input data-key="' + esc(f.key) + '" data-type="' + esc(f.type || 'text') + '" type="' + inputType
      + '" placeholder="' + esc(placeholder) + '" value="' + esc(f.value ?? '') + '" />';
  }
  return '<div class="pfield"><label>' + esc(f.label || f.key) + req + qhint + '</label>' + control + '</div>';
}

function openPluginCfg(id) {
  const p = pluginById(id);
  if (!p) return;
  cfgEditing = p;
  $('pCfgTitle').textContent = t('参数设置') + ' · ' + (p.name || p.id);
  $('pCfgMeta').textContent = p.id + (p.version ? ' · v' + p.version : '');
  $('pCfgHint').textContent = '';
  const fields = p.fields || [];
  $('pCfgFields').innerHTML = fields.length
    ? fields.map(renderCfgField).join('')
    : '<div class="stat" style="padding:10px 0">' + t('无参数项') + '</div>';
  $('pmodel').classList.remove('hidden');
}

function closePluginCfg() {
  cfgEditing = null;
  $('pmodel').classList.add('hidden');
}

async function savePluginCfg() {
  if (!cfgEditing) return;
  const id = cfgEditing.id;
  const values = {};
  const inputs = $('pCfgFields').querySelectorAll('input,select');
  inputs.forEach(el => {
    const f = (cfgEditing.fields || []).find(x => x.key === el.dataset.key);
    if (!f) return;
    const v = el.value;
    const cur = String(f.value ?? '');
    if (v === '' || v === cur) return;
    values[f.key] = v;
  });
  $('pCfgHint').textContent = t('正在保存…');
  try {
    const r = await fetch('/api/plugins/' + encodeURIComponent(id) + '/config', {
      method: 'POST', headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({values})
    });
    const j = await r.json().catch(() => ({}));
    if (!r.ok) { $('pCfgHint').textContent = (j.error && j.error.message) || t('保存参数失败'); return; }
    if (j.plugins) applyPlugins({dir: pluginsDir, plugins: j.plugins}); else loadPlugins();
    closePluginCfg();
  } catch (e) { $('pCfgHint').textContent = t('保存参数失败'); }
}

function openPluginOp(id) {
  const p = pluginById(id);
  if (!p) return;
  opEditing = p;
  $('opTitle').textContent = t('自定义动作') + ' · ' + (p.name || p.id);
  $('opState').textContent = p.id;
  const builtin = ['describe', 'probe'];
  const first = (p.capable || []).find(c => !builtin.includes(String(c).toLowerCase()));
  $('opName').value = first || '';
  $('opJson').value = '{}';
  const res = $('opResult');
  res.className = 'op-result hidden';
  res.textContent = '';
  $('opRunBtn').disabled = false;
  $('opmodal').classList.remove('hidden');
}

function closePluginOp() {
  opEditing = null;
  $('opmodal').classList.add('hidden');
}

async function runPluginOp() {
  if (!opEditing) return;
  const id = opEditing.id;
  const op = $('opName').value.trim();
  const res = $('opResult');
  let params = {};
  const raw = $('opJson').value.trim();
  if (raw) {
    try { params = JSON.parse(raw); }
    catch (e) {
      res.className = 'op-result err';
      res.textContent = t('JSON 格式有误，请检查后再运行');
      return;
    }
  }
  const body = Object.assign({op: op}, params);
  $('opRunBtn').disabled = true;
  try {
    const r = await fetch('/api/plugins/' + encodeURIComponent(id) + '/op', {
      method: 'POST', headers: {'Content-Type': 'application/json'},
      body: JSON.stringify(body)
    });
    const j = await r.json().catch(() => ({}));
    res.classList.remove('hidden');
    if (!r.ok) {
      res.classList.add('err');
      res.textContent = t('运行失败：') + (j.error && j.error.message ? j.error.message : r.status)
        + '\n' + t('状态码 {code}', {code: r.status});
    } else {
      res.classList.remove('err');
      res.textContent = (j.data === undefined || j.data === null)
        ? t('暂无返回数据')
        : JSON.stringify(j.data, null, 2);
    }
  } catch (e) {
    res.className = 'op-result err';
    res.textContent = t('运行失败：') + t('连接中断');
  }
  $('opRunBtn').disabled = false;
}

async function removePlugin(id) {
  const p = pluginById(id);
  if (!p) return;
  if (!confirm(t('移除后插件目录会被删除，插件参数一并清除'))) return;
  try {
    const r = await fetch('/api/plugins/' + encodeURIComponent(id), {method: 'DELETE'});
    const j = await r.json().catch(() => ({}));
    if (!r.ok) { alert((j.error && j.error.message) || t('操作失败')); return; }
    // 移除成功后把上次的安装结果条一起收掉，避免留下过期的“已安装”提示
    const box = $('pluginInstallResult');
    if (box) { box.innerHTML = ''; box.classList.add('hidden'); }
    if (j.plugins) applyPlugins({dir: pluginsDir, plugins: j.plugins}); else loadPlugins();
  } catch (e) { alert(t('操作失败')); }
}

function pickPluginZip() { $('pluginZipPick').click(); }

async function installPlugins(input) {
  // 先把文件塞进 FormData，再清空 input：files 是活引用，先清 value 会把它一起清空，导致点了没反应
  const files = input.files || [];
  if (!files.length) return;
  const fd = new FormData();
  for (let i = 0; i < files.length; i++) fd.append('file', files[i]);
  input.value = '';
  const btn = $('pluginInstallBtn');
  if (btn) btn.disabled = true;
  try {
    const r = await fetch('/api/plugins/install', {method: 'POST', body: fd});
    const j = await r.json().catch(() => ({}));
    if (!r.ok) {
      renderInstallResults([{file: '', ok: false, error: (j.error && j.error.message) || ('HTTP ' + r.status)}]);
    } else {
      renderInstallResults(j.results || []);
      applyPlugins({dir: j.dir || pluginsDir, plugins: j.plugins || pluginsCache});
    }
  } catch (e) {
    renderInstallResults([{file: '', ok: false, error: t('连接中断')}]);
  }
  if (btn) btn.disabled = false;
}

function renderInstallResults(results) {
  const box = $('pluginInstallResult');
  if (!box) return;
  const rows = results.map(x => {
    const ok = !!x.ok;
    const msg = ok
      ? (x.id ? t('已安装 {id} · v{ver}', {id: x.id, ver: x.version || '-'}) : '')
      : (x.error || '');
    return '<div class="ires ' + (ok ? 'ok' : 'bad') + '">'
      + '<span class="ifile">' + esc(x.file || '') + '</span>'
      + '<span class="imsg">' + esc(msg) + '</span></div>';
  }).join('');
  box.innerHTML = rows;
  box.classList.remove('hidden');
}

// ---------- 弹层与启动 ----------
// Esc 关闭弹层；点遮罩空白处也关闭。不属于当前页的弹层由空节点兜住。
document.addEventListener('keydown', e => {
  if (e.key !== 'Escape') return;
  if (!$('rmodal').classList.contains('hidden')) closeRestart();
  else if (!$('modal').classList.contains('hidden')) closeUp();
  else if (!$('pmodel').classList.contains('hidden')) closePluginCfg();
  else if (!$('opmodal').classList.contains('hidden')) closePluginOp();
});
document.querySelectorAll('.modal').forEach(m => {
  m.addEventListener('mousedown', e => {
    if (e.target !== m) return;
    if (m.id === 'rmodal') closeRestart();
    else if (m.id === 'modal') closeUp();
    else if (m.id === 'pmodel') closePluginCfg();
    else if (m.id === 'opmodal') closePluginOp();
  });
});

// 平台 app.js 先跑完（壳子、主题、语言、状态 chip、下载中心），再由本文件接管业务。
US.bootPage(function () {
  if (document.getElementById('c_log')) {
    $('c_log').addEventListener('change', () => { logDirty = true; syncVis(); });
    $('c_recent').addEventListener('change', () => {
      recentDirty = true;
      $('recentLimitCell').classList.toggle('hidden', $('c_recent').value !== '1');
    });
  }
  if (document.getElementById('page-plugins')) loadPlugins();
});

poll();
setInterval(poll, 2000);
document.addEventListener('visibilitychange', () => { if (!document.hidden) poll(); });
