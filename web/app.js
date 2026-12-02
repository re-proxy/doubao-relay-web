'use strict';
/* 豆包中继管理控制台
 *
 * 四个页面共用一份状态快照（/admin/state）：账号、试跑、API 接入、使用记录。
 * 页面各自有独立地址，刷新后会回到同一页；未登录时任何地址都显示登录框。
 * 自动刷新期间有编辑动作时不重绘，避免把正在输入的表单冲掉。
 */
const $ = (id) => document.getElementById(id);
const el = (tag, text, cls) => {
  const x = document.createElement(tag);
  if (text !== undefined) x.textContent = text;
  if (cls) x.className = cls;
  return x;
};

const PAGES = [
  { id: 'accounts', label: '账号', path: '/', desc: '账号池、登录态与调度' },
  { id: 'studio', label: '试生成', path: '/studio', desc: '在本机验证生图与生视频' },
  { id: 'keys', label: 'API 接入', path: '/keys', desc: '客户端密钥与 Base URL' },
  { id: 'usage', label: '使用记录', path: '/usage', desc: '最近 500 次请求' },
];
const PAGE_ALIAS = { '/accounts': '/' };

let S = null;
let sessionVersion = 0;
let interactionDepth = 0;
let uiRevision = 0;
let lastStateUpdate = 0;
let statePollError = '';
let renderedPageData = '';
let noticeTimer;
const accountMore = new Set();
const modelDrafts = new Map();

/* ---------- 基础工具 ---------- */
function currentPage() {
  const p = PAGE_ALIAS[location.pathname] || location.pathname;
  return PAGES.find((x) => x.path === p) || PAGES[0];
}
function endpoint() {
  return location.origin + '/v1';
}
function notice(text, bad) {
  const n = $('notice');
  n.textContent = text;
  n.className = bad ? 'bad' : '';
  n.hidden = false;
  clearTimeout(noticeTimer);
  noticeTimer = setTimeout(() => {
    n.hidden = true;
  }, bad ? 8000 : 5000);
}
function fmt(v) {
  return v === undefined || v === null || v === '' ? '—' : Number(v).toLocaleString();
}
function clock(iso) {
  return iso ? new Date(iso).toLocaleString() : '';
}
function relativeTime(value) {
  if (!value) return '';
  const time = new Date(value);
  if (Number.isNaN(time.getTime())) return '';
  const seconds = (Date.now() - time.getTime()) / 1000;
  if (seconds < 60) return '刚刚';
  if (seconds < 3600) return Math.floor(seconds / 60) + ' 分钟前';
  if (seconds < 86400) return Math.floor(seconds / 3600) + ' 小时前';
  return time.toLocaleDateString();
}
function shortURL(u) {
  try {
    const parsed = new URL(u);
    return parsed.pathname.length > 34
      ? parsed.host + parsed.pathname.slice(0, 24) + '…'
      : parsed.host + parsed.pathname;
  } catch {
    return u;
  }
}

