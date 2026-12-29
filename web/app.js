/* 数据新鲜度工作台前端 */
(function () {
  'use strict';

  const $ = (sel, root) => (root || document).querySelector(sel);
  const $$ = (sel, root) => Array.from((root || document).querySelectorAll(sel));

  const state = {
    view: 'dashboard',
    connections: [],
    monitors: [],
    groups: [],
    monSelected: new Set(), // 配置页批量分组已勾选的监控项 ID
    settings: { intervalSec: 30, listen: '' },
    status: null,
    serverOffset: 0, // serverTime - clientTime (ms)
    fetchedAt: 0,
    filter: 'all', // 看板状态筛选：all / normal / delay / timeout / nodata / error
    refreshing: new Set(), // 正在单独刷新的监控项 ID
    pendingAction: null, // 登录验证通过后自动继续的待执行操作
    statusPromise: null, // 在途的 /api/status 请求（并发合并，避免重复拉取）
    statusSilent: false, // 当前在途拉取是否为后台静默轮询
    connDegraded: false, // 最近一次后台状态同步是否失败（仅状态栏提示，不弹红框）
    groupFilter: (() => { try { return sessionStorage.getItem('fh_groupFilter') || 'all'; } catch (e) { return 'all'; } })(), // 分组筛选：all / __ungrouped / 分组名
    picker: { connId: '', connName: '', tables: [], activeKey: '', columns: [] },
    toastTimer: null,
  };

  const STATUS_TEXT = {
    normal: '正常', delay: '延迟', timeout: '超时', nodata: '无数据',
    error: '查询出错', disabled: '已停用', pending: '检测中',
  };
  const DB_TYPE_TEXT = { mysql: 'MySQL', postgres: 'PostgreSQL', sqlserver: 'SQL Server' };
  const DEFAULT_PORTS = { mysql: 3306, postgres: 5432, sqlserver: 1433 };

  function esc(s) {
    return String(s == null ? '' : s)
      .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
  }

  async function api(path, opts) {
    const o = Object.assign({
      headers: { 'Content-Type': 'application/json' },
      cache: 'no-store',
    }, opts || {});
    let timer = null;
    if (o.timeoutMs && !o.signal) {
      const ctrl = new AbortController();
      o.signal = ctrl.signal;
      timer = setTimeout(() => ctrl.abort(), o.timeoutMs);
    }
    delete o.timeoutMs;
    let res;
    try {
      res = await fetch(path, o);
    } catch (e) {
      if (timer) clearTimeout(timer);
      const isAbort = e && e.name === 'AbortError';
      const err = new Error(isAbort
        ? '等待数据库查询结果超时（可稍后再试，或调大单次查询超时时间）'
        : '网络连接失败（服务未响应或连接被中断）');
      err.network = !isAbort;
      err.timeout = isAbort;
      throw err;
    }
    if (timer) clearTimeout(timer);
    let data = null;
    try { data = await res.json(); } catch (e) { data = null; }
    if (res.status === 401 && path !== '/api/login') {
      showLogin();
    }
    if (!res.ok) {
      const err = new Error((data && data.error) || ('请求失败 (' + res.status + ')'));
      err.status = res.status;
      throw err;
    }
    return data;
  }

  /* ---------- 访问口令登录 ---------- */
  function showLogin() {
    const mask = $('#loginMask');
    if (!mask) return;
    if (!mask.hidden) return; // 已弹出时不重复重置
    mask.hidden = false;
    $('#loginTip').textContent = '';
    setTimeout(() => { const el = $('#loginPassword'); if (el) el.focus(); }, 50);
  }

  function hideLogin() {
    const mask = $('#loginMask');
    if (mask) mask.hidden = true;
  }

  async function doLogin() {
    const pw = $('#loginPassword').value;
    const tip = $('#loginTip');
    if (!pw) { tip.textContent = '请输入访问口令'; return; }
    try {
      await api('/api/login', { method: 'POST', body: JSON.stringify({ password: pw }) });
      $('#loginPassword').value = '';
      hideLogin();
      loadStatus();
      if (state.view === 'config') loadConfig();
      if (!$('#groupModal').hidden) {
        loadConfig().then(() => { if (!$('#groupModal').hidden) renderGroupManageList(); });
      }
      const pending = state.pendingAction;
      state.pendingAction = null;
      toast('验证通过');
      if (typeof pending === 'function') pending();
    } catch (e) {
      tip.textContent = e.message || '口令错误';
    }
  }

  $('#btnLogin').addEventListener('click', doLogin);
  $('#loginPassword').addEventListener('keydown', (e) => { if (e.key === 'Enter') doLogin(); });

  async function checkAuth() {
    try {
      const r = await api('/api/auth');
      if (r.required && !r.authed) { showLogin(); return false; }
      return true;
    } catch (e) {
      return true;
    }
  }

  function toast(msg, isErr) {
    const el = $('#toast');
    el.textContent = msg;
    el.className = 'toast' + (isErr ? ' err' : '');
    el.hidden = false;
    clearTimeout(state.toastTimer);
    state.toastTimer = setTimeout(() => { el.hidden = true; }, 2600);
  }

  function fmtAge(sec) {
    sec = Math.max(0, Math.floor(sec));
    if (sec < 60) return sec + ' 秒';
    if (sec < 3600) return Math.floor(sec / 60) + ' 分 ' + (sec % 60) + ' 秒';
    if (sec < 86400) return Math.floor(sec / 3600) + ' 小时 ' + Math.floor((sec % 3600) / 60) + ' 分';
    return Math.floor(sec / 86400) + ' 天 ' + Math.floor((sec % 86400) / 3600) + ' 小时';
  }

  function nowServer() {
    return Date.now() + state.serverOffset;
  }

  function fmtClock(ms) {
    const d = new Date(ms);
    const p = (n) => String(n).padStart(2, '0');
    return p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
  }

  // 把数据库返回的 "YYYY-MM-DD HH:mm:ss" / "YYYY-MM-DD" 解析成本地时间戳（毫秒）
  function parseDbTime(s) {
    if (!s) return null;
    const m = String(s).match(/^(\d{4})-(\d{2})-(\d{2})(?:[ T](\d{2}):(\d{2}):(\d{2}))?/);
    if (!m) return null;
    return new Date(+m[1], +m[2] - 1, +m[3], +(m[4] || 0), +(m[5] || 0), +(m[6] || 0)).getTime();
  }

  /* ---------- 视图切换 ---------- */
  function switchView(v) {
    state.view = v;
    $$('.tab').forEach((b) => b.classList.toggle('active', b.dataset.view === v));
    $('#view-dashboard').hidden = v !== 'dashboard';
    $('#view-config').hidden = v !== 'config';
    if (v === 'config') loadConfig();
    if (v === 'dashboard') loadStatus();
  }

  $$('.tab').forEach((b) => b.addEventListener('click', () => switchView(b.dataset.view)));
  $('#btnGoConfig').addEventListener('click', () => switchView('config'));

  /* ---------- 看板 ---------- */
  // silent=true 用于 10 秒自动轮询：短暂断网不弹红框，只在右上状态栏提示并重试；
  // 并发调用复用同一个在途请求，避免重复 GET /api/status 互相覆盖。
  function loadStatus(silent) {
    const isSilent = silent === true;
    if (state.statusPromise) {
      if (!isSilent) state.statusSilent = false;
      return state.statusPromise;
    }
    state.statusSilent = isSilent;
    state.statusPromise = (async () => {
      try {
        let data;
        try {
          data = await api('/api/status');
        } catch (e) {
          // 网络层瞬时失败自动重试一次再下结论
          if (!e.network) throw e;
          await new Promise((r) => setTimeout(r, 1200));
          data = await api('/api/status');
        }
        const serverMs = new Date(data.serverTime).getTime();
        state.serverOffset = serverMs - Date.now();
        state.fetchedAt = Date.now();
        state.status = data;
        state.connDegraded = false;
        renderDashboard();
        return true;
      } catch (e) {
        if (e.status === 401 || String(e.message || '').indexOf('口令') >= 0) return false; // 未登录由口令框接管
        if (state.statusSilent || state.status) {
          // 已有缓存卡片或后台轮询失败：卡片继续按缓存走秒，仅状态栏提示，下次轮询自动恢复
          state.connDegraded = true;
          renderDashboard();
        } else {
          toast('获取状态失败：' + e.message, true);
        }
        return false;
      } finally {
        state.statusPromise = null;
      }
    })();
    return state.statusPromise;
  }

  const FILTER_LABEL = { normal: '正常', delay: '延迟', timeout: '超时', nodata: '无数据', error: '出错' };

  const UNGROUPED_KEY = '__ungrouped';

  function effectiveGroups(extraGroups) {
    const out = [];
    (extraGroups || []).concat(state.groups || []).forEach((g) => {
      g = String(g || '').trim();
      if (g && out.indexOf(g) < 0) out.push(g);
    });
    return out;
  }

  function renderDashboard() {
    const data = state.status;
    if (!data) return;
    const monitors = data.monitors || [];
    const groups = effectiveGroups(data.groups);

    // 当前分组若已被删除，自动回到全部
    if (state.groupFilter !== 'all' && state.groupFilter !== UNGROUPED_KEY && groups.indexOf(state.groupFilter) < 0) {
      state.groupFilter = 'all';
    }
    if (state.groupFilter === UNGROUPED_KEY && !monitors.some((m) => !m.group)) {
      state.groupFilter = 'all';
    }

    // 分组栏（位于 KPI 行与卡片列表之间）
    const ungroupedCount = monitors.filter((m) => !m.group).length;
    const groupBar = $('#groupBar');
    if (groups.length > 0 || ungroupedCount < monitors.length) {
      const groupChip = (key, label, count) =>
        `<button type="button" class="chip group-chip${state.groupFilter === key ? ' active' : ''}" data-group="${esc(key)}">${esc(label)} <span class="num">${count}</span></button>`;
      let html = `<span class="group-bar-label">分组筛选</span>` + groupChip('all', '全部', monitors.length);
      html += groups.map((g) => groupChip(g, g, monitors.filter((m) => m.group === g).length)).join('');
      if (ungroupedCount > 0) html += groupChip(UNGROUPED_KEY, '未分组', ungroupedCount);
      groupBar.innerHTML = html;
      groupBar.hidden = false;
    } else {
      groupBar.innerHTML = '';
      groupBar.hidden = true;
    }

    // 先按分组圈定范围，KPI 计数与状态筛选都在该范围内计算，保证数字与卡片一致
    const scoped = state.groupFilter === 'all'
      ? monitors
      : state.groupFilter === UNGROUPED_KEY
        ? monitors.filter((m) => !m.group)
        : monitors.filter((m) => m.group === state.groupFilter);
    const countStatus = (s) => scoped.filter((m) => (m.status || 'pending') === s).length;

    const chips = [
      ['all', '全部', countStatus('normal') + countStatus('delay') + countStatus('timeout') + countStatus('nodata') + countStatus('error'), 'blue'],
      ['normal', '正常', countStatus('normal'), 'green'],
      ['delay', '延迟', countStatus('delay'), 'amber'],
      ['timeout', '超时', countStatus('timeout'), 'red'],
      ['nodata', '无数据', countStatus('nodata'), 'gray'],
      ['error', '出错', countStatus('error'), 'red'],
    ];
    if (!(state.filter in FILTER_LABEL)) state.filter = 'all';
    $('#summary').innerHTML = chips.map((c) =>
      `<button type="button" class="chip ${c[3]}${state.filter === c[0] ? ' active' : ''}" data-filter="${c[0]}" title="点击筛选${c[1]}的监控项">` +
      `<span class="dot"></span>${c[1]} <span class="num">${c[2]}</span></button>`
    ).join('');

    $('#lastCheck').textContent = (data.lastCheckAt
      ? `上次检测 ${data.lastCheckAt} · 每 ${data.intervalSec} 秒自动检测`
      : `每 ${data.intervalSec} 秒自动检测`) + (state.connDegraded ? ' · 状态同步异常，稍后自动重试' : '');
    $('#lastCheck').classList.toggle('conn-warn', !!state.connDegraded);

    const cardsEl = $('#cards');
    const emptyEl = $('#dashEmpty');
    if (!monitors.length) {
      cardsEl.innerHTML = '';
      groupBar.hidden = true;
      emptyEl.hidden = false;
      return;
    }
    emptyEl.hidden = true;

    const shown = state.filter === 'all'
      ? scoped
      : scoped.filter((m) => (m.status || 'pending') === state.filter);

    if (!shown.length) {
      const scopeText = state.groupFilter === 'all' ? '' : `「${state.groupFilter === UNGROUPED_KEY ? '未分组' : state.groupFilter}」分组内`;
      cardsEl.innerHTML = `
        <div class="filter-empty">
          <div>${esc(scopeText)}当前筛选「${FILTER_LABEL[state.filter] || state.filter}」下没有监控项</div>
          <button type="button" class="btn sm" data-act="clear-filter">显示全部状态</button>
        </div>`;
      return;
    }

    cardsEl.innerHTML = shown.map((m) => {
      const st = m.status || 'pending';
      const disabled = st === 'disabled';
      const subParts = [];
      if (m.connectionName) subParts.push(m.connectionName + (m.connectionType ? ' · ' + (DB_TYPE_TEXT[m.connectionType] || m.connectionType) : ''));
      const tableFull = (m.schema ? m.schema + '.' : '') + m.table;
      subParts.push(tableFull + '.' + m.column);

      let ageHtml;
      if (st === 'normal' || st === 'delay' || st === 'timeout') {
        // 距离最新数据已过 = 当前时间（服务器时钟） - 最新数据时间，每秒实时走秒
        const latestMs = parseDbTime(m.latest);
        if (latestMs != null) {
          const age = Math.max(0, Math.floor((nowServer() - latestMs) / 1000));
          ageHtml = `<div class="age-value" data-age-latest="${latestMs}">${fmtAge(age)}</div>`;
        } else {
          const base = m.ageSeconds || 0;
          const elapsed = Math.floor((Date.now() - state.fetchedAt) / 1000);
          ageHtml = `<div class="age-value" data-age-card="${esc(m.id)}" data-base="${base}">${fmtAge(base + elapsed)}</div>`;
        }
      } else if (st === 'nodata') {
        ageHtml = `<div class="age-value small">表里还没有数据</div>`;
      } else if (st === 'error') {
        ageHtml = `<div class="age-value small">查询失败</div>`;
      } else if (st === 'disabled') {
        ageHtml = `<div class="age-value small">已停用</div>`;
      } else {
        ageHtml = `<div class="age-value small">等待首次检测…</div>`;
      }

      const errHtml = (st === 'error' && m.error)
        ? `<div class="err-text">${esc(m.error)}</div>` : '';

      return `
      <div class="card status-${esc(st)}" data-id="${esc(m.id)}">
        <div class="card-head">
          <div>
            <div class="card-title">${esc(m.label || m.table)}</div>
            ${m.group ? `<div class="card-sub"><span class="group-tag" style="margin-left:0">${esc(m.group)}</span></div>` : ''}
            <div class="card-sub">${esc(subParts.join(' · '))}</div>
          </div>
          <div class="card-side">
            <button type="button" class="card-refresh${state.refreshing.has(m.id) ? ' spinning' : ''}" data-refresh="${esc(m.id)}"
              title="${disabled ? '已停用，启用后可刷新' : '单独刷新这一项'}" aria-label="单独刷新 ${esc(m.label || m.table)}"
              ${state.refreshing.has(m.id) || disabled ? 'disabled' : ''} ${state.refreshing.has(m.id) ? 'aria-busy="true"' : ''}>
              <svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 12a9 9 0 1 1-2.64-6.36"/><polyline points="21 3 21 9 15 9"/></svg>
            </button>
            <span class="pill ${esc(st)}">${STATUS_TEXT[st] || st}</span>
          </div>
        </div>
        <div class="age-block">
          <div class="age-label">距离最新数据已过</div>
          ${ageHtml}
        </div>
        ${errHtml}
        <div class="card-foot">
          <div class="row"><span class="k">最新数据时间</span><span class="v">${m.hasLatest ? esc(m.latest) : '—'}</span></div>
          <div class="row"><span class="k">阈值</span><span class="v">延迟 &gt; ${m.warnMinutes} 分 · 超时 &gt; ${m.timeoutMinutes} 分</span></div>
          <div class="row"><span class="k">检测时间</span><span class="v">${esc(m.checkedAt || '—')}</span></div>
        </div>
      </div>`;
    }).join('');
  }

  // 分组标签点击筛选：切换分组时回到全部状态，状态筛选与分组筛选可叠加
  $('#groupBar').addEventListener('click', (e) => {
    const chip = e.target.closest('.chip[data-group]');
    if (!chip) return;
    state.groupFilter = chip.dataset.group;
    state.filter = 'all';
    try { sessionStorage.setItem('fh_groupFilter', state.groupFilter); } catch (err) { /* 忽略存储异常 */ }
    renderDashboard();
  });

  // KPI 标签点击筛选：点某个状态只看该类监控项，再点一次回到「全部」
  $('#summary').addEventListener('click', (e) => {
    const chip = e.target.closest('.chip[data-filter]');
    if (!chip) return;
    const f = chip.dataset.filter;
    state.filter = (f === 'all' || state.filter === f) ? 'all' : f;
    renderDashboard();
  });

  async function runSingleRefresh(id) {
    if (!id || state.refreshing.has(id)) return; // 防连点：在途期间直接忽略重复触发
    state.refreshing.add(id);
    renderDashboard();
    try {
      const r = await api('/api/monitors/' + encodeURIComponent(id) + '/check', { method: 'POST', timeoutMs: 310000 });
      if (state.status && r.monitor) {
        const mons = state.status.monitors || (state.status.monitors = []);
        const idx = mons.findIndex((m) => m.id === id);
        if (idx >= 0) mons[idx] = r.monitor;
        else mons.push(r.monitor);
      }
      const name = (r.monitor && (r.monitor.label || r.monitor.table)) || id;
      if (r.monitor && r.monitor.status === 'error') {
        toast('已刷新「' + name + '」，查询仍报错（原因见卡片）', true);
      } else {
        toast('「' + name + '」已单独刷新');
      }
      // 直接用响应里的最新结果更新卡片即可，不再额外发起一次 /api/status，
      // 避免那次多余请求网络抖动时弹出「获取状态失败」误报（KPI 计数本就在前端计算）。
    } catch (e) {
      if (e.status === 401 || String(e.message || '').indexOf('口令') >= 0) {
        // 口令框已弹出：验证通过后自动继续这次单独刷新，无需再点一次
        state.pendingAction = () => { runSingleRefresh(id); };
      } else if (e.timeout) {
        toast('刷新超时：该表查询未在限定时间内返回，可稍后再试', true);
      } else if (e.network) {
        toast('刷新未完成：与服务的连接中断（服务可能在重启或网络不稳定），请稍后再点一次', true);
      } else if (e.status === 404) {
        toast('刷新失败：监控项已不存在，或服务端还是旧版本程序（请替换新版 exe 并重启）', true);
      } else {
        toast('刷新失败：' + e.message, true);
      }
    } finally {
      state.refreshing.delete(id);
      renderDashboard();
    }
  }

  $('#cards').addEventListener('click', (e) => {
    const refBtn = e.target.closest('button[data-refresh]');
    if (refBtn) {
      runSingleRefresh(refBtn.dataset.refresh);
      return;
    }
    if (e.target.closest('[data-act="clear-filter"]')) {
      state.filter = 'all';
      renderDashboard();
    }
  });

  function tick() {
    const srvNow = nowServer();
    $('#serverClock').textContent = fmtClock(srvNow);
    if (state.view !== 'dashboard' || !state.status) return;
    const elapsed = Math.floor((Date.now() - state.fetchedAt) / 1000);
    // 以「最新数据时间」为锚点，用服务器当前时间实时计算已过时长
    $$('[data-age-latest]').forEach((el) => {
      const latestMs = Number(el.dataset.ageLatest || 0);
      if (!latestMs) return;
      el.textContent = fmtAge(Math.max(0, (srvNow - latestMs) / 1000));
    });
    $$('[data-age-card]').forEach((el) => {
      const base = Number(el.dataset.base || 0);
      el.textContent = fmtAge(base + elapsed);
    });
  }

  $('#btnCheck').addEventListener('click', async (ev) => {
    const btn = ev.currentTarget;
    btn.disabled = true;
    btn.textContent = '检测中…';
    try {
      await api('/api/check', { method: 'POST' });
      await loadStatus();
      toast('已完成检测');
    } catch (e) {
      if (String(e.message || '').indexOf('口令') < 0) toast('检测失败：' + e.message, true); // 未登录由口令框接管
    } finally {
      btn.disabled = false;
      btn.textContent = '立即检测';
    }
  });

  /* ---------- 配置页 ---------- */
  async function loadConfig() {
    try {
      const [conns, mons, settings, grps] = await Promise.all([
        api('/api/connections'),
        api('/api/monitors'),
        api('/api/settings'),
        api('/api/groups'),
      ]);
      state.connections = conns.connections || [];
      state.monitors = mons.monitors || [];
      state.groups = grps.groups || [];
      state.settings = settings || state.settings;
      const validIds = new Set(state.monitors.map((m) => m.id));
      Array.from(state.monSelected).forEach((id) => { if (!validIds.has(id)) state.monSelected.delete(id); });
      renderConnections();
      renderMonitors();
      renderSettings();
      renderGroupDatalist();
      if (!$('#groupModal').hidden) renderGroupManageList();
    } catch (e) {
      if (String(e.message || '').indexOf('口令') >= 0) return; // 未登录时由登录框接管，不弹错误提示
      toast('加载配置失败：' + e.message, true);
    }
  }

  function connName(id) {
    const c = state.connections.find((x) => x.id === id);
    return c ? c.name : '（已删除）';
  }

  function renderConnections() {
    const tb = $('#connRows');
    $('#connEmpty').hidden = state.connections.length > 0;
    tb.innerHTML = state.connections.map((c) => `
      <tr>
        <td>${esc(c.name)}</td>
        <td><span class="type-tag">${DB_TYPE_TEXT[c.type] || esc(c.type)}</span></td>
        <td class="mono">${esc(c.host)}:${c.port}</td>
        <td>${esc(c.database)}</td>
        <td>${esc(c.username)}</td>
        <td>${c.maxConns || 1}</td>
        <td class="actions">
          <button class="btn sm" data-act="test-conn" data-id="${esc(c.id)}">测试连接</button>
          <button class="btn sm primary" data-act="pick-table" data-id="${esc(c.id)}">选表监控</button>
          <button class="btn sm" data-act="edit-conn" data-id="${esc(c.id)}">编辑</button>
          <button class="btn sm danger" data-act="del-conn" data-id="${esc(c.id)}">删除</button>
        </td>
      </tr>`).join('');
  }

  function allGroupsForOptions() {
    const out = effectiveGroups([]);
    state.monitors.forEach((m) => {
      if (m.group && out.indexOf(m.group) < 0) out.push(m.group);
    });
    return out;
  }

  function renderGroupDatalist() {
    $('#groupDatalist').innerHTML = allGroupsForOptions()
      .map((g) => `<option value="${esc(g)}"></option>`).join('');
  }

  function updateMonSelectedUI() {
    const total = state.monitors.length;
    const sel = state.monSelected.size;
    $('#monSelectedCount').textContent = `已选 ${sel} 项`;
    const allCb = $('#monSelectAll');
    allCb.checked = total > 0 && sel === total;
    allCb.indeterminate = sel > 0 && sel < total;
  }

  function renderMonitors() {
    const tb = $('#monitorRows');
    $('#monitorEmpty').hidden = state.monitors.length > 0;
    tb.innerHTML = state.monitors.map((m) => `
      <tr>
        <td><input type="checkbox" class="mon-select" data-id="${esc(m.id)}" ${state.monSelected.has(m.id) ? 'checked' : ''}></td>
        <td><b>${esc(m.label || m.table)}</b></td>
        <td>${m.group ? `<span class="group-tag" style="margin:0">${esc(m.group)}</span>` : '<span class="muted">未分组</span>'}</td>
        <td>${esc(connName(m.connectionId))}</td>
        <td class="mono">${esc((m.schema ? m.schema + '.' : '') + m.table)}.${esc(m.column)}</td>
        <td>${m.warnMinutes} 分钟</td>
        <td>${m.timeoutMinutes} 分钟</td>
        <td><input type="checkbox" data-act="toggle-mon" data-id="${esc(m.id)}" ${m.enabled ? 'checked' : ''}></td>
        <td class="actions">
          <button class="btn sm" data-act="edit-mon" data-id="${esc(m.id)}">编辑</button>
          <button class="btn sm danger" data-act="del-mon" data-id="${esc(m.id)}">删除</button>
        </td>
      </tr>`).join('');
    updateMonSelectedUI();
    renderGroupDatalist();
  }

  function renderGroupManageList() {
    const groups = allGroupsForOptions();
    const listEl = $('#groupManageList');
    if (!groups.length) {
      listEl.innerHTML = '<div class="empty small" style="padding:18px 0">还没有自定义分组，可在上方输入名称新建。</div>';
    } else {
      listEl.innerHTML = groups.map((g) => {
        const count = state.monitors.filter((m) => m.group === g).length;
        return `<div class="group-manage-row" data-group="${esc(g)}">
          <input type="text" value="${esc(g)}" maxlength="40" aria-label="分组名称">
          <span class="group-manage-count">${count} 项</span>
          <button class="btn sm" data-gact="rename" data-name="${esc(g)}">重命名</button>
          <button class="btn sm danger" data-gact="delete" data-name="${esc(g)}">删除</button>
        </div>`;
      }).join('');
    }
    const ungrouped = state.monitors.filter((m) => !m.group).length;
    $('#ungroupedInfo').textContent = `另有 ${ungrouped} 个监控项当前为「未分组」。`;
  }

  function renderSettings() {
    $('#intervalInput').value = state.settings.intervalSec || 30;
    $('#queryTimeoutInput').value = state.settings.queryTimeoutSec || 30;
    $('#listenInput').value = state.settings.listen || '';
    $('#passwordInput').value = '';
    $('#passwordStatus').textContent = state.settings.passwordRequired ? '当前：已启用访问口令' : '当前：未设置口令（局域网内可自由访问）';
    renderAlertSettings(state.settings.alert || {});
  }

  function renderAlertSettings(a) {
    $('#alertEnabled').checked = !!a.enabled;
    $('#alertDelay').checked = a.notifyDelay !== false;
    $('#alertTimeout').checked = a.notifyTimeout !== false;
    $('#alertNoData').checked = a.notifyNoData !== false;
    $('#alertError').checked = a.notifyError !== false;
    $('#alertRecovery').checked = a.notifyRecovery !== false;
    $('#alertRepeat').value = (a.repeatMinutes == null) ? 120 : a.repeatMinutes;

    $('#alertWecomKey').value = '';
    $('#alertWecomKey').placeholder = a.wecomConfigured
      ? ('已配置（' + (a.wecomMasked || '****') + '），留空不修改')
      : '例如：693a91f6-xxxx-xxxx-xxxx-xxxxxxxxxxxx';
    $('#alertClearWecom').checked = false;
    $('#alertWecomStatus').textContent = a.wecomConfigured ? '当前：已配置企业微信机器人' : '当前：未配置企业微信机器人';
    $('#alertWecomStatus').className = 'muted';

    $('#alertSmtpHost').value = a.smtpHost || '';
    $('#alertSmtpPort').value = a.smtpPort || 465;
    $('#alertSmtpUser').value = a.smtpUser || '';
    $('#alertSmtpPass').value = '';
    $('#alertSmtpPass').placeholder = a.smtpPasswordConfigured ? '已配置，留空不修改' : 'SMTP 授权码 / 密码';
    $('#alertSmtpFrom').value = a.smtpFrom || '';
    $('#alertSmtpTo').value = a.smtpTo || '';
    $('#alertClearSmtpPass').checked = false;
    $('#alertSmtpInsecure').checked = !!a.smtpInsecureSkipVerify;
    $('#alertEmailStatus').textContent = a.smtpPasswordConfigured ? '当前：已保存 SMTP 口令（以实际发送测试为准）' : '当前：未保存 SMTP 口令';
    $('#alertEmailStatus').className = 'muted';
    $('#alertSaveStatus').textContent = '';
  }

  $('#connRows').addEventListener('click', async (e) => {
    const btn = e.target.closest('button[data-act]');
    if (!btn) return;
    const id = btn.dataset.id;
    const act = btn.dataset.act;
    const conn = state.connections.find((c) => c.id === id);
    if (act === 'test-conn') {
      btn.disabled = true;
      const old = btn.textContent;
      btn.textContent = '测试中…';
      try {
        const r = await api('/api/connections/test', {
          method: 'POST',
          body: JSON.stringify(Object.assign({}, conn, { password: '' })),
        });
        toast(r.message || '连接成功');
      } catch (err) {
        toast('连接失败：' + err.message, true);
      } finally {
        btn.disabled = false;
        btn.textContent = old;
      }
    } else if (act === 'pick-table' && conn) {
      openPicker(conn);
    } else if (act === 'edit-conn' && conn) {
      openConnModal(conn);
    } else if (act === 'del-conn') {
      if (!confirm(`确定删除连接「${conn ? conn.name : ''}」？该连接下的监控项也会一起删除。`)) return;
      try {
        await api('/api/connections/' + encodeURIComponent(id), { method: 'DELETE' });
        toast('已删除');
        loadConfig();
      } catch (err) {
        toast('删除失败：' + err.message, true);
      }
    }
  });

  $('#monitorRows').addEventListener('click', async (e) => {
    const btn = e.target.closest('button[data-act]');
    if (!btn) return;
    const id = btn.dataset.id;
    const act = btn.dataset.act;
    const mon = state.monitors.find((m) => m.id === id);
    if (act === 'edit-mon' && mon) {
      $('#monId').value = mon.id;
      $('#monLabel').value = mon.label || mon.table;
      $('#monGroup').value = mon.group || '';
      renderGroupDatalist();
      $('#monWarn').value = mon.warnMinutes;
      $('#monTimeout').value = mon.timeoutMinutes;
      $('#monEnabled').checked = !!mon.enabled;
      $('#monitorModal').hidden = false;
    } else if (act === 'del-mon') {
      if (!confirm(`确定删除监控项「${mon ? (mon.label || mon.table) : ''}」？`)) return;
      try {
        await api('/api/monitors/' + encodeURIComponent(id), { method: 'DELETE' });
        toast('已删除');
        loadConfig();
        loadStatus();
      } catch (err) {
        toast('删除失败：' + err.message, true);
      }
    }
  });

  $('#monitorRows').addEventListener('change', async (e) => {
    const selCb = e.target.closest('input.mon-select');
    if (selCb) {
      if (selCb.checked) state.monSelected.add(selCb.dataset.id);
      else state.monSelected.delete(selCb.dataset.id);
      updateMonSelectedUI();
      return;
    }
    const cb = e.target.closest('input[data-act="toggle-mon"]');
    if (!cb) return;
    try {
      await api('/api/monitors/' + encodeURIComponent(cb.dataset.id), {
        method: 'PUT',
        body: JSON.stringify({ enabled: cb.checked }),
      });
      toast(cb.checked ? '已启用' : '已停用');
      loadConfig();
      loadStatus();
    } catch (err) {
      cb.checked = !cb.checked;
      toast('操作失败：' + err.message, true);
    }
  });

  $('#monSelectAll').addEventListener('change', (e) => {
    state.monSelected.clear();
    if (e.target.checked) state.monitors.forEach((m) => state.monSelected.add(m.id));
    renderMonitors();
  });

  $('#btnBatchGroup').addEventListener('click', async () => {
    const ids = Array.from(state.monSelected);
    if (!ids.length) { toast('请先勾选要设置的监控项', true); return; }
    const group = $('#batchGroupInput').value.trim();
    const btn = $('#btnBatchGroup');
    btn.disabled = true;
    try {
      const r = await api('/api/monitors/batch-group', {
        method: 'POST',
        body: JSON.stringify({ ids: ids, group: group }),
      });
      state.monSelected.clear();
      $('#batchGroupInput').value = '';
      toast(group ? `已为 ${r.updated} 项设置分组「${group}」` : `已将 ${r.updated} 项移回未分组`);
      await loadConfig();
      loadStatus();
    } catch (err) {
      toast('批量设置失败：' + err.message, true);
    } finally {
      btn.disabled = false;
    }
  });

  $('#btnManageGroups').addEventListener('click', async () => {
    renderGroupManageList();
    $('#groupModal').hidden = false;
    await loadConfig();
    if (!$('#groupModal').hidden) renderGroupManageList();
  });

  async function addGroupFromInput() {
    const input = $('#newGroupName');
    const name = input.value.trim();
    if (!name) { toast('请输入分组名称', true); return; }
    try {
      await api('/api/groups', { method: 'POST', body: JSON.stringify({ name: name }) });
      input.value = '';
      await loadConfig();
      renderGroupManageList();
      loadStatus();
      toast('已添加分组「' + name + '」');
    } catch (err) {
      toast('新建分组失败：' + err.message, true);
    }
  }
  $('#btnAddGroup').addEventListener('click', addGroupFromInput);
  $('#newGroupName').addEventListener('keydown', (e) => { if (e.key === 'Enter') addGroupFromInput(); });

  $('#groupManageList').addEventListener('click', async (e) => {
    const btn = e.target.closest('button[data-gact]');
    if (!btn) return;
    const oldName = btn.dataset.name;
    const row = btn.closest('.group-manage-row');
    const act = btn.dataset.gact;
    if (act === 'rename') {
      const newName = $('input', row).value.trim();
      if (!newName) { toast('分组名称不能为空', true); return; }
      if (newName === oldName) { toast('名称未变化'); return; }
      try {
        await api('/api/groups/' + encodeURIComponent(oldName), { method: 'PUT', body: JSON.stringify({ name: newName }) });
        toast('已重命名为「' + newName + '」');
      } catch (err) {
        toast('重命名失败：' + err.message, true);
        return;
      }
    } else if (act === 'delete') {
      const count = state.monitors.filter((m) => m.group === oldName).length;
      if (!confirm(`确定删除分组「${oldName}」？组内 ${count} 个监控项会移到「未分组」，监控项本身保留。`)) return;
      try {
        await api('/api/groups/' + encodeURIComponent(oldName), { method: 'DELETE' });
        if (state.groupFilter === oldName) {
          state.groupFilter = 'all';
          try { sessionStorage.setItem('fh_groupFilter', 'all'); } catch (err) { /* ignore */ }
        }
        toast('已删除分组「' + oldName + '」');
      } catch (err) {
        toast('删除失败：' + err.message, true);
        return;
      }
    }
    await loadConfig();
    loadStatus();
    renderGroupManageList();
  });

  $('#btnSaveMonitor').addEventListener('click', async () => {
    const id = $('#monId').value;
    const body = {
      label: $('#monLabel').value.trim(),
      group: $('#monGroup').value.trim(),
      warnMinutes: Number($('#monWarn').value),
      timeoutMinutes: Number($('#monTimeout').value),
      enabled: $('#monEnabled').checked,
    };
    if (!(body.warnMinutes > 0) || !(body.timeoutMinutes > 0)) {
      toast('阈值必须大于 0', true);
      return;
    }
    if (body.timeoutMinutes < body.warnMinutes) {
      toast('超时阈值不能小于延迟阈值', true);
      return;
    }
    try {
      await api('/api/monitors/' + encodeURIComponent(id), { method: 'PUT', body: JSON.stringify(body) });
      $('#monitorModal').hidden = true;
      toast('已保存');
      loadConfig();
      loadStatus();
    } catch (err) {
      toast('保存失败：' + err.message, true);
    }
  });

  $('#btnSaveInterval').addEventListener('click', async () => {
    const sec = Number($('#intervalInput').value);
    const timeoutSec = Number($('#queryTimeoutInput').value);
    const listen = $('#listenInput').value.trim();
    const password = $('#passwordInput').value;
    if (!(sec >= 5)) { toast('间隔不能小于 5 秒', true); return; }
    if (!(timeoutSec >= 5)) { toast('查询超时不能小于 5 秒', true); return; }
    if (listen && !/^[^:\s]+:\d+$/.test(listen)) { toast('监听地址格式应为 IP:端口，例如 0.0.0.0:17080', true); return; }
    try {
      state.settings = await api('/api/settings', {
        method: 'PUT',
        body: JSON.stringify({ intervalSec: sec, queryTimeoutSec: timeoutSec, listen, password }),
      });
      renderSettings();
      toast('已保存' + (password ? '，访问口令已更新' : ''));
    } catch (err) {
      toast('保存失败：' + err.message, true);
    }
  });

  $('#btnClearPassword').addEventListener('click', async () => {
    if (!state.settings.passwordRequired) { toast('当前未设置口令'); return; }
    if (!confirm('确定清除访问口令？清除后局域网内任何人都可直接打开页面。')) return;
    try {
      state.settings = await api('/api/settings', {
        method: 'PUT',
        body: JSON.stringify({ intervalSec: state.settings.intervalSec, queryTimeoutSec: state.settings.queryTimeoutSec, clearPassword: true }),
      });
      renderSettings();
      toast('访问口令已清除');
    } catch (err) {
      toast('操作失败：' + err.message, true);
    }
  });

  $('#btnSaveAlert').addEventListener('click', async () => {
    const repeatRaw = String($('#alertRepeat').value).trim();
    const repeat = repeatRaw === '' ? 0 : Number(repeatRaw);
    if (!(repeat >= 0) || isNaN(repeat)) { toast('重复提醒间隔不能小于 0', true); return; }
    const port = Number($('#alertSmtpPort').value) || 465;
    const alert = {
      enabled: $('#alertEnabled').checked,
      wecomKey: $('#alertWecomKey').value.trim(),
      clearWeComKey: $('#alertClearWecom').checked,
      smtpHost: $('#alertSmtpHost').value.trim(),
      smtpPort: port,
      smtpUser: $('#alertSmtpUser').value.trim(),
      smtpPassword: $('#alertSmtpPass').value,
      clearSmtpPassword: $('#alertClearSmtpPass').checked,
      smtpFrom: $('#alertSmtpFrom').value.trim(),
      smtpTo: $('#alertSmtpTo').value.trim(),
      smtpInsecureSkipVerify: $('#alertSmtpInsecure').checked,
      notifyDelay: $('#alertDelay').checked,
      notifyTimeout: $('#alertTimeout').checked,
      notifyNoData: $('#alertNoData').checked,
      notifyError: $('#alertError').checked,
      notifyRecovery: $('#alertRecovery').checked,
      repeatMinutes: repeat,
    };
    const prev = state.settings || {};
    try {
      state.settings = await api('/api/settings', {
        method: 'PUT',
        body: JSON.stringify({ intervalSec: prev.intervalSec, queryTimeoutSec: prev.queryTimeoutSec, alert }),
      });
      renderSettings();
      const st = $('#alertSaveStatus');
      st.textContent = '已保存，立即生效';
      st.className = 'hint-ok';
      toast('告警配置已保存');
    } catch (err) {
      toast('保存失败：' + err.message, true);
    }
  });

  async function testAlert(channel, btn, statusEl) {
    btn.disabled = true;
    statusEl.textContent = '发送中…';
    statusEl.className = 'muted';
    try {
      const r = await api('/api/alerts/test', { method: 'POST', body: JSON.stringify({ channel }) });
      statusEl.textContent = r.message || '测试消息已发送';
      statusEl.className = 'hint-ok';
    } catch (err) {
      statusEl.textContent = '发送失败：' + err.message;
      statusEl.className = 'hint-err';
    } finally {
      btn.disabled = false;
    }
  }

  $('#btnTestWecom').addEventListener('click', (e) => testAlert('wecom', e.currentTarget, $('#alertWecomStatus')));
  $('#btnTestEmail').addEventListener('click', (e) => testAlert('email', e.currentTarget, $('#alertEmailStatus')));

  /* ---------- 连接弹窗 ---------- */
  function openConnModal(conn) {
    $('#connModalTitle').textContent = conn ? '编辑连接' : '新增连接';
    $('#connId').value = conn ? conn.id : '';
    $('#connName').value = conn ? conn.name : '';
    $('#connType').value = conn ? conn.type : 'mysql';
    $('#connHost').value = conn ? conn.host : '';
    $('#connPort').value = conn ? conn.port : DEFAULT_PORTS.mysql;
    $('#connDatabase').value = conn ? conn.database : '';
    $('#connUsername').value = conn ? conn.username : '';
    $('#connPassword').value = '';
    $('#connPassword').placeholder = conn ? '留空表示不修改密码' : '请输入密码';
    $('#connMaxConns').value = conn ? (conn.maxConns || 1) : 1;
    $('#connMaxIdle').value = conn ? (conn.maxIdle ?? conn.maxConns ?? 1) : 1;
    $('#connLifeSec').value = conn ? (conn.connLifeSec || 300) : 300;
    $('#connIdleSec').value = conn ? (conn.connIdleSec || 120) : 120;
    const tip = $('#connTip');
    tip.textContent = '';
    tip.className = 'modal-tip muted';
    $('#connModal').hidden = false;
  }

  $('#connType').addEventListener('change', () => {
    const t = $('#connType').value;
    const portEl = $('#connPort');
    const cur = Number(portEl.value);
    const defaults = Object.values(DEFAULT_PORTS);
    if (!cur || defaults.includes(cur)) portEl.value = DEFAULT_PORTS[t];
  });

  $('#btnAddConn').addEventListener('click', () => openConnModal(null));

  function collectConnForm() {
    const maxConns = Number($('#connMaxConns').value) || 1;
    const idleRaw = $('#connMaxIdle').value;
    return {
      id: $('#connId').value,
      name: $('#connName').value.trim(),
      type: $('#connType').value,
      host: $('#connHost').value.trim(),
      port: Number($('#connPort').value) || 0,
      database: $('#connDatabase').value.trim(),
      username: $('#connUsername').value.trim(),
      password: $('#connPassword').value,
      maxConns,
      maxIdle: idleRaw === '' ? maxConns : Number(idleRaw),
      connLifeSec: Number($('#connLifeSec').value) || 300,
      connIdleSec: Number($('#connIdleSec').value) || 120,
    };
  }

  $('#btnTestConn').addEventListener('click', async (ev) => {
    const btn = ev.currentTarget;
    const tip = $('#connTip');
    const body = collectConnForm();
    if (!body.host || !body.database || !body.username) {
      tip.textContent = '请先填写主机、数据库名和用户名';
      tip.className = 'modal-tip err';
      return;
    }
    btn.disabled = true;
    tip.textContent = '正在连接…';
    tip.className = 'modal-tip muted';
    try {
      const r = await api('/api/connections/test', { method: 'POST', body: JSON.stringify(body) });
      tip.textContent = r.message || '连接成功';
      tip.className = 'modal-tip ok';
    } catch (err) {
      tip.textContent = '连接失败：' + err.message;
      tip.className = 'modal-tip err';
    } finally {
      btn.disabled = false;
    }
  });

  $('#btnSaveConn').addEventListener('click', async () => {
    const body = collectConnForm();
    if (!body.host || !body.database || !body.username) {
      toast('主机、数据库名、用户名不能为空', true);
      return;
    }
    if (!body.id && !body.password) {
      toast('请输入密码', true);
      return;
    }
    try {
      await api('/api/connections', { method: 'POST', body: JSON.stringify(body) });
      $('#connModal').hidden = true;
      toast('已保存');
      loadConfig();
    } catch (err) {
      toast('保存失败：' + err.message, true);
    }
  });

  /* ---------- 选表弹窗 ---------- */
  async function openPicker(conn) {
    state.picker = { connId: conn.id, connName: conn.name, connType: conn.type, tables: [], activeIdx: -1, columns: [] };
    $('#tableModalTitle').textContent = `选择监控表 · ${conn.name}`;
    $('#tableSearch').value = '';
    $('#tableList').innerHTML = '<div class="empty small">加载表列表…</div>';
    $('#columnPanel').innerHTML = '<div class="empty small">左侧选择一张表，查看它的时间列</div>';
    $('#tableModal').hidden = false;
    try {
      const r = await api('/api/connections/' + encodeURIComponent(conn.id) + '/tables');
      state.picker.tables = r.tables || [];
      renderTableList();
    } catch (err) {
      $('#tableList').innerHTML = `<div class="empty small">加载失败：${esc(err.message)}</div>`;
    }
  }

  function tableDisplayName(schema, table) {
    // MySQL 的 schema 就是库名，列表里只显示表名避免重复
    return (schema && state.picker.connType !== 'mysql') ? schema + '.' + table : table;
  }

  function renderTableList() {
    const q = $('#tableSearch').value.trim().toLowerCase();
    const rows = [];
    state.picker.tables.forEach((t, idx) => {
      const full = tableDisplayName(t.schema, t.table);
      if (!q || full.toLowerCase().includes(q)) rows.push({ idx, t, full });
    });
    if (!rows.length) {
      $('#tableList').innerHTML = '<div class="empty small">没有匹配的表</div>';
      return;
    }
    $('#tableList').innerHTML = rows.map((r) =>
      `<div class="table-item${r.idx === state.picker.activeIdx ? ' active' : ''}" data-idx="${r.idx}">${esc(r.full)}</div>`
    ).join('');
  }

  $('#tableSearch').addEventListener('input', renderTableList);

  $('#tableList').addEventListener('click', async (e) => {
    const item = e.target.closest('.table-item');
    if (!item) return;
    const idx = Number(item.dataset.idx);
    const picked = state.picker.tables[idx];
    if (!picked) return;
    state.picker.activeIdx = idx;
    renderTableList();
    const schema = picked.schema || '';
    const table = picked.table;
    const panel = $('#columnPanel');
    panel.innerHTML = '<div class="empty small">加载时间列…</div>';
    try {
      const r = await api('/api/connections/' + encodeURIComponent(state.picker.connId) +
        '/columns?schema=' + encodeURIComponent(schema) + '&table=' + encodeURIComponent(table));
      state.picker.columns = r.columns || [];
      renderColumnPanel(schema, table);
    } catch (err) {
      panel.innerHTML = `<div class="empty small">加载失败：${esc(err.message)}</div>`;
    }
  });

  function renderColumnPanel(schema, table) {
    const panel = $('#columnPanel');
    const cols = state.picker.columns;
    const full = tableDisplayName(schema, table);
    if (!cols.length) {
      panel.innerHTML = `<div class="empty small"><b>${esc(full)}</b><br>没有找到日期时间类型的列（datetime / timestamp / date）。</div>`;
      return;
    }
    panel.innerHTML = `
      <div class="mono" style="font-weight:600">${esc(full)}</div>
      <div class="muted" style="margin-top:4px">选择一个时间列作为「最新数据时间」判断依据：</div>
      <div class="col-list">
        ${cols.map((c, i) => `
          <label class="col-item">
            <input type="radio" name="timeCol" value="${esc(c.name)}" ${i === 0 ? 'checked' : ''}>
            <span class="mono">${esc(c.name)}</span>
            <span class="dtype">${esc(c.dataType)}</span>
          </label>`).join('')}
      </div>
      <div class="picker-form">
        <label class="span2">显示名称<input id="pickLabel" value="${esc(table)}"></label>
        <label class="span2">所属分组（选填，可输入新分组）<input id="pickGroup" list="groupDatalist" placeholder="留空为未分组" autocomplete="off"></label>
        <label>延迟阈值（分钟）<input id="pickWarn" type="number" min="1" value="60"></label>
        <label>超时阈值（分钟）<input id="pickTimeout" type="number" min="1" value="120"></label>
      </div>
      <div class="picker-actions">
        <button class="btn primary" id="btnAddMonitor">添加监控</button>
      </div>`;

    $('#btnAddMonitor').addEventListener('click', async () => {
      const sel = $('input[name="timeCol"]:checked', panel);
      if (!sel) { toast('请先选择一个时间列', true); return; }
      const warn = Number($('#pickWarn').value);
      const timeout = Number($('#pickTimeout').value);
      if (!(warn > 0) || !(timeout > 0)) { toast('阈值必须大于 0', true); return; }
      if (timeout < warn) { toast('超时阈值不能小于延迟阈值', true); return; }
      const btn = $('#btnAddMonitor');
      btn.disabled = true;
      btn.textContent = '添加中…';
      try {
        await api('/api/monitors', {
          method: 'POST',
          body: JSON.stringify({
            connectionId: state.picker.connId,
            schema: schema,
            table: table,
            column: sel.value,
            label: $('#pickLabel').value.trim(),
            group: $('#pickGroup').value.trim(),
            warnMinutes: warn,
            timeoutMinutes: timeout,
          }),
        });
        $('#tableModal').hidden = true;
        toast('已添加监控项');
        loadConfig();
        loadStatus();
        setTimeout(() => loadStatus(), 1500);
      } catch (err) {
        btn.disabled = false;
        btn.textContent = '添加监控';
        toast('添加失败：' + err.message, true);
      }
    });
  }

  /* ---------- 弹窗关闭 ---------- */
  $$('[data-close]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const id = btn.dataset.close;
      $('#' + id).hidden = true;
    });
  });
  $$('.modal-mask').forEach((mask) => {
    mask.addEventListener('mousedown', (e) => {
      if (e.target === mask) mask.hidden = true;
    });
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') $$('.modal-mask').forEach((m) => { m.hidden = true; });
  });

  /* ---------- 启动 ---------- */
  // 看板查看无需口令：直接加载状态；只有进入配置页（接口返回 401）时才弹登录框
  loadStatus();
  setInterval(tick, 1000);
  setInterval(() => { if (state.view === 'dashboard') loadStatus(true); }, 10000);
  tick();
  const initView = new URLSearchParams(location.search).get('view');
  if (initView === 'config') switchView('config');
})();