/* gofs 前端：从 URL 下载。
 *
 * 真正的下载由服务端在后台完成（/fs/fetch），页面只负责：
 *   1. 收集 URL 与可选文件名，创建任务；
 *   2. 轮询进度，渲染一个可最小化的下载面板；
 *   3. 远端要求 HTTP Basic 时弹出账号密码框，补交后继续。
 *
 * 面板最小化后仍保留在右下角显示总进度 —— 用户可以继续浏览、上传，
 * 不必盯着一个不能关的弹窗。
 */
(function () {
  'use strict';

  var G = window.GOFS;
  // app.js 没加载或页面是极简外壳时直接放弃，不制造第二套错误处理。
  if (!G || !G.apiFetch || !G.raw) return;

  var API = G.raw('/fs/fetch');
  var API_AUTH = G.raw('/fs/fetch/auth');
  var POLL_MS = 900;

  var tasks = Object.create(null);
  var rows = Object.create(null);
  var panel = null;
  var pollTimer = null;
  var pollBusy = false;
  var minimized = false;

  // ---------------------------------------------------------------- 基础

  function el(tag, cls, text) {
    var n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text != null) n.textContent = text;
    return n;
  }

  function dirText(p) {
    var s = String(p == null ? '/' : p);
    if (!s || s === '/') return '/';
    return s.replace(/\/+$/, '') + '/';
  }

  function sameDir(a, b) {
    return dirText(a) === dirText(b);
  }

  function hostOf(raw) {
    try { return new URL(raw).host || raw; } catch (e) { return raw; }
  }

  function isActive(t) {
    return !!t && (t.state === 'downloading' || t.state === 'auth_required');
  }

  // readJSON 统一处理接口响应：非 2xx 时把服务端的错误文案抛出去。
  async function readJSON(res) {
    var text = await res.text();
    if (!res.ok) {
      throw new Error((text || ('HTTP ' + res.status)).trim());
    }
    if (!text) return {};
    return JSON.parse(text);
  }

  function stateLabel(t) {
    switch (t.state) {
      case 'downloading': return '下载中';
      case 'auth_required': return '需要认证';
      case 'done': return '已完成';
      case 'failed': return '失败';
      case 'canceled': return '已取消';
      default: return '';
    }
  }

  function stateClass(t) {
    switch (t.state) {
      case 'downloading': return 'is-downloading';
      case 'auth_required': return 'is-auth';
      case 'done': return 'is-done';
      case 'failed': return 'is-failed';
      case 'canceled': return 'is-canceled';
      default: return '';
    }
  }

  function pctOf(t) {
    if (!(t.total > 0)) return null;
    return Math.max(0, Math.min(100, Math.round((t.loaded / t.total) * 100)));
  }

  function sampleSpeed(t) {
    var now = Date.now();
    if (!t._lastT) {
      t._lastT = now;
      t._lastB = t.loaded || 0;
      t._speed = 0;
      return;
    }
    var dt = (now - t._lastT) / 1000;
    if (dt < 0.4) return;
    var inst = ((t.loaded || 0) - (t._lastB || 0)) / dt;
    if (inst < 0) inst = 0;
    t._speed = t._speed > 0 ? t._speed * 0.65 + inst * 0.35 : inst;
    t._lastT = now;
    t._lastB = t.loaded || 0;
  }

  // ---------------------------------------------------------------- 弹窗表单

  function makeField(labelText, type, placeholder, value, autocomplete) {
    var wrap = el('div', 'field');
    var lb = document.createElement('label');
    lb.textContent = labelText;
    var input = document.createElement('input');
    input.type = type;
    input.className = 'key-input';
    input.style.width = '100%';
    input.placeholder = placeholder || '';
    input.value = value || '';
    if (autocomplete) input.autocomplete = autocomplete;
    lb.appendChild(input);
    wrap.appendChild(lb);
    return { wrap: wrap, input: input };
  }

  function openStartDialog() {
    if (typeof G.closeTopMenus === 'function') G.closeTopMenus();
    if (!G.can || !G.can('write')) {
      G.toast('err', '当前目录没有写权限');
      return;
    }

    var box = el('div', 'fetch-form');
    var hint = el('div', 'hint-box');
    hint.textContent = '服务端会在后台抓取远端文件并存入 ' + dirText(G.state && G.state.path) +
      '。关闭弹窗或最小化下载面板都不会中断下载。';
    box.appendChild(hint);

    var urlField = makeField('文件 URL', 'text', 'https://example.com/file.zip', '', 'off');
    var nameField = makeField('文件名（可选）', 'text',
      '留空则使用 URL 或响应头里的文件名', '', 'off');
    box.appendChild(urlField.wrap);
    box.appendChild(nameField.wrap);

    var note = el('div', 'hint',
      '若远端要求 HTTP Basic 认证，开始下载后会提示输入用户名和密码。');
    note.style.marginTop = '8px';
    box.appendChild(note);

    var err = el('div', 'hint-box danger');
    err.hidden = true;
    err.style.marginTop = '10px';
    box.appendChild(err);

    var m = G.openModal({
      title: '从 URL 下载',
      body: box,
      footer: G.modalFoot([
        { label: '取消', onClick: function () { m.close(); } },
        { label: '下载', cls: 'primary', onClick: submit }
      ])
    });

    function showErr(msg) {
      err.textContent = msg;
      err.hidden = false;
    }

    async function submit() {
      err.hidden = true;
      var raw = urlField.input.value.trim();
      if (!raw) {
        showErr('请填写文件 URL');
        urlField.input.focus();
        return;
      }
      try {
        var u = new URL(raw);
        if (u.protocol !== 'http:' && u.protocol !== 'https:') {
          showErr('只支持 http / https 地址');
          urlField.input.focus();
          return;
        }
      } catch (e) {
        showErr('URL 格式不正确');
        urlField.input.focus();
        return;
      }

      var btn = m.el.querySelector('.modal-foot .btn.primary');
      if (btn) { btn.disabled = true; btn.textContent = '开始下载…'; }
      try {
        var res = await G.apiFetch(API, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            url: raw,
            dir: (G.state && G.state.path) || '/',
            name: nameField.input.value.trim()
          })
        });
        var data = await readJSON(res);
        m.close();
        addTask(data);
        G.toast('info', '已开始后台下载');
      } catch (e) {
        showErr(e.message || '创建下载任务失败');
        if (btn) { btn.disabled = false; btn.textContent = '下载'; }
      }
    }
  }

  // ---------------------------------------------------------------- 认证弹窗

  function maybePromptAuth(t) {
    if (!t || !tasks[t.id]) return;
    if (t.state !== 'auth_required' || t._authOpen) return;
    if ((t.auth_attempts || 0) <= (t._lastAuthAttempts || 0)) return;
    t._lastAuthAttempts = t.auth_attempts || 0;
    // 第一次 401 的提示就是「该地址需要用户名和密码」，弹窗里的说明已经
    // 说过一遍；只有重试失败（attempts > 1）才把服务端的错误显示出来。
    promptAuth(t, (t.auth_attempts || 0) > 1 ? t.error : '');
  }

  function promptAuth(t, reason) {
    if (!t || !tasks[t.id] || t._authOpen) return;
    t._authOpen = true;

    var box = el('div', 'fetch-form');
    var hint = el('div', 'hint-box');
    hint.textContent = '远端地址 ' + hostOf(t.url) +
      ' 需要 HTTP Basic 认证。凭据只用于本次下载，不会写入服务端配置。';
    box.appendChild(hint);

    if (reason) {
      var why = el('div', 'hint-box danger');
      why.textContent = reason;
      why.style.marginTop = '8px';
      box.appendChild(why);
    }

    var userField = makeField('用户名', 'text', '', '', 'username');
    var passField = makeField('密码', 'password', '', '', 'current-password');
    box.appendChild(userField.wrap);
    box.appendChild(passField.wrap);

    var err = el('div', 'hint-box danger');
    err.hidden = true;
    err.style.marginTop = '10px';
    box.appendChild(err);

    var m = G.openModal({
      title: '下载需要认证',
      body: box,
      footer: G.modalFoot([
        { label: '取消', onClick: function () { m.close(); } },
        { label: '继续下载', cls: 'primary', onClick: submit }
      ]),
      onClose: function () {
        t._authOpen = false;
        t._authModal = null;
        // 弹窗打开期间如果又收到了一个 401（例如点提交后远端才返回），
        // 这里补一次提示，避免一次竞态把「密码错误」的反馈吞掉。
        maybePromptAuth(t);
      }
    });
    t._authModal = m;

    function showErr(msg) {
      err.textContent = msg;
      err.hidden = false;
    }

    async function submit() {
      err.hidden = true;
      var user = userField.input.value.trim();
      if (!user) {
        showErr('请填写用户名');
        userField.input.focus();
        return;
      }
      var btn = m.el.querySelector('.modal-foot .btn.primary');
      if (btn) { btn.disabled = true; btn.textContent = '验证中…'; }
      try {
        var res = await G.apiFetch(API_AUTH, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            id: t.id,
            username: user,
            password: passField.input.value
          })
        });
        var v = await readJSON(res);
        applyView(t, v);
        m.close();
        schedulePoll();
      } catch (e) {
        showErr(e.message || '提交认证信息失败');
        if (btn) { btn.disabled = false; btn.textContent = '继续下载'; }
      }
    }
  }

  // ---------------------------------------------------------------- 下载面板

  function ensurePanel() {
    if (panel) return panel;

    var root = el('div', 'fetch-manager');
    root.setAttribute('role', 'region');
    root.setAttribute('aria-label', '下载任务');
    var card = el('div', 'fetch-card');
    var head = el('div', 'fetch-head');

    var icon = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    icon.setAttribute('viewBox', '0 0 24 24');
    icon.setAttribute('aria-hidden', 'true');
    icon.innerHTML = '<path d="M12 3v11"/><path d="m8 10 4 4 4-4"/><path d="M4 17v3h16v-3"/>';

    var title = el('span', 'fetch-title', '下载任务');
    var summary = el('span', 'fetch-summary');

    var toggle = el('button', 'btn icon ghost fetch-toggle');
    toggle.type = 'button';
    toggle.title = '最小化';
    toggle.setAttribute('aria-label', '最小化下载面板');
    toggle.setAttribute('aria-expanded', 'true');
    toggle.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="m6 9 6 6 6-6"/></svg>';
    toggle.onclick = function () { setMinimized(!minimized); };

    var totalWrap = el('div', 'fetch-totalbar');
    var totalBar = el('i');
    totalWrap.appendChild(totalBar);

    var list = el('div', 'fetch-list');

    head.appendChild(icon);
    head.appendChild(title);
    head.appendChild(summary);
    head.appendChild(toggle);
    card.appendChild(head);
    card.appendChild(totalWrap);
    card.appendChild(list);
    root.appendChild(card);
    document.body.appendChild(root);

    panel = {
      root: root, card: card, head: head, title: title, summary: summary,
      toggle: toggle, list: list, totalWrap: totalWrap, totalBar: totalBar
    };
    // 面板高度会随任务数变化：让 toast 跟着上移，避免互相遮挡。
    if (window.ResizeObserver) {
      try { new ResizeObserver(syncPanelOffset).observe(card); } catch (e) { /* 忽略 */ }
    }
    setMinimized(minimized);
    syncPanelOffset();
    return panel;
  }

  function setMinimized(v) {
    minimized = !!v;
    if (!panel) return;
    panel.root.classList.toggle('is-minimized', minimized);
    panel.toggle.title = minimized ? '展开下载面板' : '最小化';
    panel.toggle.setAttribute('aria-label', minimized ? '展开下载面板' : '最小化下载面板');
    panel.toggle.setAttribute('aria-expanded', minimized ? 'false' : 'true');
    syncPanelOffset();
  }

  function syncPanelOffset() {
    // 最小化后的面板仍然占着右下角，toast 也要为它让位。
    var h = panel ? Math.round(panel.card.getBoundingClientRect().height) : 0;
    document.documentElement.style.setProperty('--fetch-panel-h', h + 'px');
    document.documentElement.classList.toggle('fetch-panel-open', !!panel);
  }

  function ensureRow(t) {
    if (rows[t.id]) return rows[t.id];
    var item = el('div', 'fetch-item');
    var line = el('div', 'fetch-row1');
    var name = el('span', 'fetch-name');
    var state = el('span', 'fetch-state');
    line.appendChild(name);
    line.appendChild(state);

    var barWrap = el('div', 'fetch-progress');
    var bar = el('i');
    barWrap.appendChild(bar);

    var meta = el('div', 'fetch-meta');
    var detail = el('span', 'fetch-detail');
    var speed = el('span', 'fetch-speed');
    meta.appendChild(detail);
    meta.appendChild(speed);

    var actions = el('div', 'fetch-actions');
    item.appendChild(line);
    item.appendChild(barWrap);
    item.appendChild(meta);
    item.appendChild(actions);
    // 新任务放最上面：面板高度有限，追加到末尾会让刚发起的下载
    // 落到可视区之外（用户看不到进度，甚至点不到「取消」）。
    panel.list.insertBefore(item, panel.list.firstChild);

    rows[t.id] = {
      el: item, name: name, state: state, barWrap: barWrap, bar: bar,
      detail: detail, speed: speed, actions: actions, actionsKey: ''
    };
    return rows[t.id];
  }

  function renderTask(t) {
    if (!panel || !tasks[t.id]) return;
    var refs = ensureRow(t);

    refs.name.textContent = t.name || t.url || '下载文件';
    refs.name.title = t.url || '';
    refs.state.textContent = stateLabel(t);
    refs.el.className = 'fetch-item ' + stateClass(t);

    var pct = pctOf(t);
    if (pct != null) {
      refs.barWrap.classList.remove('indeterminate');
      refs.bar.style.width = pct + '%';
    } else if (t.state === 'downloading' || t.state === 'auth_required') {
      refs.barWrap.classList.add('indeterminate');
      refs.bar.style.width = '';
    } else {
      refs.barWrap.classList.remove('indeterminate');
      refs.bar.style.width = (t.state === 'failed' ? '100%' : '0');
    }

    if (t.state === 'downloading') {
      refs.detail.textContent = pct != null
        ? G.fmtSize(t.loaded) + ' / ' + G.fmtSize(t.total) + ' · ' + pct + '%'
        : '已下载 ' + G.fmtSize(t.loaded);
      refs.speed.textContent = t._speed > 0 ? G.fmtSize(t._speed) + '/s' : '';
    } else if (t.state === 'auth_required') {
      refs.detail.textContent = t.error || '需要 Basic 认证';
      refs.speed.textContent = '';
    } else if (t.state === 'done') {
      refs.detail.textContent = t.dest ? ('已保存到 ' + t.dest) : '已保存';
      refs.speed.textContent = t.total > 0 ? G.fmtSize(t.total) : G.fmtSize(t.loaded);
    } else if (t.state === 'failed') {
      refs.detail.textContent = t.error || '下载失败';
      refs.speed.textContent = '';
    } else {
      refs.detail.textContent = '已取消，临时文件已清理';
      refs.speed.textContent = '';
    }

    renderActions(t, refs);
    updateSummary();
  }

  function smallBtn(label, cls, onClick) {
    var b = el('button', 'btn' + (cls ? ' ' + cls : ''), label);
    b.type = 'button';
    b.onclick = onClick;
    return b;
  }

  function renderActions(t, refs) {
    var key = t.state;
    if (refs.actionsKey === key) return;
    refs.actionsKey = key;
    refs.actions.textContent = '';

    if (t.state === 'downloading' || t.state === 'auth_required') {
      var cancel = smallBtn('取消', '', function () { cancelTask(t); });
      refs.actions.appendChild(cancel);
    }
    if (t.state === 'auth_required') {
      refs.actions.appendChild(smallBtn('输入账号', 'primary', function () {
        t._lastAuthAttempts = 0;
        maybePromptAuth(t);
      }));
    }
    if (t.state === 'done') {
      refs.actions.appendChild(smallBtn('打开目录', '', function () {
        if (!G.navigate) return;
        if (sameDir(G.state && G.state.path, t.dir)) {
          G.refresh();
        } else {
          G.navigate(t.dir);
        }
      }));
      refs.actions.appendChild(smallBtn('移除', '', function () { removeTask(t.id); }));
    }
    if (t.state === 'failed' || t.state === 'canceled') {
      refs.actions.appendChild(smallBtn('移除', '', function () { removeTask(t.id); }));
    }
    refs.actions.hidden = refs.actions.children.length === 0;
  }

  function updateSummary() {
    if (!panel) return;
    var active = 0, auth = 0, done = 0;
    var loaded = 0, total = 0, known = true;
    for (var id in tasks) {
      if (!Object.prototype.hasOwnProperty.call(tasks, id)) continue;
      var t = tasks[id];
      if (isActive(t)) {
        active++;
        if (t.state === 'auth_required') auth++;
        loaded += t.loaded || 0;
        if (t.total > 0) total += t.total;
        else known = false;
      } else if (t.state === 'done') {
        done++;
      }
    }

    if (active > 0) {
      if (auth > 0) {
        panel.summary.textContent = '待认证';
      } else if (known && total > 0) {
        panel.summary.textContent = Math.round((loaded / total) * 100) + '%';
      } else {
        panel.summary.textContent = active > 1 ? (active + ' 项下载中') : '下载中';
      }
      panel.totalWrap.hidden = false;
      if (known && total > 0 && auth === 0) {
        panel.totalWrap.classList.remove('indeterminate');
        panel.totalBar.style.width = Math.min(100, Math.round((loaded / total) * 100)) + '%';
      } else {
        panel.totalWrap.classList.add('indeterminate');
        panel.totalBar.style.width = '';
      }
    } else {
      panel.summary.textContent = done > 0 ? ('已完成 ' + done) : '';
      panel.totalWrap.hidden = true;
    }
    syncPanelOffset();
  }

  // ---------------------------------------------------------------- 任务生命周期

  function addTask(v) {
    if (!v || !v.id) return;
    var t = v;
    t.loaded = t.loaded || 0;
    t.total = t.total || 0;
    t._lastT = 0;
    t._lastB = 0;
    t._speed = 0;
    // 从 0 起步：创建响应有可能已经落在 auth_required（远端回 401 很快），
    // 这时也要在 afterState 里弹出认证框。
    t._lastAuthAttempts = 0;
    t._authOpen = false;
    t._refreshed = false;
    tasks[t.id] = t;

    ensurePanel();
    setMinimized(false);
    renderTask(t);
    if (panel && panel.list) panel.list.scrollTop = 0;
    afterState(t, '');
  }

  function applyView(t, v) {
    if (!t || !v) return;
    var prev = t.state;

    t.url = v.url || t.url;
    t.dir = v.dir || t.dir;
    t.state = v.state || t.state;
    t.name = v.name || t.name;
    t.dest = v.dest || t.dest;
    t.error = v.error || '';
    t.auth_attempts = v.auth_attempts || 0;
    var prevLoaded = t.loaded || 0;
    t.loaded = v.loaded || 0;
    t.total = v.total || 0;
    if (t.loaded < prevLoaded) t._lastB = 0;
    sampleSpeed(t);

    renderTask(t);
    afterState(t, prev);
  }

  // afterState 处理状态迁移带来的「一次性」反馈：完成/失败提示、
  // 列表刷新、以及 401 后弹出认证框。addTask 与 applyView 共用，
  // 避免「创建响应已经完成/需要认证」这类竞态被漏掉。
  function afterState(t, prev) {
    // 状态迁移带来的系统级反馈只播一次。
    if (prev !== 'done' && t.state === 'done' && !t._refreshed) {
      t._refreshed = true;
      G.toast('ok', '下载完成：' + (t.name || ''));
      // 落点就是当前目录时刷新列表；在别的目录就别把人拽走。
      if (sameDir(G.state && G.state.path, t.dir) && G.refresh) G.refresh();
      var doneID = t.id;
      setTimeout(function () {
        var cur = tasks[doneID];
        if (cur && cur.state === 'done') removeTask(doneID);
      }, 60000);
    } else if (prev !== 'failed' && t.state === 'failed') {
      G.toast('err', '下载失败：' + (t.error || '未知错误'));
    }

    if (t.state === 'auth_required') {
      var attempts = t.auth_attempts || 0;
      // 先记录「这次尝试已经提示过」，用户关掉弹窗后不再反复打扰。
      if (!t._authOpen && attempts > (t._lastAuthAttempts || 0)) {
        t._lastAuthAttempts = attempts;
        promptAuth(t, attempts > 1 ? t.error : '');
      }
      // 弹窗开着时不更新 _lastAuthAttempts：onClose 会补一次判断，
      // 避免「提交后远端才返回 401」被静默吞掉。
    } else if (t._authModal) {
      // 任务在认证框开着时被取消/失败（例如服务端关闭），别再让用户
      // 对着一个已经过期的框输入密码。
      t._authModal.close();
    }
    schedulePoll();
  }

  async function cancelTask(t) {
    if (!t || !tasks[t.id]) return;
    try {
      var res = await G.apiFetch(API + '?id=' + encodeURIComponent(t.id), {
        method: 'DELETE'
      });
      var v = await readJSON(res);
      applyView(t, v);
    } catch (e) {
      G.toast('err', '取消失败：' + e.message);
    }
  }

  function removeTask(id) {
    var cur = tasks[id];
    if (cur && cur._authModal) cur._authModal.close();
    if (rows[id]) {
      rows[id].el.remove();
      delete rows[id];
    }
    delete tasks[id];
    if (!Object.keys(tasks).length) {
      stopPolling();
      if (panel) {
        panel.root.remove();
        panel = null;
      }
      syncPanelOffset();
      return;
    }
    updateSummary();
  }

  // ---------------------------------------------------------------- 轮询

  function hasActive() {
    for (var id in tasks) {
      if (Object.prototype.hasOwnProperty.call(tasks, id) && isActive(tasks[id])) {
        return true;
      }
    }
    return false;
  }

  function schedulePoll() {
    if (pollTimer || pollBusy || !hasActive()) return;
    pollTimer = setTimeout(function () {
      pollTimer = null;
      pollOnce();
    }, POLL_MS);
  }

  function stopPolling() {
    if (pollTimer) {
      clearTimeout(pollTimer);
      pollTimer = null;
    }
  }

  async function pollOnce() {
    if (pollBusy) return;
    var ids = [];
    for (var id in tasks) {
      if (Object.prototype.hasOwnProperty.call(tasks, id) && isActive(tasks[id])) {
        ids.push(id);
      }
    }
    if (!ids.length) return;
    pollBusy = true;
    try {
      await Promise.all(ids.map(function (taskID) {
        return pollTask(taskID);
      }));
    } finally {
      pollBusy = false;
      schedulePoll();
    }
  }

  async function pollTask(id) {
    var t = tasks[id];
    if (!t) return;
    try {
      var res = await G.apiFetch(API + '?id=' + encodeURIComponent(id));
      if (res.status === 404) {
        // 任务在服务端已被清理（重启/过期），不要留一个永远转圈的条目。
        removeTask(id);
        return;
      }
      var v = await readJSON(res);
      applyView(t, v);
    } catch (e) {
      // 网络抖动/登录失效：apiFetch 对 401 已有自己的处理；
      // 其余错误保留任务，下一轮继续。
    }
  }

  // ---------------------------------------------------------------- 绑定入口

  var btn = document.getElementById('btn-download-url');
  if (btn) {
    btn.onclick = function (e) {
      if (e) e.stopPropagation();
      openStartDialog();
    };
  }

  // 暴露给调试/将来其它模块复用（不依赖内部状态）。
  G.openFetchDialog = openStartDialog;
})();