/* ---------- 请求 ---------- */
async function api(path, body, signal) {
  const res = await fetch('/admin/' + path, {
    method: body === undefined ? 'GET' : 'POST',
    headers: body === undefined ? {} : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
    credentials: 'same-origin',
    signal,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    if (res.status === 401) showLogin();
    throw Error(data.error?.message || data.error?.code || '请求失败');
  }
  return data;
}
async function action(fn) {
  interactionDepth++;
  uiRevision++;
  try {
    await fn();
  } catch (e) {
    notice(e.message, true);
  } finally {
    interactionDepth--;
    if (S && !document.hidden) poller.wake();
  }
}
function button(text, fn, cls) {
  const b = el('button', text, cls);
  b.type = 'button';
  b.onclick = () =>
    action(async () => {
      b.disabled = true;
      try {
        await fn();
      } finally {
        b.disabled = false;
      }
    });
  return b;
}
function iconButton(text, label, fn) {
  const b = button(text, fn, 'icon');
  b.title = label;
  b.setAttribute('aria-label', label);
  return b;
}
function link(text, path) {
  const a = el('a', text);
  a.href = path;
  a.onclick = go;
  return a;
}
function go(event) {
  const a = event.currentTarget;
  if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
  event.preventDefault();
  if (a.pathname === location.pathname) {
    render();
    return;
  }
  history.pushState({}, '', a.pathname);
  render();
}

/* ---------- 会话 ---------- */
function showLogin() {
  sessionVersion++;
  poller.stop();
  modelDrafts.clear();
  accountMore.clear();
  S = null;
  lastStateUpdate = 0;
  statePollError = '';
  const p = $('password');
  if (p) p.value = '';
  render();
}
async function refresh() {
  const version = sessionVersion;
  const next = await api('state');
  if (version !== sessionVersion) return;
  S = next;
  lastStateUpdate = Date.now();
  statePollError = '';
  render();
  if (!document.hidden) poller.start();
}

/* ---------- 自动刷新 ---------- */
function canAutoRender() {
  const content = $('content');
  const page = currentPage().id;
  if (interactionDepth) return false;
  if (page === 'studio' && studioBusy) return false;
  if (page === 'keys' && newKeySecret) return false;
  if (page === 'accounts' && accountMore.size) return false;
  if (page === 'studio' && content.contains(document.activeElement)) return false;
  return !Array.from(content.querySelectorAll('input,textarea,select')).some(
    (input) => input === document.activeElement && input.type !== 'checkbox',
  );
}
function pageData(state, page) {
  if (page === 'accounts') return [state.accounts, state.account_mode, state.in_flight, state.max_concurrent];
  if (page === 'studio') return [state.catalogue, state.accounts.length];
  if (page === 'keys') return state.keys;
  return state.usage;
}
async function autoRefresh(signal) {
  if (!S) return;
  const version = sessionVersion;
  const revision = uiRevision;
  const next = await api('state', undefined, signal);
  if (signal.aborted || version !== sessionVersion || revision !== uiRevision || !S) return;
  const page = currentPage().id;
  const changed = renderedPageData !== JSON.stringify(pageData(next, page));
  S = next;
  lastStateUpdate = Date.now();
  statePollError = '';
  if (changed && canAutoRender()) render();
  else renderService();
}
const poller = new ConsolePoller({
  enabled: () => !!S && !document.hidden && !interactionDepth,
  run: autoRefresh,
  onError: (error) => {
    if (S) {
      statePollError = '信息更新失败：' + error.message;
      renderService();
    }
  },
});
document.addEventListener('visibilitychange', () => {
  if (document.hidden) poller.stop();
  else if (S) poller.wake();
});
window.addEventListener('online', () => S && !document.hidden && poller.wake());
window.addEventListener('pagehide', () => poller.stop());
window.addEventListener('pageshow', () => S && !document.hidden && poller.wake());
window.addEventListener('popstate', render);

/* ---------- 页面骨架 ---------- */
function pageHead(page, extra, actions) {
  const head = el('header', undefined, 'pageHead');
  const title = el('div');
  title.append(el('h1', page.label), el('p', page.desc + (extra ? ' · ' + extra : '')));
  const box = el('div', undefined, 'pageActions');
  for (const a of actions) box.append(a);
  head.append(title, box);
  return head;
}
function emptyBox(title, text, steps) {
  const box = el('section', undefined, 'empty');
  box.append(el('h2', title), el('p', text));
  if (steps) {
    const ol = el('ol');
    for (const s of steps) ol.append(el('li', s));
    box.append(ol);
  }
  return box;
}
function fact(label, value, note, cls) {
  const d = el('div');
  const dd = el('dd', value, cls);
  d.append(el('dt', label), dd);
  if (note) d.append(el('p', note, 'factNote'));
  return d;
}

function renderNav() {
  const nav = $('nav');
  nav.replaceChildren();
  const page = currentPage();
  for (const p of PAGES) {
    const a = link(p.label, p.path);
    if (p.id === page.id) a.className = 'on';
    nav.append(a);
  }
}

function renderService() {
  const box = $('service');
  box.replaceChildren();
  if (!S) return;
  const enabled = S.accounts.filter((a) => a.enabled);
  const live = enabled.length > 0;
  const row = el('div', 'liveRow' + (live ? '' : ' off'));
  row.append(el('span', undefined, 'dot'), el('strong', live ? '正在转发' : '没有可用账号'));
  box.append(row);

  const dl = el('dl', undefined, 'svc');
  const add = (label, value) => {
    const d = el('div');
    d.append(el('dt', label), el('dd', String(value)));
    dl.append(d);
  };
  add('启用账号', enabled.length + ' / ' + S.accounts.length);
  add('进行中', S.in_flight || 0);
  add('并发上限', S.max_concurrent || '—');
  add('调度', S.account_mode === 'balance' ? '负载均衡' : '耗尽后切换');
  box.append(dl);

  if (statePollError) box.append(el('p', statePollError, 'svcHint warnText'));
  else if (lastStateUpdate) box.append(el('p', '更新于 ' + new Date(lastStateUpdate).toLocaleTimeString(), 'svcHint'));
  if (S.cdp_enabled) box.append(el('p', 'CDP 调试浏览器已启用', 'svcHint'));
}

/* ---------- 登录 ---------- */
function renderLogin() {
  $('login').hidden = false;
  $('content').hidden = true;
  $('logout').hidden = true;
  $('nav').replaceChildren();
  $('service').replaceChildren();
}
function renderApp() {
  $('login').hidden = true;
  $('content').hidden = false;
  $('logout').hidden = false;
  renderNav();
  renderService();
  const page = currentPage();
  document.title = page.label + ' · 豆包中继';
  const content = $('content');
  content.replaceChildren();
  if (page.id === 'accounts') content.append(accountsPage(page));
  else if (page.id === 'studio') content.append(studioPage(page));
  else if (page.id === 'keys') content.append(keysPage(page));
  else content.append(usagePage(page));
  renderedPageData = JSON.stringify(pageData(S, page.id));
  $('footerURL').textContent = location.origin;
}

function render() {
  if (!S) {
    renderLogin();
    return;
  }
  renderApp();
}

/* ---------- 账号页 ---------- */
const ACCOUNT_MODES = [
  {
    id: 'failover',
    label: '耗尽后切换',
    hint: '按下方顺序优先使用第一个账号；它额度耗尽、登录态失效或被限流时自动切到下一个。恢复后回到队首。',
  },
  {
    id: 'balance',
    label: '负载均衡',
    hint: '每次请求在全部启用账号间轮流分发，适合把并发摊到多个账号上。',
  },
];
function poolMode() {
  return S && S.account_mode === 'balance' ? 'balance' : 'failover';
}
function isCooling(a) {
  return !!a.cooling_until && new Date(a.cooling_until).getTime() > Date.now();
}
function enabledAccounts(s) {
  return s.accounts.filter((a) => a.enabled);
}
function dispatchState(s) {
  const mode = poolMode();
  const enabled = enabledAccounts(s);
  const healthy = enabled.filter((a) => !a.exhausted && !isCooling(a));
  return {
    mode,
    enabled,
    healthy,
    cooling: enabled.filter(isCooling).length,
    drained: enabled.filter((a) => a.exhausted).length,
    current: mode === 'failover' ? healthy[0] || enabled[0] || null : null,
  };
}
function dispatchPanel(s) {
  const state = dispatchState(s);
  const box = el('section', undefined, 'panel dispatchPanel');
  const head = el('div', undefined, 'panelHead');
  const info = el('div');
  info.append(el('h2', '调度'), el('p', ACCOUNT_MODES.find((i) => i.id === state.mode).hint, 'panelHint'));
  const group = el('div', undefined, 'modeSwitch');
  group.setAttribute('role', 'group');
  group.setAttribute('aria-label', '多账号模式');
  for (const item of ACCOUNT_MODES) {
    const b = el('button', item.label);
    b.type = 'button';
    b.title = item.hint;
    b.setAttribute('aria-pressed', String(item.id === state.mode));
    if (item.id === state.mode) b.className = 'on';
    b.onclick = () =>
      action(async () => {
        if (poolMode() === item.id) return;
        await api('account-mode', { mode: item.id });
        await refresh();
        notice('已切换为「' + item.label + '」');
      });
    group.append(b);
  }
  head.append(info, group);

  const stats = el('dl', undefined, 'dispatchStats');
  const add = (label, value) => {
    const d = el('div');
    d.append(el('dt', label), el('dd', String(value)));
    stats.append(d);
  };
  add(state.mode === 'failover' ? '当前接管' : '账号池', state.mode === 'failover' ? (state.current ? state.current.name : '—') : state.enabled.length + ' 个启用');
  add('健康', state.healthy.length);
  add('冷却', state.cooling);
  add('耗尽', state.drained);
  add('进行中', s.in_flight || 0);
  box.append(head, stats);

  let note = '';
  if (!state.enabled.length) note = '没有启用的账号，所有请求会返回 503 no_enabled_account。';
  else if (state.enabled.length === 1) note = '只启用了一个账号，两种模式暂时没有区别；再启用一个账号才会接管或分流。';
  else if (!state.healthy.length) note = state.cooling ? '所有账号正在限流冷却，新请求仍会使用其中一个，不会排队等待。' : '所有启用账号都标记为耗尽，请求仍会按顺序尝试并返回账号自身的错误。';
  else if (state.drained) note = '已耗尽的账号排在最后兜底，恢复额度或点「恢复调度」后回到轮转。';
  if (note) box.append(el('p', note, 'panelNote'));

  if (state.drained) {
    const actions = el('div', undefined, 'panelActions');
    actions.append(
      button('清除 ' + state.drained + ' 个耗尽标记', async () => {
        if (!confirm('清除这 ' + state.drained + ' 个账号的「耗尽」标记？它们会立即重新参与转发，若仍无额度会被再次标记。')) return;
        const r = await api('account', { action: 'recover-all' });
        await refresh();
        notice('已恢复 ' + r.recovered + ' 个账号');
      }, 'ghost'),
    );
    box.append(actions);
  }
  return box;
}

function accountsPage(page) {
  const s = S;
  const root = el('div', undefined, 'page');
  root.append(
    pageHead(page, s.accounts.length + ' 个账号 · ' + enabledAccounts(s).length + ' 个启用', [
      button('刷新', refresh),
      button('＋ 添加账号', () => {
        document.querySelector('.cookiePanel textarea')?.focus();
        document.querySelector('.cookiePanel')?.scrollIntoView({ behavior: 'smooth', block: 'center' });
      }, 'primary'),
    ]),
  );
  if (!s.accounts.length) {
    root.append(
      emptyBox('还没有账号', '添加一个豆包登录态，这条中继才开始转发请求。', [
        '在浏览器登录 https://www.doubao.com ，保持同一个窗口打开',
        '开发者工具 → Application → Cookies → https://www.doubao.com',
        '复制包含 sessionid、ttwid、passport_csrf_token 的整段 Cookie',
        '粘贴到下方「添加账号」，保存后会自动验证登录态',
      ]),
    );
  } else {
    root.append(dispatchPanel(s));
    root.append(accountsSection(s));
  }
  root.append(cookiePanel());
  return root;
}

function accountsSection(s) {
  const section = el('section', undefined, 'sectionBlock');
  const head = el('div', undefined, 'sectionHead');
  head.append(el('h2', '账号'), el('span', s.accounts.length + ' 个 · ' + enabledAccounts(s).length + ' 个启用', 'sectionMeta'));
  const grid = el('div', undefined, 'accountGrid');
  s.accounts.forEach((a, i) => grid.append(accountCard(a, s, i)));
  section.append(head, grid);
  return section;
}

function accountCard(a, s, index) {
  const failover = poolMode() === 'failover';
  const cooling = isCooling(a);
  const enabledCount = enabledAccounts(s).length;
  const card = el('article', undefined, 'accountCard' + (a.enabled ? '' : ' off'));
  const head = el('div', undefined, 'accountHead');
  const identity = el('div', undefined, 'identity');
  const avatar = el('span', (a.nickname || a.name).slice(0, 1).toUpperCase(), 'avatar');
  const title = el('div');
  title.append(el('strong', a.name), el('small', a.source === 'cookie' ? '豆包网页登录态' : '豆包账号'));
  identity.append(avatar, title);

  const badges = el('div', undefined, 'accountBadges');
  if (a.exhausted) {
    badges.append(el('span', a.exhaust_reason === 'session_missing' ? '登录态失效' : '额度耗尽', 'pill bad'));
  } else if (cooling) {
    const badge = el('span', '限流冷却', 'pill warn');
    badge.title = '上游限流，' + new Date(a.cooling_until).toLocaleTimeString() + ' 后重新参与轮转';
    badges.append(badge);
  }
  badges.append(el('span', a.enabled ? '已启用' : '未启用', a.enabled ? 'pill active' : 'pill'));
  head.append(identity, badges);
  card.append(head);

  if (failover && s.accounts.length > 1) {
    const bar = el('div', undefined, 'priorityBar');
    bar.append(el('span', '优先级 ' + (index + 1), 'priorityIndex'));
    if (index > 0) {
      bar.append(
        iconButton('↑', '提升 ' + a.name + ' 的优先级', async () => {
          await api('account', { id: a.id, action: 'move', delta: -1 });
          await refresh();
        }),
        iconButton('⇤', '设为队首', async () => {
          await api('account', { id: a.id, action: 'top' });
          await refresh();
          notice(a.name + ' 已设为队首');
        }),
      );
    }
    if (index < s.accounts.length - 1) {
      bar.append(
        iconButton('↓', '降低 ' + a.name + ' 的优先级', async () => {
          await api('account', { id: a.id, action: 'move', delta: 1 });
          await refresh();
        }),
      );
    }
    card.append(bar);
  }

  const facts = el('dl', undefined, 'facts');
  facts.append(
    fact(
      '登录态',
      a.check ? (a.check.ok ? '有效' : '验证失败') : '尚未验证',
      a.check ? (a.check.ok ? clock(a.check.checked_at) : a.check.error) : '点「验证登录态」读取账号身份',
      a.check && a.check.ok ? 'green' : a.check ? 'warnText' : '',
    ),
    fact('Cookie', a.cookie_count + ' 条', a.has_full_cookie ? '包含完整浏览器 Cookie' : '只有 sessionid，建议重新导入完整 Cookie', a.has_full_cookie ? '' : 'warnText'),
    fact('账号 ID', a.user_id || '—', a.session_tail ? 'sessionid 尾号 ' + a.session_tail : '尚未读取'),
    fact('进行中', String(a.busy || 0), '并发上限 ' + (s.max_concurrent || '—'), a.busy ? 'green' : ''),
  );
  card.append(facts);

  const failure = a.last_failure;
  const recent = failure && failure.at && Date.now() - new Date(failure.at).getTime() < 30 * 60 * 1000;
  if (failure && (a.exhausted || cooling || recent)) {
    const line = el('p', undefined, 'failureLine');
    line.append(
      el('span', '上次上游失败'),
      el('code', (failure.kind ? failure.kind + ' ' : '') + (failure.code ? 'code ' + failure.code : '上游拒绝')),
      el('small', [relativeTime(failure.at), failure.message].filter(Boolean).join(' · ')),
    );
    card.append(line);
  }

  const primary = el('div', undefined, 'cardActions');
  primary.append(
    button(a.enabled ? '停用' : '启用', async () => {
      if (a.enabled && enabledCount === 1 && !confirm('这是唯一启用的账号，停用后所有请求会返回 503 no_enabled_account。仍要停用？')) return;
      await api('account', { id: a.id, action: a.enabled ? 'disable' : 'enable' });
      await refresh();
      notice((a.enabled ? '已停用 ' : '已启用 ') + a.name);
    }, a.enabled ? '' : 'primary'),
  );
  if (a.exhausted) {
    primary.append(
      button('恢复调度', async () => {
        await api('account', { id: a.id, action: 'recover' });
        await refresh();
        notice('已让 ' + a.name + ' 重新参与转发');
      }, 'primary'),
    );
  }
  primary.append(
    button('验证登录态', async () => {
      const r = await api('account/check', { id: a.id });
      notice(r.ok ? '登录态有效' : '验证失败：' + (r.check?.error || '未知原因'), !r.ok);
      await refresh();
    }),
  );

  const more = el('div', undefined, 'cardActions moreActions');
  more.hidden = !accountMore.has(a.id);
  more.append(
    button('重命名', async () => {
      const name = prompt('账号名称', a.name);
      if (name) {
        await api('account', { id: a.id, action: 'rename', name });
        await refresh();
      }
    }),
  );
  const remove = button('删除', async () => {
    if (!confirm('删除「' + a.name + '」的加密登录态？删除后需要重新导入 Cookie，无法恢复。')) return;
    await api('account', { id: a.id, action: 'delete' });
    await refresh();
    notice('已删除 ' + a.name);
  }, 'danger');
  remove.disabled = (s.in_flight || 0) > 0;
  remove.title = remove.disabled ? '有请求进行中，完成后才能删除账号' : '删除后该账号的登录状态不可恢复';
  more.append(remove);

  const toggle = el('button', more.hidden ? '更多操作 ▾' : '收起操作 ▴', 'ghost');
  toggle.type = 'button';
  toggle.setAttribute('aria-expanded', String(!more.hidden));
  toggle.onclick = () => {
    more.hidden = !more.hidden;
    if (more.hidden) accountMore.delete(a.id);
    else accountMore.add(a.id);
    toggle.textContent = more.hidden ? '更多操作 ▾' : '收起操作 ▴';
    toggle.setAttribute('aria-expanded', String(!more.hidden));
  };
  primary.append(toggle);
  card.append(primary, more);
  return card;
}

function cookiePanel() {
  const box = el('section', undefined, 'panel cookiePanel');
  const head = el('div', undefined, 'panelHead');
  const info = el('div');
  info.append(
    el('h2', '添加账号'),
    el('p', '推荐用「从浏览器导入」：中继直接读取你已登录豆包的 Chrome/Edge，不用手动翻 DevTools 找 Cookie。凭据以 AES-GCM 加密保存，不会回显。', 'panelHint'),
  );
  head.append(info);
  box.append(head);
  box.append(loginBrowserPanel());

  const details = el('details', undefined, 'manualPanel');
  const summary = el('summary', '手动粘贴 Cookie（备用）');
  details.append(summary);
  details.append(
    el('p', '只在无法使用调试浏览器时才用它。只有 sessionid 时豆包会判定为异常客户端，更容易触发 shark 风控。', 'fine'),
  );

  const form = el('form', undefined, 'form');
  const labelCookie = el('label', '完整 Cookie');
  const cookie = el('textarea');
  cookie.placeholder = 'sessionid=...; sessionid_ss=...; ttwid=...; passport_csrf_token=...';
  cookie.required = true;
  cookie.spellcheck = false;
  cookie.autocomplete = 'off';
  labelCookie.append(cookie);

  const row = el('div', undefined, 'formRow');
  const labelName = el('label', '账号名称（可选）');
  const name = el('input');
  name.placeholder = '例如：个人豆包账号';
  name.maxLength = 60;
  labelName.append(name);
  row.append(labelName);

  const actions = el('div', undefined, 'actions');
  const submit = el('button', '验证并保存', 'primary');
  submit.type = 'submit';
  actions.append(submit);
  form.append(labelCookie, row, actions);
  form.onsubmit = (e) => {
    e.preventDefault();
    action(async () => {
      submit.disabled = true;
      try {
        const r = await api('session', { cookie: cookie.value, name: name.value });
        cookie.value = '';
        name.value = '';
        await refresh();
        if (r.check && r.check.ok) notice(r.replaced ? '已更新该账号的登录态' : '账号已保存，登录态有效');
        else notice('账号已保存，但登录态验证未通过：' + (r.check?.error || '未知原因'), true);
      } finally {
        submit.disabled = false;
      }
    });
  };
  details.append(form);
  box.append(details);
  return box;
}

/* 容器内浏览器登录：直接在这个页面里显示并操作容器中的 Chromium */
let loginBrowserTimer = null;

function stopLoginBrowserPolling() {
  if (loginBrowserTimer) {
    clearTimeout(loginBrowserTimer);
    loginBrowserTimer = null;
  }
}

function loginBrowserPanel() {
  const box = el('div', undefined, 'cdpPanel');
  const intro = el('p', '中继会在容器内启动一个浏览器，直接显示在下方。用豆包 App 扫码即可登录，不用打开开发者工具、也不用手动复制 Cookie。', 'panelHint');
  box.append(intro);

  const row = el('div', undefined, 'cdpRow');
  const status = el('div', undefined, 'cdpStatus');
  status.append(el('span', undefined, 'dot off'), el('span', '浏览器未启动'));
  const actions = el('div', undefined, 'actions');
  const startBtn = el('button', '启动登录浏览器', 'primary');
  startBtn.type = 'button';
  const stopBtn = el('button', '关闭浏览器');
  stopBtn.type = 'button';
  stopBtn.hidden = true;
  actions.append(startBtn, stopBtn);
  row.append(status, actions);
  box.append(row);

  const view = el('div', undefined, 'loginView');
  view.hidden = true;
  const img = el('img');
  img.alt = '容器内豆包登录页';
  img.className = 'loginShot';
  view.append(img);
  const hint = el('p', undefined, 'fine');
  hint.hidden = true;
  box.append(view, hint);

  const actionsRow = el('div', undefined, 'actions loginActions');
  actionsRow.hidden = true;
  const typeField = el('input');
  typeField.placeholder = '选中输入框后在这里输入文字，回车提交';
  typeField.className = 'loginTypeInput';
  const typeBtn = el('button', '输入');
  typeBtn.type = 'button';
  const enterBtn = el('button', '回车');
  enterBtn.type = 'button';
  const backBtn = el('button', '回退');
  backBtn.type = 'button';
  const importBtn = el('button', '我已登录，导入账号', 'primary');
  importBtn.type = 'button';
  importBtn.disabled = true;
  actionsRow.append(typeField, typeBtn, enterBtn, backBtn, importBtn);
  box.append(actionsRow);

  const sendInput = (payload) =>
    action(async () => {
      await api('login-browser/input', payload);
      // One immediate frame so the operator sees the effect of their own action.
      await step();
    });

  typeBtn.onclick = () => {
    const text = typeField.value;
    if (!text) return;
    typeField.value = '';
    sendInput({ action: 'type', text });
  };
  typeField.onkeydown = (e) => {
    if (e.key === 'Enter') {
      e.preventDefault();
      typeBtn.click();
    }
  };
  enterBtn.onclick = () => sendInput({ action: 'key', key: 'Enter' });
  backBtn.onclick = () => sendInput({ action: 'key', key: 'Backspace' });

  importBtn.onclick = () =>
    action(async () => {
      importBtn.disabled = true;
      try {
        const r = await api('login-browser/import', {});
        stopLoginBrowserPolling();
        await refresh();
        if (r.check && r.check.ok) {
          notice('已导入账号「' + (r.check.nickname || '未命名') + '」，' + (r.cookie_count || 0) + ' 条 Cookie');
        } else {
          notice('已保存，但账号验证未通过：' + (r.check?.error || '未知原因'), true);
        }
      } finally {
        importBtn.disabled = false;
      }
    });

  // Clicking the screenshot maps straight onto CSS pixels of the emulated viewport.
  img.onclick = (e) => {
    const rect = img.getBoundingClientRect();
    const x = ((e.clientX - rect.left) / rect.width) * Number(img.dataset.w || 1280);
    const y = ((e.clientY - rect.top) / rect.height) * Number(img.dataset.h || 860);
    sendInput({ action: 'click', x: Math.round(x), y: Math.round(y) });
  };

  const setStatus = (state, text) => {
    status.replaceChildren();
    status.append(el('span', undefined, 'dot' + (state === 'on' ? '' : state === 'warn' ? ' warn' : ' off')), el('span', text));
  };

  async function step() {
    stopLoginBrowserPolling();
    try {
      const f = await api('login-browser/frame');
      if (!f.running) {
        view.hidden = true;
        actionsRow.hidden = true;
        stopBtn.hidden = true;
        importBtn.disabled = true;
        setStatus('off', '浏览器未启动');
        startBtn.disabled = false;
        return;
      }
      startBtn.disabled = true;
      stopBtn.hidden = false;
      view.hidden = !f.image;
      actionsRow.hidden = false;
      stopBtn.hidden = false;
      if (f.image) {
        img.src = f.image;
        img.dataset.w = f.width || 1280;
        img.dataset.h = f.height || 860;
      }
      importBtn.disabled = !f.logged_in;
      if (f.logged_in) {
        setStatus('on', '已检测到登录（' + (f.cookie_count || 0) + ' 条 Cookie）· 点「导入账号」完成');
      } else {
        setStatus('warn', '等待登录 · ' + (f.title || '豆包'));
      }
      if (f.error) {
        hint.hidden = false;
        hint.textContent = f.error;
      } else {
        hint.hidden = true;
      }
      // Keep polling while the view is on screen so the QR code stays usable.
      loginBrowserTimer = setTimeout(step, f.logged_in ? 4000 : 1500);
    } catch (error) {
      setStatus('off', '连接中断：' + error.message);
      loginBrowserTimer = setTimeout(step, 4000);
    }
  }

  startBtn.onclick = () =>
    action(async () => {
      startBtn.disabled = true;
      setStatus('warn', '正在启动容器内浏览器…');
      try {
        await api('login-browser/start', {});
        await step();
      } catch (error) {
        setStatus('off', '启动失败');
        hint.hidden = false;
        hint.textContent = error.message;
      } finally {
        startBtn.disabled = false;
      }
    });

  stopBtn.onclick = () =>
    action(async () => {
      stopLoginBrowserPolling();
      await api('login-browser/stop', {});
      view.hidden = true;
      actionsRow.hidden = true;
      setStatus('off', '浏览器已关闭');
      startBtn.disabled = false;
      stopBtn.hidden = true;
    });

  // Resume polling if this panel is re-rendered while a browser is running.
  Promise.resolve().then(async () => {
    try {
      const f = await api('login-browser/frame');
      if (f.running) await step();
    } catch (error) {
      /* not logged in yet */
    }
    // Never leave a timer attached to a detached DOM node.
    if (loginBrowserTimer && !document.body.contains(img)) stopLoginBrowserPolling();
  });

  return box;
}

/* ---------- 试生成页 ---------- */
let studioKind = 'image';
let studioBusy = false;
let studioResults = [];
let studioRefs = [];

function studioPage(page) {
  const root = el('div', undefined, 'page');
  root.append(pageHead(page, '', []));
  if (!S.accounts.length) {
    root.append(
      emptyBox('还没有账号', '先添加一个豆包登录态，才能在本机验证生成。', ['切换到「账号」页', '粘贴浏览器 Cookie 并保存']),
    );
    return root;
  }

  const tabs = el('div', undefined, 'studioTabs');
  for (const kind of [
    { id: 'image', label: '文生图' },
    { id: 'video', label: '文生视频' },
    { id: 'chat', label: '对话' },
  ]) {
    const b = el('button', kind.label);
    b.type = 'button';
    if (kind.id === studioKind) b.className = 'on';
    b.onclick = () => {
      studioKind = kind.id;
      studioResults = [];
      render();
    };
    tabs.append(b);
  }
  root.append(tabs);

  const panel = el('section', undefined, 'panel');
  const form = el('form', undefined, 'form');
  const labelPrompt = el('label', '提示词');
  const prompt = el('textarea');
  prompt.required = true;
  prompt.rows = 4;
  prompt.placeholder =
    studioKind === 'chat'
      ? '用三句话介绍豆包。'
      : studioKind === 'video'
        ? '一只橘猫在雨夜的霓虹街道上奔跑，电影感镜头。'
        : '一只戴墨镜的橘猫，赛博朋克霓虹，电影感。';
  labelPrompt.append(prompt);

  const row = el('div', undefined, 'formRow');
  const specs = S.catalogue.filter((m) => m.kind === studioKind);
  let modelSelect = null;
  let ratioSelect = null;
  let durationSelect = null;
  if (studioKind !== 'chat') {
    const labelModel = el('label', '模型');
    modelSelect = el('select');
    const preferred = S.default_models?.[studioKind];
    for (const m of specs) {
      const o = el('option', m.label);
      o.value = m.id;
      // Default to the documented model rather than whichever sorts first.
      if (m.id === preferred) o.selected = true;
      modelSelect.append(o);
    }
    labelModel.append(modelSelect);
    row.append(labelModel);

    const labelRatio = el('label', '比例');
    ratioSelect = el('select');
    const specsByModel = new Map(specs.map((m) => [m.id, m]));
    const fillRatios = () => {
      const spec = specsByModel.get(modelSelect.value) || specs[0];
      ratioSelect.replaceChildren();
      for (const r of spec?.ratios || ['1:1']) {
        const o = el('option', r);
        o.value = r;
        ratioSelect.append(o);
      }
    };
    fillRatios();
    modelSelect.onchange = fillRatios;
    labelRatio.append(ratioSelect);
    row.append(labelRatio);

    if (studioKind === 'video') {
      const labelDuration = el('label', '时长（秒）');
      durationSelect = el('select');
      for (const d of specs[0]?.durations || [5, 10]) {
        const o = el('option', String(d));
        o.value = String(d);
        durationSelect.append(o);
      }
      labelDuration.append(durationSelect);
      row.append(labelDuration);
    }
  }
  form.append(labelPrompt, row);

  if (studioKind === 'image') {
    const labelRefs = el('label', '参考图（可选，最多 6 张）');
    const file = el('input');
    file.type = 'file';
    file.accept = 'image/*';
    file.multiple = true;
    file.onchange = async () => {
      const files = Array.from(file.files || []).slice(0, 6);
      studioRefs = [];
      for (const f of files) studioRefs.push(await readAsDataURL(f));
      renderRefStrip(strip);
    };
    labelRefs.append(file);
    const strip = el('div', undefined, 'refStrip');
    form.append(labelRefs, strip);
    if (studioRefs.length) renderRefStrip(strip);
  }

  const actions = el('div', undefined, 'actions');
  const submit = el('button', studioBusy ? '生成中…' : '开始生成', 'primary');
  submit.type = 'submit';
  submit.disabled = studioBusy;
  actions.append(submit);
  form.append(actions);
  form.onsubmit = (e) => {
    e.preventDefault();
    runStudio({
      kind: studioKind,
      prompt: prompt.value,
      model: modelSelect?.value || '',
      ratio: ratioSelect?.value || '',
      duration: Number(durationSelect?.value || 10),
      images: studioKind === 'image' ? studioRefs.slice() : [],
    });
  };
  panel.append(form);
  if (studioBusy) {
    const busy = el('p', undefined, 'busyLine');
    busy.append(el('span', undefined, 'spinner'), el('span', studioKind === 'video' ? '视频生成通常要几分钟，请保持页面打开…' : '正在向上游提交…'));
    panel.append(busy);
  }
  if (studioResults.length) panel.append(renderStudioResults());
  root.append(panel);
  return root;
}

function renderRefStrip(strip) {
  strip.replaceChildren();
  studioRefs.forEach((src, i) => {
    const chip = el('div', undefined, 'refChip');
    const img = el('img');
    img.src = src;
    img.alt = '参考图 ' + (i + 1);
    const tag = el('span', '@图' + (i + 1));
    chip.append(img, tag);
    chip.title = '点击移除';
    chip.onclick = () => {
      studioRefs.splice(i, 1);
      renderRefStrip(strip);
    };
    strip.append(chip);
  });
}

function readAsDataURL(file) {
  return new Promise((resolve) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result || ''));
    reader.readAsDataURL(file);
  });
}

function runStudio(input) {
  studioBusy = true;
  studioResults = [];
  render();
  action(async () => {
    try {
      const r = await api('try', input);
      if (r.ok) {
        studioResults = [
          {
            kind: input.kind,
            model: r.model,
            account: r.account,
            urls: r.urls || [],
            cover: r.cover || '',
            text: r.text || '',
            taskId: r.task_id || '',
          },
        ];
        notice('已生成 · 账号 ' + (r.account || '—'));
      } else {
        studioResults = [{ kind: input.kind, error: r.error || '生成失败' }];
        notice(r.error || '生成失败', true);
      }
    } finally {
      studioBusy = false;
      await refresh();
    }
  });
}

function renderStudioResults() {
  const wrap = el('div');
  for (const r of studioResults) {
    if (r.error) {
      const line = el('p', undefined, 'failureLine');
      line.append(el('span', '生成失败'), el('code', r.error));
      wrap.append(line);
      continue;
    }
    if (r.text) {
      const box = el('div', undefined, 'previewJson');
      box.textContent = r.text;
      wrap.append(box);
    }
    if (!r.urls.length) continue;
    const grid = el('div', undefined, 'resultGrid');
    for (const u of r.urls) {
      const card = el('div', undefined, 'resultCard');
      if (r.kind === 'video') {
        const v = el('video');
        v.src = u;
        v.controls = true;
        v.preload = 'metadata';
        card.append(v);
      } else {
        const img = el('img');
        img.src = u;
        img.alt = '生成结果';
        img.loading = 'lazy';
        card.append(img);
      }
      const foot = el('div', undefined, 'resultFoot');
      foot.append(el('span', shortURL(u)));
      const a = el('a', '打开原图 ↗');
      a.href = u;
      a.target = '_blank';
      a.rel = 'noreferrer noopener';
      foot.append(a);
      card.append(foot);
      grid.append(card);
    }
    wrap.append(grid);
  }
  return wrap;
}

/* ---------- API 接入页 ---------- */
let newKeySecret = '';

function keysPage(page) {
  const root = el('div', undefined, 'page');
  root.append(pageHead(page, '', []));
  const base = el('section', undefined, 'panel');
  base.append(el('h2', '客户端配置'));
  const dl = el('dl', undefined, 'svc');
  const add = (label, value, note) => {
    const d = el('div');
    const dt = el('dt', label);
    const dd = el('dd');
    dd.append(el('code', value));
    d.append(dt, dd);
    dl.append(d);
    if (note) {
      const p = el('p', note, 'fine');
      dl.append(p);
    }
  };
  add('Base URL', endpoint());
  add('模型', 'doubao（对话）· Seedream 4.5（生图）· Seedance 2.0 Mini（视频）', 'GET /v1/models 会返回完整列表。');
  base.append(dl);
  const curl = el('div', undefined, 'previewJson');
  curl.textContent = `curl ${endpoint()}/images/generations \\
  -H "Authorization: Bearer <你的 API Key>" \\
  -H "Content-Type: application/json" \\
  -d '{"model":"Seedream 4.5","prompt":"一只戴墨镜的橘猫","ratio":"1:1"}'`;
  base.append(el('p', '生图示例', 'fine'), curl);
  root.append(base);

  const keyPanel = el('section', undefined, 'panel');
  const head = el('div', undefined, 'panelHead');
  head.append(el('h2', 'API Key'));
  const create = button('创建密钥', async () => {
    const name = prompt('密钥用途，例如「笔记本 Cursor」', '客户端密钥');
    if (name === null) return;
    const r = await api('key', { action: 'create', name });
    newKeySecret = r.key.secret;
    await refresh();
  }, 'primary');
  head.append(create);
  keyPanel.append(head, el('p', '新密钥只在创建时显示一次。管理密码不是 API Key。', 'panelHint'));

  if (newKeySecret) {
    const value = el('div', undefined, 'keyValue');
    const code = el('code', newKeySecret);
    const copy = button('复制', async () => {
      try {
        await navigator.clipboard.writeText(newKeySecret);
        notice('已复制到剪贴板');
      } catch {
        notice('浏览器拒绝剪贴板权限，请手动选中复制', true);
      }
    }, 'primary');
    const dismiss = button('我已保存', async () => {
      newKeySecret = '';
      await refresh();
    }, 'ghost');
    value.append(code, copy, dismiss);
    keyPanel.append(value);
  }

  const list = el('div', undefined, 'keyList');
  if (!S.keys.length) list.append(el('p', '还没有密钥。', 'fine'));
  for (const k of S.keys) {
    const row = el('div', undefined, 'keyRow');
    const main = el('div');
    main.append(el('div', k.name, 'keyName'), el('div', '尾号 ' + k.suffix + ' · 创建于 ' + clock(k.created), 'keyMeta'));
    const spacer = el('div', undefined, 'spacer');
    spacer.append(
      button(k.enabled ? '停用' : '启用', async () => {
        await api('key', { action: 'toggle', id: k.id, enabled: !k.enabled });
        await refresh();
      }),
      button('删除', async () => {
        if (!confirm('删除密钥「' + k.name + '」？使用它的客户端会立刻收到 401。')) return;
        await api('key', { action: 'delete', id: k.id });
        await refresh();
        notice('已删除密钥');
      }, 'danger'),
      el('span', k.enabled ? '可用' : '已停用', k.enabled ? 'pill active' : 'pill'),
    );
    row.append(main, spacer);
    list.append(row);
  }
  keyPanel.append(list);
  root.append(keyPanel);
  return root;
}

/* ---------- 使用记录页 ---------- */
let usageKind = 'all';
let usageQuery = '';
function usagePage(page) {
  const root = el('div', undefined, 'page');
  root.append(pageHead(page, '', [
    button('清空记录', async () => {
      if (!confirm('清空最近的使用记录？只影响本页展示，不影响账号与密钥。')) return;
      await api('usage/clear', {});
      await refresh();
      notice('使用记录已清空');
    }, 'ghost'),
  ]));
  const filters = el('div', undefined, 'usageFilters');
  const kind = el('select');
  for (const opt of [
    { v: 'all', t: '全部类型' },
    { v: 'chat', t: '对话' },
    { v: 'image', t: '生图' },
    { v: 'video', t: '视频' },
  ]) {
    const o = el('option', opt.t);
    o.value = opt.v;
    if (opt.v === usageKind) o.selected = true;
    kind.append(o);
  }
  kind.onchange = () => {
    usageKind = kind.value;
    render();
  };
  const search = el('input');
  search.placeholder = '按模型 / 账号 / 结果过滤';
  search.value = usageQuery;
  search.oninput = () => {
    usageQuery = search.value;
    render();
  };
  filters.append(kind, search);
  root.append(filters);

  const rows = S.usage
    .slice()
    .reverse()
    .filter((u) => usageKind === 'all' || u.kind === usageKind)
    .filter((u) => {
      if (!usageQuery) return true;
      const q = usageQuery.toLowerCase();
      return [u.model, u.account, u.result, u.detail].some((v) => String(v || '').toLowerCase().includes(q));
    });

  if (!rows.length) {
    root.append(emptyBox('还没有记录', '成功或失败的上游请求都会出现在这里，最多保留 500 条。', null));
    return root;
  }
  const wrap = el('div', undefined, 'tableWrap');
  const table = el('table');
  const thead = el('thead');
  const hr = el('tr');
  for (const h of ['时间', '类型', '模型', '账号', '状态', '耗时', '结果']) hr.append(el('th', h));
  thead.append(hr);
  const tbody = el('tbody');
  for (const u of rows) {
    const tr = el('tr');
    const kindLabel = { chat: '对话', image: '生图', video: '视频' }[u.kind] || u.kind;
    tr.append(
      el('td', clock(u.time), 'nowrap'),
      el('td', kindLabel, 'nowrap'),
      el('td', u.model || '—', 'nowrap'),
      el('td', u.account || '—'),
      el('td'),
      el('td', (u.duration_ms || 0) + ' ms', 'num nowrap'),
      el('td'),
    );
    const statusCell = tr.children[4];
    const pill = el('span', u.success ? '成功' : u.status || '失败', u.success ? 'pill active' : 'pill bad');
    statusCell.append(pill);
    const resultCell = tr.children[6];
    resultCell.append(el('span', u.detail || u.result || '—'));
    if (u.images && u.images.length) {
      const a = el('a', ' 查看结果 ↗');
      a.href = u.images[0];
      a.target = '_blank';
      a.rel = 'noreferrer noopener';
      resultCell.append(a);
    }
    tbody.append(tr);
  }
  table.append(thead, tbody);
  wrap.append(table);
  root.append(wrap);
  return root;
}

/* ---------- 启动 ---------- */
$('loginForm').onsubmit = async (e) => {
  e.preventDefault();
  const password = $('password').value;
  if (!password) return;
  try {
    await api('login', { password });
    $('password').value = '';
    await refresh();
  } catch (error) {
    notice(error.message, true);
  }
};
$('logout').onclick = () =>
  action(async () => {
    await api('logout', {});
    showLogin();
  });

// Probe the session first: an anonymous visitor should see the login form, and
// asking /admin/state directly would log a 401 in the browser's network panel
// even though that is the correct answer.
render();
(async () => {
  try {
    const ping = await api('ping');
    if (ping.logged_in) await refresh();
    else showLogin();
  } catch (error) {
    notice(error.message, true);
    showLogin();
  }
})();
