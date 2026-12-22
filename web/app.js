/* LanRoom frontend: dependency-free vanilla JS. All user content is rendered with DOM APIs (no innerHTML for user data). */
(() => {
  'use strict';

  // ---------------------------------------------------------------- utils
  const $id = (id) => document.getElementById(id);
  const enc = encodeURIComponent;
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const MAX_ACTIVE_UPLOADS = 2;
  const UPLOAD_RETRY_LIMIT = 3;
  const MAX_THUMB_SIZE = 1024 * 1024;
  const ALLOWED_IMAGE_TYPES = new Set(['image/jpeg', 'image/png', 'image/webp', 'image/gif']);
  const IMAGE_EXT_RE = /\.(jpe?g|png|gif|webp)$/i;
  const ANN_SEEN_KEY = 'lanroom-announcement-seen';
  const TTL_OPTIONS = [
    { seconds: 3600, label: '1 小时' },
    { seconds: 86400, label: '1 天' },
    { seconds: 604800, label: '7 天' },
    { seconds: 2592000, label: '30 天' },
    { seconds: 0, label: '永久' },
  ];

  function fmtBytes(n) {
    n = Number(n) || 0;
    if (n < 1024) return `${Math.max(0, Math.round(n))} B`;
    const units = ['KB', 'MB', 'GB', 'TB'];
    let v = n;
    let i = -1;
    do { v /= 1024; i++; } while (v >= 1024 && i < units.length - 1);
    return `${v >= 100 ? v.toFixed(0) : v.toFixed(1)} ${units[i]}`;
  }

  function pad2(n) { return n < 10 ? `0${n}` : `${n}`; }

  function fmtTime(ms) {
    const d = new Date(ms);
    const now = new Date();
    const hm = `${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
    if (d.toDateString() === now.toDateString()) return hm;
    if (d.getFullYear() === now.getFullYear()) return `${d.getMonth() + 1}月${d.getDate()}日 ${hm}`;
    return `${d.getFullYear()}年${d.getMonth() + 1}月${d.getDate()}日 ${hm}`;
  }

  function fmtDateTime(ms) {
    if (ms == null) return '—';
    const d = new Date(ms);
    return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  }

  function relativeTime(ms) {
    if (!ms) return '—';
    const diff = Date.now() - ms;
    if (diff < 60 * 1000) return '刚刚';
    if (diff < 3600 * 1000) return `${Math.floor(diff / 60000)} 分钟前`;
    if (diff < 24 * 3600 * 1000) return `${Math.floor(diff / 3600000)} 小时前`;
    return fmtTime(ms);
  }

  function expiryLabel(expiresAt) {
    if (expiresAt == null) return '永久有效';
    const diff = expiresAt - Date.now();
    if (diff <= 0) return '已过期';
    if (diff < 3600 * 1000) return `${Math.max(1, Math.ceil(diff / 60000))} 分钟后过期`;
    if (diff < 86400 * 1000) return `${Math.ceil(diff / 3600000)} 小时后过期`;
    return `${Math.ceil(diff / 86400000)} 天后过期`;
  }

  function genId() {
    return 'c' + Date.now().toString(36) + Math.random().toString(36).slice(2, 10) + Math.random().toString(36).slice(2, 6);
  }

  // Remembers (per browser tab session) which announcement text was already shown/dismissed,
  // so reloading the page does not pop the same announcement up again.
  function annSeenGet() {
    try { return sessionStorage.getItem(ANN_SEEN_KEY) || ''; } catch { return ''; }
  }
  function annSeenSet(text) {
    try {
      if (text) sessionStorage.setItem(ANN_SEEN_KEY, text);
      else sessionStorage.removeItem(ANN_SEEN_KEY);
    } catch { /* storage unavailable (private mode etc.) */ }
  }

  // In-app WebViews (WeChat, QQ, Weibo, etc.) often replace the system file picker with a
  // photo/video-only picker. We cannot bypass their sandbox, so we detect them and guide the
  // user to open the page in the system browser when "全部文件" is still restricted.
  function isInAppBrowser() {
    const ua = navigator.userAgent || '';
    return /MicroMessenger|QQ\/|Weibo|DingTalk|AliApp|AlipayClient|baiduboxapp|aweme|BytedanceWebview|NewsArticle/i.test(ua);
  }

  function muteBannerText(me) {
    if (!me || !me.muted) return '';
    if (me.muted_until && me.muted_until > 0) return `你已被禁言，解除时间：${fmtTime(me.muted_until)}。禁言期间不能发送消息、图片或文件。`;
    return '你已被禁言，需房主解除后才能发送消息、图片或文件。你仍然可以查看和下载。';
  }

  // ---------------------------------------------------------------- DOM helper
  function appendChildren(parent, kids) {
    for (const kid of kids) {
      if (kid === null || kid === undefined || kid === false) continue;
      if (Array.isArray(kid)) { appendChildren(parent, kid); continue; }
      if (kid instanceof Node) parent.appendChild(kid);
      else parent.appendChild(document.createTextNode(String(kid)));
    }
  }

  function h(tag, props, ...children) {
    const node = document.createElement(tag);
    if (props) {
      for (const [k, v] of Object.entries(props)) {
        if (v === null || v === undefined || v === false) continue;
        if (k === 'class') node.className = v;
        else if (k === 'text') node.textContent = v;
        else if (k === 'dataset') Object.assign(node.dataset, v);
        else if (k === 'style' && typeof v === 'object') Object.assign(node.style, v);
        else if (k === 'on') { for (const [ev, fn] of Object.entries(v)) node.addEventListener(ev, fn); }
        else if (k === 'disabled' || k === 'value' || k === 'checked' || k === 'selected') node[k] = v;
        else if (k === 'attrs') { for (const [ak, av] of Object.entries(v)) { if (av !== null && av !== undefined && av !== false) node.setAttribute(ak, av === true ? '' : String(av)); } }
        else node.setAttribute(k, v === true ? '' : String(v));
      }
    }
    appendChildren(node, children);
    return node;
  }

  const ICONS = {
    file: '<path fill="currentColor" d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8l-6-6zm0 2.5L17.5 8H14V4.5zM8 13h8v1.6H8V13zm0 3.2h8v1.6H8v-1.6z"/>',
    image: '<path fill="currentColor" d="M21 19V5a2 2 0 0 0-2-2H5a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2zM8.5 11.5a1.5 1.5 0 1 0 0-3 1.5 1.5 0 0 0 0 3zM5 18l3.8-4.9 2.7 3.3 1.9-2.3L18.5 18H5z"/>',
    download: '<path fill="currentColor" d="M12 16l-5-5h3V4h4v7h3l-5 5zm-7 2h14v2H5v-2z"/>',
    trash: '<path fill="currentColor" d="M9 3h6l1 2h4v2H4V5h4l1-2zm-3 6h12l-1 12H7L6 9zm4 2v8h2v-8h-2zm4 0v8h2v-8h-2z"/>',
    copy: '<path fill="currentColor" d="M16 1H4a2 2 0 0 0-2 2v14h2V3h12V1zm3 4H8a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h11a2 2 0 0 0 2-2V7a2 2 0 0 0-2-2zm0 16H8V7h11v14z"/>',
    refresh: '<path fill="currentColor" d="M17.65 6.35A8 8 0 1 0 19.73 14h-2.08a6 6 0 1 1-1.42-6.23L13 11h7V4l-2.35 2.35z"/>',
    folder: '<path fill="currentColor" d="M10 4H4a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-8l-2-2z"/>',
    x: '<path fill="currentColor" d="M18.3 5.7L12 12l6.3 6.3-1.4 1.4L10.6 13.4 4.3 19.7 2.9 18.3 9.2 12 2.9 5.7l1.4-1.4 6.3 6.3 6.3-6.3z"/>',
    shield: '<path fill="currentColor" d="M12 2l8 4v6c0 5-3.4 8.7-8 10-4.6-1.3-8-5-8-10V6l8-4zm0 2.2L6 7v5c0 4 2.6 7 6 8.2 3.4-1.2 6-4.2 6-8.2V7l-6-2.8zm-1.1 10.9l-2.7-2.7 1.4-1.4 1.3 1.3 4-4 1.4 1.4-5.4 5.4z"/>',
  };

  function icon(name, size = 18) {
    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    svg.setAttribute('viewBox', '0 0 24 24');
    svg.setAttribute('width', String(size));
    svg.setAttribute('height', String(size));
    svg.setAttribute('aria-hidden', 'true');
    svg.innerHTML = ICONS[name] || '';
    return svg;
  }

  // ---------------------------------------------------------------- toast / dialogs
  let toastTimer = null;
  function toast(message, type = 'info') {
    const t = $id('toast');
    if (!t) return;
    t.textContent = message;
    t.className = `toast${type === 'error' ? ' error' : ''}`;
    t.classList.remove('hidden');
    requestAnimationFrame(() => t.classList.add('show'));
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => {
      t.classList.remove('show');
      setTimeout(() => t.classList.add('hidden'), 200);
    }, type === 'error' ? 4200 : 2800);
  }

  // ---------------------------------------------------------------- API / IndexedDB
  async function api(path, opts = {}) {
    const method = (opts.method || 'GET').toUpperCase();
    const headers = Object.assign({}, opts.headers || {});
    if (method !== 'GET' && method !== 'HEAD') headers['X-LanRoom'] = '1';
    let body = opts.body;
    if (opts.json !== undefined) {
      headers['Content-Type'] = 'application/json';
      body = JSON.stringify(opts.json);
    }
    let res;
    try {
      res = await fetch(path, { method, headers, body, credentials: 'same-origin', cache: 'no-store' });
    } catch (e) {
      throw Object.assign(new Error('网络连接失败，请检查局域网连接'), { status: 0, code: 'network' });
    }
    let data = null;
    const ct = res.headers.get('content-type') || '';
    if (ct.includes('application/json')) data = await res.json().catch(() => null);
    if (!res.ok) {
      const err = new Error((data && data.message) || `请求失败（${res.status}）`);
      err.status = res.status;
      err.code = data && data.error;
      throw err;
    }
    return data;
  }

  let idbPromise = null;
  function openIDB() {
    if (!('indexedDB' in window)) return Promise.reject(new Error('IndexedDB unavailable'));
    if (!idbPromise) {
      idbPromise = new Promise((resolve, reject) => {
        const req = indexedDB.open('lanroom', 1);
        req.onupgradeneeded = () => { if (!req.result.objectStoreNames.contains('kv')) req.result.createObjectStore('kv'); };
        req.onsuccess = () => resolve(req.result);
        req.onerror = () => reject(req.error || new Error('IndexedDB open failed'));
        req.onblocked = () => reject(new Error('IndexedDB blocked'));
      });
    }
    return idbPromise;
  }
  async function idbGet(key) {
    try {
      const db = await openIDB();
      return await new Promise((resolve, reject) => {
        const tx = db.transaction('kv', 'readonly');
        const r = tx.objectStore('kv').get(key);
        r.onsuccess = () => resolve(r.result ?? null);
        r.onerror = () => reject(r.error);
      });
    } catch { return null; }
  }
  async function idbSet(key, val) {
    try {
      const db = await openIDB();
      await new Promise((resolve, reject) => {
        const tx = db.transaction('kv', 'readwrite');
        tx.objectStore('kv').put(val, key);
        tx.oncomplete = () => resolve();
        tx.onerror = () => reject(tx.error);
        tx.onabort = () => reject(tx.error);
      });
      return true;
    } catch { return false; }
  }
  async function idbDel(key) {
    try {
      const db = await openIDB();
      await new Promise((resolve, reject) => {
        const tx = db.transaction('kv', 'readwrite');
        tx.objectStore('kv').delete(key);
        tx.oncomplete = () => resolve();
        tx.onerror = () => reject(tx.error);
      });
    } catch { /* ignore */ }
  }

  function inviteFromPath() {
    const m = location.pathname.match(/^\/j\/([^/]+)\/?$/);
    if (!m) return null;
    try { return decodeURIComponent(m[1]); } catch { return m[1]; }
  }

  // ---------------------------------------------------------------- state
  const state = {
    view: 'loading',
    me: null,
    room: null,
    online: [],
    messages: [],
    hasMore: false,
    pending: new Map(),
    pendingSeq: 0,
    unread: 0,
    ws: null,
    wsConnected: false,
    connStatus: 'connecting',
    reconnectDelay: 500,
    reconnectTimer: null,
    heartbeatTimer: null,
    lastPong: 0,
    ended: false,
    serverClosed: false,
    invite: null,
    loadingOlder: false,
    uploads: [],
    uploadSeq: 0,
    admin: {
      open: false, tab: 'overview', overview: null, devices: null, files: null,
      selectedIP: null, qrStamp: Date.now(), refreshTimer: null, focusAnnouncement: false,
    },
    lightboxFile: null,
    seenAnnouncement: annSeenGet(),
    announcementAutoShown: false,
    isTouch: window.matchMedia('(pointer: coarse)').matches,
  };

  // core element references populated on DOMContentLoaded
  let els = {};
  let pendingBox = null;

  // ---------------------------------------------------------------- views
  function showView(name) {
    state.view = name;
    for (const v of ['loading', 'landing', 'join', 'ended', 'chat']) {
      const n = $id(`view-${v}`);
      if (n) n.classList.toggle('hidden', v !== name);
    }
    if (name !== 'chat') {
      closeAnnouncementSheet(false);
      closeAttachSheet(false);
      closeOnlineDrawer();
      closeAdminDrawer();
      closeLightbox();
    } else {
      requestAnimationFrame(() => { if (els.msgInput) autoGrowInput(); });
    }
  }

  function showJoin() {
    showView('join');
    const err = $id('join-error');
    err.classList.add('hidden');
    err.textContent = '';
    const btn = $id('join-submit');
    btn.disabled = false;
    btn.textContent = '进入房间';
    if (state.isTouch) $id('join-nickname').setAttribute('enterkeyhint', 'go');
    // Do not force-focus on touch devices (avoids popping the keyboard over the page).
    if (!state.isTouch) setTimeout(() => { try { $id('join-nickname').focus(); } catch {} }, 60);
  }

  function showLanding() {
    showView('landing');
    const extra = $id('landing-extra');
    if (['127.0.0.1', 'localhost', '[::1]', '::1'].includes(location.hostname)) {
      extra.textContent = '检测到你在房主电脑本机：请重新运行 LanRoom 程序，并打开它自动弹出的控制台入口进入房主界面。';
      extra.classList.remove('hidden');
    } else {
      extra.classList.add('hidden');
    }
  }

  function showEnded(title, message, opts = {}) {
    state.ended = true;
    state.serverClosed = false;
    clearTimeout(state.reconnectTimer);
    state.reconnectTimer = null;
    stopHeartbeat();
    teardownWS();
    state.wsConnected = false;
    cancelAllLocalUploads();
    state.pending.clear();
    setUnread(0);
    $id('ended-title').textContent = title;
    $id('ended-message').textContent = message || '';
    const hint = $id('ended-hint');
    let hintText = '';
    let danger = false;
    if (opts.kind === 'kicked') {
      danger = true;
      hintText = '当前浏览器的设备凭证已失效。如果收到新的邀请链接，可在新页面打开并作为新设备加入。';
    } else if (opts.kind === 'host-stop') {
      hintText = '数据已保存在本机，可以关闭此页面。再次使用请重新运行 LanRoom。';
    } else if (opts.kind === 'closed') {
      hintText = '房间已关闭，可以关闭此页面。';
    } else if (opts.kind === 'expired') {
      hintText = '请使用房主提供的新二维码或邀请链接重新加入。';
    }
    hint.textContent = hintText;
    hint.classList.toggle('hidden', !hintText);
    $id('ended-icon').classList.toggle('danger', danger);
    document.title = 'LanRoom';
    showView('ended');
  }

  // ---------------------------------------------------------------- boot / join / recover
  async function boot() {
    showView('loading');
    let meData = null;
    let kicked = false;
    try {
      meData = await api('/api/me');
    } catch (e) {
      if (e.code === 'kicked') kicked = true;
      else if (e.status !== 401) {
        // network/server error on boot: still allow join/landing after a short message
        console.warn('boot /api/me failed', e);
      }
    }
    if (meData) {
      state.me = meData.me;
      state.room = meData.room;
      if (inviteFromPath()) history.replaceState(null, '', '/');
      await enterChat();
      return;
    }
    if (kicked) {
      await handleKickedIdentity();
      return;
    }
    // Cookie missing/expired: try the IndexedDB recovery credential.
    const rec = await idbGet('recovery');
    if (rec && rec.device_id && rec.recovery_token) {
      try {
        const r = await api('/api/device/recover', {
          method: 'POST',
          json: { device_id: rec.device_id, recovery_token: rec.recovery_token },
        });
        state.me = r.me;
        state.room = r.room;
        await idbSet('recovery', { device_id: r.me.id, recovery_token: r.recovery_token });
        if (inviteFromPath()) history.replaceState(null, '', '/');
        await enterChat();
        return;
      } catch (e) {
        if (e.code === 'kicked') {
          await handleKickedIdentity();
          return;
        }
        // Invalid/rotated recovery credential: discard it. Keep it on transient network errors.
        if (e.status !== 0 && e.status !== undefined && e.status < 500) await idbDel('recovery');
      }
    }
    const invite = inviteFromPath();
    if (invite) {
      state.invite = invite;
      showJoin();
      return;
    }
    if (location.pathname === '/host') {
      // The server normally blocks this page without an admin session; if reached, guide to relaunch.
      showLanding();
      return;
    }
    showLanding();
  }

  async function handleKickedIdentity() {
    await idbDel('recovery');
    const invite = inviteFromPath();
    if (invite) {
      state.invite = invite;
      showJoin();
    } else {
      showEnded('你已被移出房间', '房主已将你移出房间，本次设备凭证已失效。', { kind: 'kicked' });
    }
  }

  async function submitJoin(ev) {
    ev.preventDefault();
    if (!state.invite) { showLanding(); return; }
    const btn = $id('join-submit');
    const errEl = $id('join-error');
    const nickname = $id('join-nickname').value;
    btn.disabled = true;
    btn.textContent = '正在进入…';
    errEl.classList.add('hidden');
    try {
      const r = await api('/api/join', { method: 'POST', json: { invite: state.invite, nickname } });
      state.me = r.me;
      state.room = r.room;
      await idbSet('recovery', { device_id: r.me.id, recovery_token: r.recovery_token });
      history.replaceState(null, '', '/');
      state.invite = null;
      await enterChat();
    } catch (e) {
      errEl.textContent = e.message || '加入失败，请重试';
      errEl.classList.remove('hidden');
      btn.disabled = false;
      btn.textContent = '进入房间';
    }
  }

  async function enterChat() {
    state.ended = false;
    state.messages = [];
    state.online = [];
    state.hasMore = false;
    state.pending.clear();
    state.unread = 0;
    state.loadingOlder = false;
    if (!state.room) state.room = { name: 'LanRoom', file_ttl_seconds: 0, max_file_size: 0, total_storage: 0 };
    showView('chat');
    applyMeUI();
    applyRoomUI();
    updateOnlineUI();
    renderAllMessages({ toBottom: true });
    renderPending();
    renderUploadQueue();
    connectWS();
  }

  // ---------------------------------------------------------------- websocket
  function teardownWS() {
    const ws = state.ws;
    state.ws = null;
    if (ws) {
      ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;
      try { ws.close(); } catch { /* ignore */ }
    }
  }

  function connectWS() {
    if (state.ended) return;
    clearTimeout(state.reconnectTimer);
    state.reconnectTimer = null;
    teardownWS();
    const proto = location.protocol === 'https:' ? 'wss' : 'ws';
    let ws;
    try {
      ws = new WebSocket(`${proto}://${location.host}/ws`);
    } catch (e) {
      setConnStatus('offline');
      scheduleReconnect();
      return;
    }
    state.ws = ws;
    state.wsConnected = false;
    setConnStatus('connecting');
    ws.onopen = () => {
      if (state.ws !== ws) return;
      state.wsConnected = true;
      state.reconnectDelay = 500;
      state.lastPong = Date.now();
      setConnStatus('online');
      startHeartbeat();
      sendWS({ type: 'sync' });
    };
    ws.onmessage = (ev) => {
      if (state.ws !== ws) return;
      let data;
      try { data = JSON.parse(ev.data); } catch { return; }
      handleEvent(data);
    };
    ws.onclose = () => {
      if (state.ws !== ws) return;
      state.wsConnected = false;
      stopHeartbeat();
      setConnStatus('offline');
      markPendingFailed();
      if (!state.ended) {
        checkSessionOnDisconnect();
        scheduleReconnect();
      }
    };
    ws.onerror = () => { /* onclose handles reconnect */ };
  }

  // If the server is reachable again but our session was revoked/kicked, show the right screen
  // instead of retrying the WebSocket forever. Transient network failures are ignored.
  let sessionCheckInFlight = false;
  async function checkSessionOnDisconnect() {
    if (sessionCheckInFlight || state.ended) return;
    sessionCheckInFlight = true;
    try {
      await api('/api/me');
    } catch (e) {
      if (state.ended) return;
      if (e.code === 'kicked') {
        showEnded('你已被移出房间', '房主已将你移出房间。', { kind: 'kicked' });
        return;
      }
      if (e.status === 401) {
        const rec = await idbGet('recovery');
        if (rec && rec.device_id && rec.recovery_token) {
          try {
            const r = await api('/api/device/recover', {
              method: 'POST',
              json: { device_id: rec.device_id, recovery_token: rec.recovery_token },
            });
            state.me = r.me;
            state.room = r.room;
            await idbSet('recovery', { device_id: r.me.id, recovery_token: r.recovery_token });
            if (!state.ended) {
              applyMeUI();
              applyRoomUI();
              clearTimeout(state.reconnectTimer);
              state.reconnectTimer = null;
              state.reconnectDelay = 500;
              connectWS();
            }
            return;
          } catch (re) {
            if (re.code === 'kicked') {
              showEnded('你已被移出房间', '房主已将你移出房间。', { kind: 'kicked' });
              return;
            }
            if (re.status === 401 || re.status === 403) await idbDel('recovery');
          }
        }
        if (!state.ended) showEnded('设备凭证已失效', '请重新扫描房主的二维码加入房间。', { kind: 'expired' });
      }
    } finally {
      sessionCheckInFlight = false;
    }
  }

  function scheduleReconnect() {
    if (state.ended) return;
    clearTimeout(state.reconnectTimer);
    const delay = state.reconnectDelay;
    state.reconnectDelay = Math.min(Math.round(state.reconnectDelay * 1.6), 5000);
    state.reconnectTimer = setTimeout(() => { if (!state.ended) connectWS(); }, delay);
  }

  function sendWS(obj) {
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) return false;
    try { state.ws.send(JSON.stringify(obj)); return true; } catch { return false; }
  }

  function startHeartbeat() {
    stopHeartbeat();
    state.lastPong = Date.now();
    state.heartbeatTimer = setInterval(() => {
      if (!state.ws || state.ws.readyState !== WebSocket.OPEN) return;
      if (Date.now() - state.lastPong > 52000) {
        try { state.ws.close(); } catch { /* ignore */ }
        return;
      }
      sendWS({ type: 'ping' });
    }, 18000);
  }
  function stopHeartbeat() {
    if (state.heartbeatTimer) { clearInterval(state.heartbeatTimer); state.heartbeatTimer = null; }
  }

  function onlineStatusText() {
    if (!state.me) return state.connStatus === 'online' ? '已连接' : (state.connStatus === 'connecting' ? '连接中…' : '连接已断开，正在重连…');
    if (state.connStatus !== 'online') return state.connStatus === 'connecting' ? '连接中…' : '连接已断开，正在重连…';
    return state.me.type === 'host' ? '已连接 · 房主' : `已连接 · ${state.me.nickname}`;
  }

  function setConnStatus(status) {
    state.connStatus = status;
    if (!els.connStatus) return;
    els.connStatus.textContent = onlineStatusText();
    els.connStatus.classList.toggle('online', status === 'online');
    els.connStatus.classList.toggle('offline', status === 'offline');
    const banner = $id('conn-banner');
    if (!banner) return;
    if (status === 'offline') {
      $id('conn-banner-text').textContent = '连接已断开，正在重连…';
      banner.classList.remove('hidden');
    } else if (status === 'connecting') {
      if (state.messages.length > 0) {
        $id('conn-banner-text').textContent = '正在重新连接房间…';
        banner.classList.remove('hidden');
      } else {
        banner.classList.add('hidden');
      }
    } else {
      banner.classList.add('hidden');
    }
  }

  // ---------------------------------------------------------------- events
  function handleEvent(ev) {
    if (!ev || !ev.type) return;
    switch (ev.type) {
      case 'sync': onSync(ev); break;
      case 'message':
        onIncomingMessage(ev.message);
        if (ev.message && ev.message.file) scheduleOverviewRefresh();
        break;
      case 'message_updated':
        onMessageUpdated(ev.message);
        scheduleOverviewRefresh();
        break;
      case 'presence':
        state.online = ev.online || [];
        updateOnlineUI();
        scheduleOverviewRefresh();
        break;
      case 'you_updated': onYouUpdated(ev.me); break;
      case 'room_updated': {
        const prev = state.room || {};
        const next = ev.room || {};
        const prevAnn = (prev.announcement || '').trim();
        const nextAnn = (next.announcement || '').trim();
        state.room = next;
        applyRoomUI();
        if (state.admin.open && state.admin.tab === 'overview') scheduleOverviewRefresh();
        if (prevAnn !== nextAnn) {
          toast(nextAnn ? '聊天室公告已更新' : '聊天室公告已清除');
        } else if (state.admin.open) {
          toast('房间设置已更新');
        }
        break;
      }
      case 'chat_cleared':
        state.messages = [];
        state.hasMore = false;
        renderAllMessages();
        renderPending();
        setUnread(0);
        toast('聊天记录已清空');
        scheduleOverviewRefresh();
        break;
      case 'session_revoked':
        showEnded('你已被移出房间', ev.message || '房主已将你移出房间。', { kind: 'kicked' });
        break;
      case 'server_stopping':
        if (state.me && state.me.type === 'host') {
          showEnded('服务已停止', 'LanRoom 已关闭，可以关闭此页面。', { kind: 'host-stop' });
        } else {
          showEnded('房间已关闭', ev.message || '房主已关闭房间。', { kind: 'closed' });
        }
        break;
      case 'pong':
        state.lastPong = Date.now();
        break;
      case 'error':
        handleWsError(ev);
        break;
      default:
        break;
    }
  }

  function onSync(ev) {
    state.me = ev.me;
    state.room = ev.room;
    state.online = ev.online || [];
    state.messages = Array.isArray(ev.messages) ? ev.messages : [];
    state.hasMore = !!ev.has_more;
    reconcilePending();
    setUnread(0);
    applyMeUI();
    applyRoomUI();
    updateOnlineUI();
    renderAllMessages({ toBottom: true });
    renderPending();
    // First sync after joining: show a new/not-yet-dismissed announcement once for guests.
    if (!state.announcementAutoShown && state.me && state.me.type !== 'host') {
      const ann = announcementText();
      if (ann && annSeenGet() !== ann) {
        state.announcementAutoShown = true;
        openAnnouncementSheet();
      }
    }
    if (state.admin.open) scheduleOverviewRefresh();
  }

  function onYouUpdated(me) {
    if (!me) return;
    const wasMuted = !!(state.me && state.me.muted);
    state.me = me;
    applyMeUI();
    if (me.muted && !wasMuted) {
      cancelAllLocalUploads(true);
      markPendingFailed();
      toast(muteBannerText(me), 'error');
    } else if (!me.muted && wasMuted) {
      toast('禁言已解除，可以继续发言了');
    }
    scheduleOverviewRefresh();
  }

  function handleWsError(ev) {
    if (ev.client_msg_id && state.pending.has(ev.client_msg_id)) {
      const p = state.pending.get(ev.client_msg_id);
      if (p && p.timer) clearTimeout(p.timer);
      state.pending.delete(ev.client_msg_id);
      renderPending();
    }
    toast(ev.message || '操作失败', 'error');
  }

  // ---------------------------------------------------------------- me / room / online UI
  function applyMeUI() {
    const me = state.me;
    if (!els.connStatus) return;
    setConnStatus(state.connStatus);
    const adminBtn = $id('btn-admin');
    const isHost = !!(me && me.type === 'host');
    adminBtn.classList.toggle('hidden', !isHost);
    adminBtn.disabled = false;
    const muted = !!(me && me.muted);
    const banner = $id('muted-banner');
    banner.classList.toggle('hidden', !muted);
    if (muted) banner.textContent = muteBannerText(me);
    const input = els.msgInput;
    const attach = $id('btn-attach');
    const send = $id('btn-send');
    input.disabled = muted;
    attach.disabled = muted;
    send.disabled = muted;
    if (muted) closeAttachSheet(false);
    input.placeholder = muted ? '你已被禁言…' : '输入消息…';
    input.closest('.composer').classList.toggle('disabled', muted);
    const hint = $id('composer-hint');
    hint.textContent = muted ? '禁言期间不能发送消息、图片或文件' : 'Enter 发送 · Shift+Enter 换行 · 支持拖拽/粘贴文件';
    updateSendButtonState();
  }

  function applyRoomUI() {
    const room = state.room || {};
    $id('room-title').textContent = room.name || 'LanRoom';
    renderAnnouncement();
    if (!state.unread) document.title = room.name ? `${room.name} · LanRoom` : 'LanRoom';
  }

  // ----- pinned announcement: zero-height header trigger + sheet/modal -----
  function announcementText() {
    return String((state.room && state.room.announcement) || '').trim();
  }

  function renderAnnouncement() {
    const btn = $id('btn-announcement');
    if (!btn) return;
    const text = announcementText();
    const has = !!text;
    btn.classList.toggle('hidden', !has);
    if (!has) {
      state.seenAnnouncement = '';
      annSeenSet('');
      closeAnnouncementSheet(false);
      $id('announce-dot').classList.add('hidden');
      return;
    }
    const sheetOpen = !$id('announcement-sheet').classList.contains('hidden');
    if (sheetOpen) {
      // If the announcement changes while the sheet is open, refresh it in place.
      state.seenAnnouncement = text;
      annSeenSet(text);
      fillAnnouncementSheet();
    }
    $id('announce-dot').classList.toggle('hidden', state.seenAnnouncement === text);
  }

  function fillAnnouncementSheet() {
    const text = announcementText();
    const textEl = $id('announcement-sheet-text');
    textEl.replaceChildren();
    appendLinkified(textEl, text);
    const isHost = !!(state.me && state.me.type === 'host');
    $id('announcement-sheet-edit').classList.toggle('hidden', !isHost);
    textEl.scrollTop = 0;
  }

  function openAnnouncementSheet() {
    const text = announcementText();
    if (!text) return;
    fillAnnouncementSheet();
    state.seenAnnouncement = text;
    annSeenSet(text);
    $id('announce-dot').classList.add('hidden');
    $id('announcement-backdrop').classList.remove('hidden');
    $id('announcement-sheet').classList.remove('hidden');
    requestAnimationFrame(() => { try { $id('announcement-sheet-x').focus({ preventScroll: true }); } catch { /* ignore */ } });
  }

  function closeAnnouncementSheet(returnFocus = false) {
    const sheet = $id('announcement-sheet');
    if (!sheet || sheet.classList.contains('hidden')) return;
    sheet.classList.add('hidden');
    $id('announcement-backdrop').classList.add('hidden');
    if (returnFocus) { try { $id('btn-announcement').focus({ preventScroll: true }); } catch { /* ignore */ } }
  }

  function editAnnouncementFromSheet() {
    if (!state.me || state.me.type !== 'host') return;
    closeAnnouncementSheet(false);
    state.admin.focusAnnouncement = true;
    openAdminDrawer('overview');
  }

  function updateSendButtonState() {
    const btn = $id('btn-send');
    if (!btn) return;
    const muted = !!(state.me && state.me.muted);
    btn.disabled = muted || !els.msgInput || !els.msgInput.value.trim();
  }

  function updateOnlineUI() {
    const n = state.online.length;
    $id('online-count').textContent = String(n);
    const sub = $id('online-sub');
    if (sub) sub.textContent = n ? `当前 ${n} 人在线` : '当前无人在线';
    if (!$id('online-drawer').classList.contains('hidden')) renderOnlineList();
  }

  function setUnread(n) {
    state.unread = n;
    const room = state.room || {};
    document.title = n > 0 ? `(${n}) ${room.name || 'LanRoom'} · LanRoom` : (room.name ? `${room.name} · LanRoom` : 'LanRoom');
  }

  // ---------------------------------------------------------------- message rendering
  function avatarClassAndText(type, id, nickname) {
    if (type === 'host') return { cls: 'avatar host', text: '房' };
    let hash = 0;
    const s = `${id || ''}:${nickname || ''}`;
    for (let i = 0; i < s.length; i++) hash = (hash * 31 + s.charCodeAt(i)) >>> 0;
    const chars = Array.from((nickname || '').trim());
    let ch = chars.length ? chars[0] : '访';
    if (ch === '房' && nickname === '房主') ch = '房';
    return { cls: `avatar c${hash % 6}`, text: ch.toUpperCase() };
  }

  function avatarEl(type, id, nickname) {
    const info = avatarClassAndText(type, id, nickname);
    return h('div', { class: info.cls, text: info.text });
  }

  function isMine(msg) {
    return !!(state.me && msg && msg.sender_type === state.me.type && msg.sender_id === state.me.id);
  }

  function appendLinkified(container, text) {
    const re = /https?:\/\/[^\s<>"']+/g;
    let last = 0;
    let m;
    while ((m = re.exec(text)) !== null) {
      let url = m[0];
      let trailing = '';
      while (/[.,;:!?)\]}，。；：！？）】》]$/.test(url)) {
        trailing = url.slice(-1) + trailing;
        url = url.slice(0, -1);
      }
      if (m.index > last) container.appendChild(document.createTextNode(text.slice(last, m.index)));
      if (url.length > 0) {
        container.appendChild(h('a', { href: url, target: '_blank', rel: 'noopener noreferrer', text: url }));
      }
      if (trailing) container.appendChild(document.createTextNode(trailing));
      last = m.index + m[0].length;
    }
    if (last < text.length) container.appendChild(document.createTextNode(text.slice(last)));
  }

  function fileIsUnavailable(f) {
    if (!f) return true;
    if (f.deleted) return true;
    return f.expires_at != null && f.expires_at <= Date.now();
  }

  function fileBubble(msg) {
    const f = msg.file;
    const deleted = fileIsUnavailable(f);
    const wrap = h('div', { class: 'msg-bubble file-bubble' });
    const card = h('div', { class: `file-card${deleted ? ' deleted' : ''}` });
    card.appendChild(h('div', { class: 'file-icon' }, icon(f && f.kind === 'image' ? 'image' : 'file', 21)));
    const info = h('div', { class: 'file-info' });
    info.appendChild(h('div', { class: 'file-name', text: f ? f.name : '文件' }));
    const meta = h('div', { class: 'file-meta' });
    if (deleted) {
      meta.appendChild(h('span', { text: '已过期或已删除' }));
    } else {
      meta.appendChild(h('span', { text: fmtBytes(f.size) }));
      meta.appendChild(h('span', { text: expiryLabel(f.expires_at) }));
    }
    info.appendChild(meta);
    card.appendChild(info);
    if (!deleted && f) {
      card.appendChild(h('a', {
        class: 'btn small file-download',
        href: `/api/files/${enc(f.id)}`,
        attrs: { download: f.name, title: `下载 ${f.name}` },
      }, icon('download', 15), '下载'));
    }
    wrap.appendChild(card);
    return wrap;
  }

  function imageBubble(msg) {
    const f = msg.file;
    const wrap = h('div', { class: 'msg-bubble image-bubble' });
    const originalSrc = `/api/files/${enc(f.id)}?inline=1`;
    const thumbSrc = `/api/files/${enc(f.id)}/thumb`;
    const img = h('img', { alt: f.name, loading: 'lazy', draggable: 'false' });
    if (f.has_thumb) img.src = thumbSrc; else img.src = originalSrc;
    img.addEventListener('error', () => {
      if (f.has_thumb && img.src.includes('/thumb') && !img.dataset.fellBack) {
        img.dataset.fellBack = '1';
        img.src = originalSrc;
        return;
      }
      const replacement = fileBubble(msg);
      if (wrap.isConnected) wrap.replaceWith(replacement);
    });
    const btn = h('button', {
      class: 'img-btn', type: 'button', title: `查看原图：${f.name}`, attrs: { 'aria-label': `查看图片 ${f.name}` },
      on: { click: () => openLightbox(f) },
    }, img);
    wrap.appendChild(btn);
    return wrap;
  }

  function messageEl(msg) {
    const mine = isMine(msg);
    const row = h('div', { class: `msg-row${mine ? ' own' : ''}`, dataset: { seq: String(msg.seq) } });
    if (!mine) row.appendChild(avatarEl(msg.sender_type, msg.sender_id, msg.sender_name));
    const col = h('div', { class: 'msg-col' });
    if (!mine) {
      const author = h('div', { class: 'msg-author' });
      author.appendChild(h('span', { class: 'name', text: msg.sender_name || (msg.sender_type === 'host' ? '房主' : '成员') }));
      if (msg.sender_type === 'host') author.appendChild(h('span', { class: 'badge', text: '房主' }));
      col.appendChild(author);
    }
    if (msg.deleted) {
      col.appendChild(h('div', { class: 'msg-bubble deleted', text: '消息已删除' }));
    } else if (msg.file && msg.file.kind === 'image' && (msg.kind === 'image' || msg.kind === 'file') && !fileIsUnavailable(msg.file)) {
      col.appendChild(imageBubble(msg));
    } else if (msg.kind === 'file' || msg.kind === 'image' || msg.file) {
      col.appendChild(fileBubble(msg));
    } else {
      const bubble = h('div', { class: 'msg-bubble' });
      appendLinkified(bubble, msg.text || '');
      col.appendChild(bubble);
    }
    const foot = h('div', { class: 'msg-foot' });
    foot.appendChild(h('span', { class: 'msg-time', text: fmtTime(msg.created_at) }));
    const canDelete = !msg.deleted && state.me && (state.me.type === 'host' || mine);
    if (canDelete) {
      foot.appendChild(h('button', {
        class: 'msg-action', type: 'button', text: '删除',
        on: { click: () => deleteMessage(msg) },
      }));
    }
    col.appendChild(foot);
    row.appendChild(col);
    return row;
  }

  function pendingEl(p) {
    const row = h('div', { class: 'msg-row own pending-row', dataset: { pending: p.id } });
    const col = h('div', { class: 'msg-col' });
    const bubble = h('div', { class: 'msg-bubble' });
    appendLinkified(bubble, p.text);
    col.appendChild(bubble);
    const foot = h('div', { class: 'msg-foot' });
    foot.appendChild(h('span', { class: 'msg-time', text: fmtTime(p.createdAt) }));
    if (p.status === 'sending') {
      foot.appendChild(h('span', { text: '发送中…' }));
    } else {
      foot.appendChild(h('span', { class: 'pending-error', text: '发送失败' }));
      foot.appendChild(h('span', { class: 'pending-actions' },
        h('button', { class: 'link-btn', type: 'button', text: '重试', on: { click: () => retryPending(p.id) } }),
        h('button', { class: 'link-btn', type: 'button', text: '删除', on: { click: () => dismissPending(p.id) } }),
      ));
    }
    col.appendChild(foot);
    row.appendChild(col);
    return row;
  }

  function ensurePendingBox() {
    if (!pendingBox) pendingBox = h('div', { id: 'pending-messages' });
    return pendingBox;
  }

  function renderPending() {
    const box = ensurePendingBox();
    box.replaceChildren();
    for (const p of state.pending.values()) box.appendChild(pendingEl(p));
    updateEmptyState();
  }

  function updateEmptyState() {
    const empty = $id('empty-chat');
    if (!empty) return;
    const isEmpty = state.messages.length === 0 && state.pending.size === 0;
    empty.classList.toggle('hidden', !isEmpty);
    const lm = $id('load-more-wrap');
    if (lm) lm.classList.toggle('hidden', !(state.hasMore && state.messages.length > 0));
    const btn = $id('btn-load-more');
    if (btn) {
      btn.disabled = state.loadingOlder;
      btn.textContent = state.loadingOlder ? '加载中…' : '加载更早的消息';
    }
  }

  function sortedMessages() {
    // keep in ascending seq order; cheap insertion sort in case of minor out-of-order inserts
    const arr = state.messages;
    for (let i = 1; i < arr.length; i++) {
      const v = arr[i];
      let j = i - 1;
      while (j >= 0 && arr[j].seq > v.seq) { arr[j + 1] = arr[j]; j--; }
      arr[j + 1] = v;
    }
    return arr;
  }

  function renderAllMessages({ toBottom = false, preserveScroll = false } = {}) {
    const wrap = els.messagesWrap;
    const container = $id('messages');
    const prevHeight = wrap.scrollHeight;
    const prevTop = wrap.scrollTop;
    const box = ensurePendingBox();
    const frag = document.createDocumentFragment();
    sortedMessages();
    for (const msg of state.messages) frag.appendChild(messageEl(msg));
    frag.appendChild(box);
    container.replaceChildren(frag);
    updateEmptyState();
    if (toBottom) {
      requestAnimationFrame(() => scrollToBottom());
    } else if (preserveScroll) {
      requestAnimationFrame(() => { wrap.scrollTop = wrap.scrollHeight - prevHeight + prevTop; });
    }
  }

  function appendMessageDom(msg) {
    const container = $id('messages');
    const box = ensurePendingBox();
    container.insertBefore(messageEl(msg), box);
    updateEmptyState();
  }

  function replaceMessageDom(msg) {
    const container = $id('messages');
    const node = container.querySelector(`.msg-row[data-seq="${msg.seq}"]`);
    if (node) node.replaceWith(messageEl(msg));
    else if (msg && msg.seq) {
      // not currently rendered; ignore
    }
  }

  function onIncomingMessage(msg) {
    if (!msg || !msg.seq) return;
    const existing = state.messages.find((m) => m.seq === msg.seq);
    if (existing) {
      state.messages[state.messages.indexOf(existing)] = msg;
      replaceMessageDom(msg);
      return;
    }
    const nearBottom = isNearBottom();
    const mine = isMine(msg);
    state.messages.push(msg);
    sortedMessages();
    if (mine && msg.client_msg_id && state.pending.has(msg.client_msg_id)) {
      const p = state.pending.get(msg.client_msg_id);
      if (p && p.timer) clearTimeout(p.timer);
      state.pending.delete(msg.client_msg_id);
      renderPending();
    }
    const isLast = state.messages[state.messages.length - 1].seq === msg.seq;
    if (isLast) appendMessageDom(msg);
    else renderAllMessages({ preserveScroll: true });
    if (mine || nearBottom) {
      requestAnimationFrame(() => scrollToBottom());
      if (mine) setUnread(0);
    } else if (!document.hidden) {
      setUnread(state.unread + 1);
    } else {
      setUnread(state.unread + 1);
    }
  }

  function onMessageUpdated(msg) {
    if (!msg || !msg.seq) return;
    const idx = state.messages.findIndex((m) => m.seq === msg.seq);
    if (idx === -1) {
      // A message we don't currently render (older than loaded window) was updated; ignore.
      return;
    }
    state.messages[idx] = msg;
    replaceMessageDom(msg);
  }

  function isNearBottom() {
    const wrap = els.messagesWrap;
    if (!wrap) return true;
    return wrap.scrollHeight - wrap.scrollTop - wrap.clientHeight < 150;
  }

  function scrollToBottom() {
    const wrap = els.messagesWrap;
    if (!wrap) return;
    wrap.scrollTop = wrap.scrollHeight;
  }

  async function loadOlder() {
    if (state.loadingOlder || !state.hasMore || state.messages.length === 0) return;
    state.loadingOlder = true;
    updateEmptyState();
    try {
      const before = state.messages[0].seq;
      const data = await api(`/api/messages?before_seq=${before}&limit=${50}`);
      const existing = new Set(state.messages.map((m) => m.seq));
      const older = (data.messages || []).filter((m) => !existing.has(m.seq));
      state.hasMore = !!data.has_more;
      if (older.length > 0) {
        state.messages = older.concat(state.messages);
        renderAllMessages({ preserveScroll: true });
      } else {
        updateEmptyState();
      }
    } catch (e) {
      toast(e.message || '加载历史消息失败', 'error');
    } finally {
      state.loadingOlder = false;
      updateEmptyState();
    }
  }

  async function deleteMessage(msg) {
    const fileMsg = !!msg.file;
    const text = fileMsg ? '确定删除这条文件消息及其文件吗？文件将从房间中移除，无法恢复。' : '确定删除这条消息吗？';
    if (!window.confirm(text)) return;
    try {
      const res = await api(`/api/messages/${msg.seq}`, { method: 'DELETE' });
      if (res && res.message) onMessageUpdated(res.message);
    } catch (e) {
      if (e.code === 'kicked' || e.status === 401) { handleSessionLost(e); return; }
      toast(e.message || '删除失败', 'error');
    }
  }

  function handleSessionLost(e) {
    if (e && e.code === 'kicked') {
      showEnded('你已被移出房间', '房主已将你移出房间。', { kind: 'kicked' });
    } else if (state.me && state.me.type === 'host') {
      toast('管理会话已失效，请重新运行 LanRoom 打开控制台', 'error');
      closeAdminDrawer();
    } else {
      showEnded('设备凭证已失效', '请重新扫描房主的二维码加入房间。', { kind: 'expired' });
    }
  }

  // ---------------------------------------------------------------- text composer / pending
  function autoGrowInput() {
    const input = els.msgInput;
    if (!input) return;
    input.style.height = 'auto';
    input.style.height = `${Math.min(input.scrollHeight, 132)}px`;
  }

  function clearPendingTimer(p) {
    if (p && p.timer) { clearTimeout(p.timer); p.timer = null; }
  }

  function sendPending(p) {
    if (!state.wsConnected) { toast('连接已断开，正在重连…'); return false; }
    if (!state.me || state.me.muted) { toast(state.me && state.me.muted ? '你已被禁言，暂时无法发送消息' : '尚未加入房间'); return false; }
    clearPendingTimer(p);
    p.status = 'sending';
    p.timer = setTimeout(() => {
      const cur = state.pending.get(p.id);
      if (cur && cur.status === 'sending') {
        cur.status = 'failed';
        cur.timer = null;
        renderPending();
      }
    }, 12000);
    renderPending();
    const sent = sendWS({ type: 'send', client_msg_id: p.id, text: p.text });
    if (!sent) {
      clearPendingTimer(p);
      p.status = 'failed';
      renderPending();
      return false;
    }
    requestAnimationFrame(() => scrollToBottom());
    return true;
  }

  function sendText() {
    const input = els.msgInput;
    if (!input) return;
    const text = input.value.replace(/\r\n/g, '\n').trim();
    if (!text) return;
    if (!state.me || state.me.muted) { toast('你已被禁言，暂时无法发送消息'); return; }
    if (!state.wsConnected) { toast('连接已断开，正在重连，请稍候再发送'); return; }
    if (text.length > 2000) { toast('消息过长（最多 2000 字）', 'error'); return; }
    const id = genId();
    const p = { id, text, createdAt: Date.now(), status: 'sending', timer: null };
    state.pending.set(id, p);
    input.value = '';
    autoGrowInput();
    updateSendButtonState();
    sendPending(p);
  }

  function retryPending(id) {
    const p = state.pending.get(id);
    if (!p) return;
    sendPending(p);
  }

  function dismissPending(id) {
    const p = state.pending.get(id);
    if (p) clearPendingTimer(p);
    state.pending.delete(id);
    renderPending();
  }

  function markPendingFailed() {
    let changed = false;
    for (const p of state.pending.values()) {
      if (p.status === 'sending') {
        clearPendingTimer(p);
        p.status = 'failed';
        changed = true;
      }
    }
    if (changed) renderPending();
  }

  function reconcilePending() {
    const ids = new Set(state.messages.filter((m) => isMine(m) && m.client_msg_id).map((m) => m.client_msg_id));
    for (const [id, p] of state.pending) {
      if (ids.has(id)) { clearPendingTimer(p); state.pending.delete(id); }
    }
  }

  // ---------------------------------------------------------------- uploads
  function isImageFile(file) {
    const t = (file.type || '').toLowerCase();
    if (ALLOWED_IMAGE_TYPES.has(t)) return true;
    return !!t ? false : IMAGE_EXT_RE.test(file.name || '');
  }

  function makeThumb(file) {
    return new Promise((resolve) => {
      let url;
      try { url = URL.createObjectURL(file); } catch { resolve(null); return; }
      const img = new Image();
      let done = false;
      let timer = null;
      const finish = (v) => {
        if (done) return;
        done = true;
        if (timer) clearTimeout(timer);
        try { URL.revokeObjectURL(url); } catch { /* ignore */ }
        resolve(v);
      };
      timer = setTimeout(() => finish(null), 8000);
      img.onload = () => {
        try {
          const w = img.naturalWidth, h = img.naturalHeight;
          if (!w || !h) { finish(null); return; }
          const max = 480;
          const scale = Math.min(1, max / Math.max(w, h));
          const tw = Math.max(1, Math.round(w * scale));
          const th = Math.max(1, Math.round(h * scale));
          const canvas = document.createElement('canvas');
          canvas.width = tw; canvas.height = th;
          const ctx = canvas.getContext('2d');
          if (!ctx) { finish(null); return; }
          ctx.fillStyle = '#ffffff';
          ctx.fillRect(0, 0, tw, th);
          ctx.drawImage(img, 0, 0, tw, th);
          canvas.toBlob((blob) => {
            if (blob && blob.size > 0 && blob.size <= MAX_THUMB_SIZE) finish(blob);
            else finish(null);
          }, 'image/jpeg', 0.74);
        } catch { finish(null); }
      };
      img.onerror = () => finish(null);
      img.src = url;
    });
  }

  function activeUploadsCount() {
    return state.uploads.filter((u) => u.status === 'preparing' || u.status === 'uploading').length;
  }

  function enqueueFiles(fileList) {
    const files = Array.from(fileList || []);
    if (!files.length) return;
    if (!state.me) return;
    if (state.me.muted) { toast('你已被禁言，无法上传文件'); return; }
    if (state.ended) return;
    const limit = state.room && state.room.max_file_size ? state.room.max_file_size : 0;
    let queued = 0;
    for (const file of files) {
      if (!file) continue;
      if (limit > 0 && file.size > limit) {
        toast(`「${file.name || '文件'}」超过单文件上限 ${fmtBytes(limit)}`, 'error');
        continue;
      }
      const item = {
        localId: `u${++state.uploadSeq}`,
        file,
        name: file.name || 'file',
        size: file.size,
        kind: isImageFile(file) ? 'image' : 'file',
        status: 'queued',
        uploadId: null,
        serverChunkSize: 0,
        totalChunks: 0,
        received: new Set(),
        uploadedBytes: 0,
        loadedInChunk: 0,
        currentChunkTotal: 0,
        thumbBlob: null,
        thumbUploaded: false,
        xhr: null,
        cancelled: false,
        retries: 0,
        error: null,
      };
      state.uploads.push(item);
      queued++;
    }
    if (queued) {
      renderUploadQueue();
      pumpUploads();
    }
  }

  function pumpUploads() {
    if (state.ended) return;
    while (activeUploadsCount() < MAX_ACTIVE_UPLOADS) {
      const next = state.uploads.find((u) => u.status === 'queued');
      if (!next) break;
      next.status = 'preparing';
      runUpload(next); // deliberately not awaited
      renderUploadQueue();
    }
  }

  function nextMissingIndex(item) {
    for (let i = 0; i < item.totalChunks; i++) {
      if (!item.received.has(i)) return i;
    }
    return item.totalChunks;
  }

  function calcUploadedBytes(item) {
    let total = 0;
    for (const idx of item.received) {
      const start = idx * item.serverChunkSize;
      total += Math.max(0, Math.min(item.size, start + item.serverChunkSize) - start);
    }
    return total;
  }

  function uploadProgress(item) {
    if (!item.size) return item.status === 'preparing' ? 0 : (item.uploadedBytes > 0 ? 1 : 0);
    const inChunk = (item.status === 'uploading') ? (item.loadedInChunk || 0) : 0;
    const v = (item.uploadedBytes + inChunk) / item.size;
    return Math.max(0, Math.min(1, v));
  }

  function uploadStatusLabel(item) {
    if (item.status === 'queued') return '等待上传';
    if (item.status === 'preparing') return '正在处理…';
    if (item.status === 'uploading') return '上传中…';
    if (item.status === 'failed') return item.error || '上传失败';
    return '';
  }

  function updateUploadProgressUI(item) {
    if (!els.uploadQueue) return;
    const row = els.uploadQueue.querySelector(`[data-upload-id="${item.localId}"]`);
    if (!row) return;
    const ratio = uploadProgress(item);
    const fill = row.querySelector('.progress-fill');
    if (fill) fill.style.width = `${(ratio * 100).toFixed(1)}%`;
    const pct = row.querySelector('.upload-percent');
    if (pct) pct.textContent = `${Math.round(ratio * 100)}%`;
  }

  function renderUploadQueue() {
    const box = els.uploadQueue;
    if (!box) return;
    if (!state.uploads.length) {
      box.classList.add('hidden');
      box.replaceChildren();
      return;
    }
    box.classList.remove('hidden');
    const frag = document.createDocumentFragment();
    for (const item of state.uploads) {
      const ratio = uploadProgress(item);
      const isFailed = item.status === 'failed';
      const row = h('div', { class: `upload-item${isFailed ? ' failed' : ''}`, dataset: { uploadId: item.localId } });
      row.appendChild(h('div', { class: 'upload-kind' }, icon(item.kind === 'image' ? 'image' : 'file', 18)));
      const main = h('div', { class: 'upload-main' });
      main.appendChild(h('div', { class: 'upload-name', text: item.name, title: item.name }));
      const sub = h('div', { class: 'upload-sub' });
      sub.appendChild(h('span', { class: 'upload-status', text: uploadStatusLabel(item), title: uploadStatusLabel(item) }));
      sub.appendChild(h('span', { class: 'upload-percent', text: `${Math.round(ratio * 100)}%` }));
      main.appendChild(sub);
      const track = h('div', { class: 'progress-track' });
      track.appendChild(h('div', { class: 'progress-fill', style: { width: `${(ratio * 100).toFixed(1)}%` } }));
      main.appendChild(track);
      row.appendChild(main);
      const actions = h('div', { class: 'upload-actions' });
      if (isFailed) {
        actions.appendChild(h('button', { class: 'link-btn', type: 'button', text: '重试', on: { click: () => retryUpload(item) } }));
        actions.appendChild(h('button', {
          class: 'icon-btn small danger', type: 'button', title: '移除', attrs: { 'aria-label': '移除上传任务' },
          on: { click: () => removeUpload(item, true) },
        }, icon('x', 15)));
      } else {
        actions.appendChild(h('button', {
          class: 'icon-btn small', type: 'button', title: '取消上传', attrs: { 'aria-label': '取消上传' },
          on: { click: () => cancelUpload(item) },
        }, icon('x', 16)));
      }
      row.appendChild(actions);
      frag.appendChild(row);
    }
    box.replaceChildren(frag);
  }

  function removeUpload(item, cancelRemote) {
    const idx = state.uploads.indexOf(item);
    if (idx !== -1) state.uploads.splice(idx, 1);
    if (cancelRemote && item.uploadId) cancelRemoteUpload(item.uploadId);
    if (item.xhr) { try { item.xhr.abort(); } catch { /* ignore */ } item.xhr = null; }
    renderUploadQueue();
    pumpUploads();
  }

  function cancelRemoteUpload(uploadId) {
    if (!uploadId) return;
    try {
      fetch(`/api/uploads/${enc(uploadId)}`, {
        method: 'DELETE', headers: { 'X-LanRoom': '1' }, credentials: 'same-origin', keepalive: true,
      }).catch(() => {});
    } catch { /* ignore */ }
  }

  function cancelUpload(item) {
    item.cancelled = true;
    if (item.uploadId && (item.status === 'uploading' || item.status === 'preparing' || item.status === 'failed')) {
      cancelRemoteUpload(item.uploadId);
    }
    removeUpload(item, false);
  }

  function retryUpload(item) {
    if (item.uploadId) cancelRemoteUpload(item.uploadId);
    item.uploadId = null;
    item.serverChunkSize = 0;
    item.totalChunks = 0;
    item.received = new Set();
    item.uploadedBytes = 0;
    item.loadedInChunk = 0;
    item.currentChunkTotal = 0;
    item.thumbUploaded = false;
    item.retries = 0;
    item.error = null;
    item.cancelled = false;
    item.xhr = null;
    item.status = 'queued';
    renderUploadQueue();
    pumpUploads();
  }

  function cancelAllLocalUploads(notifyRemote = false) {
    for (const item of state.uploads) {
      item.cancelled = true;
      if (item.xhr) { try { item.xhr.abort(); } catch { /* ignore */ } item.xhr = null; }
      if (notifyRemote && item.uploadId) cancelRemoteUpload(item.uploadId);
    }
    state.uploads = [];
    renderUploadQueue();
  }

  function uploadChunkXHR(item, index, blob) {
    return new Promise((resolve, reject) => {
      const xhr = new XMLHttpRequest();
      item.xhr = xhr;
      let settled = false;
      const settle = (fn, arg) => {
        if (settled) return;
        settled = true;
        if (item.xhr === xhr) item.xhr = null;
        fn(arg);
      };
      xhr.open('PUT', `/api/uploads/${enc(item.uploadId)}/chunks/${index}`, true);
      xhr.timeout = 10 * 60 * 1000;
      xhr.setRequestHeader('X-LanRoom', '1');
      xhr.setRequestHeader('Content-Type', 'application/octet-stream');
      xhr.upload.onprogress = (ev) => {
        if (item.cancelled) return;
        if (ev.lengthComputable) {
          item.loadedInChunk = ev.loaded;
          item.currentChunkTotal = ev.total || blob.size;
          updateUploadProgressUI(item);
        }
      };
      xhr.onload = () => {
        if (xhr.status >= 200 && xhr.status < 300) { settle(resolve); return; }
        let err;
        try {
          const j = JSON.parse(xhr.responseText || '{}');
          err = Object.assign(new Error(j.message || `上传失败（${xhr.status}）`), { status: xhr.status, code: j.error || '' });
        } catch {
          err = Object.assign(new Error(`上传失败（${xhr.status}）`), { status: xhr.status, code: '' });
        }
        settle(reject, err);
      };
      xhr.onerror = () => settle(reject, Object.assign(new Error('网络中断'), { status: 0, code: 'network' }));
      xhr.onabort = () => settle(reject, Object.assign(new Error('已取消'), { status: 0, code: 'aborted' }));
      xhr.ontimeout = () => settle(reject, Object.assign(new Error('上传超时'), { status: 0, code: 'timeout' }));
      xhr.send(blob);
    });
  }

  async function uploadThumbXHR(item) {
    const xhr = new XMLHttpRequest();
    item.xhr = xhr;
    try {
      await new Promise((resolve, reject) => {
        let settled = false;
        const settle = (fn, arg) => { if (settled) return; settled = true; if (item.xhr === xhr) item.xhr = null; fn(arg); };
        xhr.open('PUT', `/api/uploads/${enc(item.uploadId)}/thumb`, true);
        xhr.timeout = 60000;
        xhr.setRequestHeader('X-LanRoom', '1');
        xhr.setRequestHeader('Content-Type', 'image/jpeg');
        xhr.onload = () => (xhr.status >= 200 && xhr.status < 300) ? settle(resolve) : settle(reject, new Error('缩略图上传失败'));
        xhr.onerror = () => settle(reject, new Error('缩略图网络错误'));
        xhr.onabort = () => settle(reject, new Error('已取消'));
        xhr.ontimeout = () => settle(reject, new Error('缩略图上传超时'));
        xhr.send(item.thumbBlob);
      });
    } catch { /* thumbnail is optional */ }
  }

  function isFatalUploadError(err) {
    if (!err) return false;
    if (err.code === 'muted' || err.code === 'kicked' || err.code === 'unauthorized') return true;
    return [400, 401, 403, 404, 409, 410, 413, 416, 507].includes(err.status);
  }

  async function runUpload(item) {
    try {
      if (item.kind === 'image' && !item.thumbBlob) {
        const thumb = await makeThumb(item.file);
        if (item.cancelled) return;
        if (thumb) item.thumbBlob = thumb; else item.kind = 'file';
      }
      if (item.cancelled) return;
      if (!state.me || state.me.muted) {
        throw Object.assign(new Error(state.me && state.me.muted ? '你已被禁言，无法上传文件' : '尚未加入房间'), { code: 'muted', status: 403 });
      }
      const init = await api('/api/uploads', {
        method: 'POST',
        json: {
          name: item.name, size: item.size, mime: item.file.type || '', kind: item.kind,
          thumb_size: item.thumbBlob ? item.thumbBlob.size : 0,
        },
      });
      if (item.cancelled) { if (init && init.upload_id) cancelRemoteUpload(init.upload_id); return; }
      item.uploadId = init.upload_id;
      item.serverChunkSize = init.chunk_size;
      item.totalChunks = init.total_chunks;
      item.received = new Set();
      item.uploadedBytes = 0;
      item.loadedInChunk = 0;
      item.retries = 0;
      item.status = 'uploading';
      renderUploadQueue();

      // Upload chunks in order; on transient failure re-query the bitmap and resume only missing chunks.
      while (true) {
        if (item.cancelled) { cancelRemoteUpload(item.uploadId); return; }
        const index = nextMissingIndex(item);
        if (index >= item.totalChunks) break;
        const start = index * item.serverChunkSize;
        const end = Math.min(item.size, start + item.serverChunkSize);
        const blob = item.file.slice(start, end);
        item.loadedInChunk = 0;
        item.currentChunkTotal = blob.size;
        try {
          await uploadChunkXHR(item, index, blob);
          if (item.cancelled) return;
          if (!item.received.has(index)) {
            item.received.add(index);
            item.uploadedBytes = calcUploadedBytes(item);
          }
          item.loadedInChunk = 0;
          item.retries = 0;
          updateUploadProgressUI(item);
        } catch (err) {
          if (item.cancelled) return;
          if (isFatalUploadError(err)) {
            if (err.status === 404 || err.status === 410 || err.code === 'upload_not_found' || err.code === 'upload_closed') {
              throw Object.assign(new Error('上传会话已失效，请点击重试'), { status: err.status, code: 'upload_expired' });
            }
            throw err;
          }
          item.retries++;
          item.loadedInChunk = 0;
          if (item.retries > UPLOAD_RETRY_LIMIT) throw err;
          const rowSub = els.uploadQueue && els.uploadQueue.querySelector(`[data-upload-id="${item.localId}"] .upload-status`);
          if (rowSub) rowSub.textContent = `网络波动，正在恢复（${item.retries}/${UPLOAD_RETRY_LIMIT}）…`;
          await sleep(450 * item.retries);
          if (item.cancelled) return;
          try {
            const st = await api(`/api/uploads/${enc(item.uploadId)}`);
            item.received = new Set(st.received || []);
            item.uploadedBytes = calcUploadedBytes(item);
            updateUploadProgressUI(item);
          } catch (se) {
            if (se.status === 404 || se.status === 410) {
              throw Object.assign(new Error('上传会话已失效，请点击重试'), { status: se.status, code: 'upload_expired' });
            }
            if (isFatalUploadError(se)) throw se;
          }
        }
      }
      if (item.cancelled) { cancelRemoteUpload(item.uploadId); return; }
      if (item.thumbBlob && !item.thumbUploaded) {
        await uploadThumbXHR(item);
        item.thumbUploaded = true;
      }
      if (item.cancelled) { cancelRemoteUpload(item.uploadId); return; }
      const res = await api(`/api/uploads/${enc(item.uploadId)}/complete`, { method: 'POST' });
      // Remove the completed queue row and show the resulting message immediately (WS event is idempotent).
      removeUpload(item, false);
      if (res && res.message) onIncomingMessage(res.message);
    } catch (err) {
      if (item.cancelled) return;
      item.status = 'failed';
      item.error = (err && err.message) || '上传失败';
      item.xhr = null;
      if (err && err.code === 'kicked') {
        showEnded('你已被移出房间', '房主已将你移出房间。', { kind: 'kicked' });
        return;
      }
      if (err && err.code === 'unauthorized') {
        checkSessionOnDisconnect();
      }
      renderUploadQueue();
      if (err && (err.code === 'muted' || err.code === 'kicked')) {
        // State will also be updated via WS you_updated / session_revoked.
      }
    } finally {
      pumpUploads();
    }
  }

  // ---------------------------------------------------------------- mobile attachment sheet
  // On phones the paperclip opens an explicit chooser: Gallery media (image/*,video/*) or
  // "全部文件" (no accept => system Files/document picker). This avoids mobile browsers that
  // only surface a photo picker when a plain file input is clicked, and makes the intent clear.
  function openAttachSheet() {
    if (!state.me || state.ended) return;
    if (state.me.muted) { toast('你已被禁言，无法上传文件'); return; }
    const sheet = $id('attach-sheet');
    const backdrop = $id('attach-backdrop');
    const hint = $id('attach-sheet-hint');
    const inApp = isInAppBrowser();
    hint.classList.toggle('inapp', inApp);
    if (inApp) {
      hint.textContent = '检测到你正在微信 / QQ 等内置浏览器中打开，它可能只允许选择图片或视频。若“全部文件”里仍只有图片/视频，请改用系统相机重新扫描房主的二维码，或把房主控制台里的邀请链接复制到系统浏览器打开。';
    } else {
      hint.textContent = '“图片 / 视频”会打开相册；文档、压缩包、音频等请点“全部文件”。如果系统选择器仍只显示图片/视频，请切换选择器里的“文件 / 浏览 / 文档”来源，或用系统浏览器重新打开本页。';
    }
    backdrop.classList.remove('hidden');
    sheet.classList.remove('hidden');
    requestAnimationFrame(() => { try { $id('pick-media').focus({ preventScroll: true }); } catch { /* ignore */ } });
  }

  function closeAttachSheet(returnFocus = false) {
    const sheet = $id('attach-sheet');
    if (!sheet || sheet.classList.contains('hidden')) return;
    sheet.classList.add('hidden');
    $id('attach-backdrop').classList.add('hidden');
    if (returnFocus) { try { $id('btn-attach').focus({ preventScroll: true }); } catch { /* ignore */ } }
  }

  function pickFromInput(inputId) {
    closeAttachSheet(false);
    const input = $id(inputId);
    if (!input) return;
    input.value = ''; // allow selecting the same file again to fire "change"
    input.click();
  }

  function onFileInputChange(ev) {
    const files = ev.target.files;
    if (files && files.length) enqueueFiles(files);
    ev.target.value = '';
  }

  // ---------------------------------------------------------------- online drawer
  function openOnlineDrawer() {
    closeAdminDrawer();
    closeLightbox();
    $id('online-drawer').classList.remove('hidden');
    $id('backdrop').classList.remove('hidden');
    renderOnlineList();
  }
  function closeOnlineDrawer() {
    const d = $id('online-drawer');
    if (d) d.classList.add('hidden');
    updateBackdrop();
  }
  function updateBackdrop() {
    const onlineHidden = $id('online-drawer').classList.contains('hidden');
    const adminHidden = $id('admin-drawer').classList.contains('hidden');
    $id('backdrop').classList.toggle('hidden', onlineHidden && adminHidden);
  }

  function renderOnlineList() {
    const box = $id('online-list');
    if (!box) return;
    box.replaceChildren();
    if (!state.online.length) {
      box.appendChild(h('div', { class: 'empty-mini', text: '当前没有在线成员' }));
      return;
    }
    const frag = document.createDocumentFragment();
    for (const p of state.online) {
      const row = h('div', { class: 'person' });
      row.appendChild(avatarEl(p.type, p.id, p.nickname));
      const main = h('div', { class: 'person-main' });
      const name = h('div', { class: 'person-name' });
      name.appendChild(h('span', { text: p.nickname || '成员' }));
      if (p.type === 'host') name.appendChild(h('span', { class: 'tag host', text: '房主' }));
      if (p.muted) name.appendChild(h('span', { class: 'tag warn', text: '禁言中' }));
      if (state.me && p.type === state.me.type && p.id === state.me.id) name.appendChild(h('span', { class: 'tag ok', text: '我' }));
      const meta = h('div', { class: 'person-meta', text: p.type === 'host' ? '房间管理者 · 在线' : '在线成员' });
      main.appendChild(name);
      main.appendChild(meta);
      row.appendChild(main);
      frag.appendChild(row);
    }
    box.appendChild(frag);
  }

  // ---------------------------------------------------------------- lightbox
  function openLightbox(f) {
    if (!f) return;
    state.lightboxFile = f;
    const box = $id('lightbox');
    const img = $id('lightbox-img');
    const loading = $id('lightbox-loading');
    $id('lightbox-name').textContent = f.name || '图片';
    const dl = $id('lightbox-download');
    dl.href = `/api/files/${enc(f.id)}`;
    dl.setAttribute('download', f.name || 'image');
    img.onload = () => { loading.classList.add('hidden'); img.style.visibility = 'visible'; };
    img.onerror = () => {
      loading.classList.add('hidden');
      closeLightbox();
      toast('原图加载失败，可能已过期或已被删除', 'error');
    };
    img.style.visibility = 'hidden';
    img.alt = f.name || '图片';
    img.src = '';
    loading.classList.remove('hidden');
    box.classList.remove('hidden');
    img.src = `/api/files/${enc(f.id)}?inline=1`;
  }

  function closeLightbox() {
    const box = $id('lightbox');
    if (!box || box.classList.contains('hidden')) return;
    box.classList.add('hidden');
    const img = $id('lightbox-img');
    img.onload = null; img.onerror = null; img.removeAttribute('src');
    state.lightboxFile = null;
  }

  // ---------------------------------------------------------------- admin panel
  function closeAdminDrawer() {
    const d = $id('admin-drawer');
    if (!d) return;
    d.classList.add('hidden');
    state.admin.open = false;
    clearTimeout(state.admin.refreshTimer);
    updateBackdrop();
  }

  function openAdminDrawer(tab = 'overview') {
    if (!state.me || state.me.type !== 'host') return;
    closeOnlineDrawer();
    closeLightbox();
    state.admin.open = true;
    state.admin.tab = tab;
    $id('admin-drawer').classList.remove('hidden');
    updateBackdrop();
    syncAdminTabs();
    refreshAdmin(true);
  }

  function syncAdminTabs() {
    document.querySelectorAll('.admin-tab').forEach((b) => {
      const active = b.dataset.tab === state.admin.tab;
      b.classList.toggle('active', active);
      b.setAttribute('aria-selected', active ? 'true' : 'false');
    });
  }

  function adminBodyLoading(text = '正在加载…') {
    const body = $id('admin-body');
    body.replaceChildren(h('div', { class: 'empty-mini' }, h('div', { class: 'spinner', style: { margin: '0 auto 10px' } }), text));
  }

  function scheduleOverviewRefresh() {
    if (!state.admin.open || state.admin.tab !== 'overview') return;
    clearTimeout(state.admin.refreshTimer);
    state.admin.refreshTimer = setTimeout(() => {
      if (!state.admin.open || state.admin.tab !== 'overview') return;
      const active = document.activeElement;
      const editing = active && $id('admin-drawer').contains(active) && ['INPUT', 'TEXTAREA', 'SELECT'].includes(active.tagName);
      const draft = $id('admin-announce-input');
      let dirtyAnnouncement = false;
      if (draft) {
        const base = String((state.admin.overview && state.admin.overview.room && state.admin.overview.room.announcement) || '').trim();
        dirtyAnnouncement = draft.value.trim() !== base;
      }
      if (editing || dirtyAnnouncement) {
        scheduleOverviewRefresh();
        return;
      }
      refreshAdmin(false);
    }, 900);
  }

  function handleAdminAuthError(err) {
    if (err && (err.status === 401 || err.status === 403)) {
      closeAdminDrawer();
      toast('管理会话已失效，请重新运行 LanRoom 打开控制台', 'error');
      return true;
    }
    return false;
  }

  async function refreshAdmin(showLoading) {
    const tab = state.admin.tab;
    if (showLoading) adminBodyLoading();
    try {
      if (tab === 'overview') {
        const data = await api('/api/admin/overview');
        if (!state.admin.open || state.admin.tab !== 'overview') return;
        state.admin.overview = data;
        ensureSelectedIP(data);
        renderOverview(data);
      } else if (tab === 'devices') {
        const data = await api('/api/admin/devices');
        if (!state.admin.open || state.admin.tab !== 'devices') return;
        state.admin.devices = data.devices || [];
        renderDevicesTab(state.admin.devices);
      } else if (tab === 'files') {
        const data = await api('/api/admin/files');
        if (!state.admin.open || state.admin.tab !== 'files') return;
        state.admin.files = data;
        renderFilesTab(data);
      } else if (tab === 'settings') {
        const data = await api('/api/admin/overview');
        if (!state.admin.open || state.admin.tab !== 'settings') return;
        state.admin.overview = data;
        state.room = data.room;
        applyRoomUI();
        renderSettingsTab(data);
      }
    } catch (err) {
      if (handleAdminAuthError(err)) return;
      const body = $id('admin-body');
      if (state.admin.open && state.admin.tab === tab) {
        body.replaceChildren(h('div', { class: 'empty-mini' },
          h('p', { text: err.message || '加载失败', style: { margin: '0 0 10px' } }),
          h('button', { class: 'btn small primary', type: 'button', text: '重试', on: { click: () => refreshAdmin(true) } }),
        ));
      }
    }
  }

  function ensureSelectedIP(data) {
    const nets = data.networks || [];
    if (!state.admin.selectedIP || !nets.some((n) => n.ip === state.admin.selectedIP)) {
      const primary = nets.find((n) => n.primary) || nets[0];
      state.admin.selectedIP = primary ? primary.ip : null;
    }
  }

  function adminInviteURL(data, ip) {
    if (!ip) return '';
    return `http://${ip}:${data.port}/j/${enc(data.invite_code)}`;
  }

  function statBlock(label, value, sub) {
    const s = h('div', { class: 'stat' });
    s.appendChild(h('div', { class: 'stat-label', text: label }));
    s.appendChild(h('div', { class: 'stat-value', text: value }));
    if (sub) s.appendChild(h('div', { class: 'stat-sub', text: sub }));
    return s;
  }

  function renderOverview(data) {
    const body = $id('admin-body');
    const frag = document.createDocumentFragment();
    const nets = data.networks || [];
    const stats = data.stats || {};
    const room = data.room || state.room || {};
    ensureSelectedIP(data);
    const ip = state.admin.selectedIP;

    // --- pinned announcement card
    const annCard = h('div', { class: 'admin-card announce-admin' });
    annCard.appendChild(h('h3', null, '聊天室公告', h('span', { class: 'h3-sub', text: '置顶显示在所有成员的聊天顶部' })));
    const annInput = h('textarea', {
      class: 'input announce-input', id: 'admin-announce-input',
      attrs: { maxlength: String(500), rows: '3', placeholder: '写一条置顶公告，例如：今晚 8 点开始讨论，欢迎大家提前把资料传上来…' },
    });
    annInput.value = room.announcement || '';
    const annCount = h('span', { class: 'announce-char' });
    const savedAnn = String(room.announcement || '').trim();
    const updateAnnCount = () => { annCount.textContent = `${Array.from(annInput.value).length} / 500`; };
    updateAnnCount();
    const annSaveBtn = h('button', { class: 'btn small primary', type: 'button', text: '保存公告' });
    const annClearBtn = h('button', { class: 'btn small', type: 'button', text: '清除公告' });
    annClearBtn.disabled = annInput.value.trim() === '';
    const submitAnnouncement = async (value) => {
      const trimmed = String(value || '').trim();
      if (trimmed === savedAnn) {
        toast(trimmed ? '公告没有变化' : '当前没有公告');
        return;
      }
      annSaveBtn.disabled = true;
      annClearBtn.disabled = true;
      try {
        const res = await api('/api/admin/announcement', { method: 'PUT', json: { text: value } });
        const changed = String((state.room && state.room.announcement) || '') !== String((res.room && res.room.announcement) || '');
        state.room = res.room;
        state.seenAnnouncement = String((res.room && res.room.announcement) || '').trim();
        applyRoomUI();
        if (changed) toast(res.room.announcement ? '聊天室公告已保存' : '聊天室公告已清除');
        if (state.admin.open) refreshAdmin(false);
      } catch (e) {
        if (handleAdminAuthError(e)) return;
        toast(e.message || '保存公告失败', 'error');
        annSaveBtn.disabled = false;
        annClearBtn.disabled = annInput.value.trim() === '';
      }
    };
    annInput.addEventListener('input', () => {
      updateAnnCount();
      annClearBtn.disabled = annInput.value.trim() === '';
    });
    annInput.addEventListener('keydown', (ev) => {
      if ((ev.metaKey || ev.ctrlKey) && ev.key === 'Enter') { ev.preventDefault(); submitAnnouncement(annInput.value); }
    });
    annSaveBtn.addEventListener('click', () => submitAnnouncement(annInput.value));
    annClearBtn.addEventListener('click', () => {
      annInput.value = '';
      updateAnnCount();
      submitAnnouncement('');
    });
    annCard.appendChild(annInput);
    const annFoot = h('div', { class: 'announce-foot' });
    annFoot.appendChild(annSaveBtn);
    annFoot.appendChild(annClearBtn);
    annFoot.appendChild(annCount);
    annCard.appendChild(annFoot);
    annCard.appendChild(h('p', { class: 'hint', text: '仅房主可编辑。保存后所有成员立即看到，新加入的成员也会看到；支持换行与链接（http/https），最多 500 字，清空即隐藏。Ctrl/⌘ + Enter 可快速保存。' }));
    frag.appendChild(annCard);

    // --- invite card
    const inviteCard = h('div', { class: 'admin-card' });
    inviteCard.appendChild(h('h3', null, '邀请访客', h('span', { class: 'h3-sub', text: '同一局域网 · 扫码或打开链接' })));
    if (!nets.length) {
      inviteCard.appendChild(h('div', { class: 'empty-mini', text: '未检测到可用的局域网 IPv4 地址。请确认电脑已连接 Wi-Fi 或网线，然后重启 LanRoom。' }));
    } else {
      const select = h('select', { class: 'input', attrs: { 'aria-label': '选择局域网地址' } });
      for (const n of nets) {
        const opt = h('option', { value: n.ip, text: `${n.name} · ${n.ip}${n.primary ? '（默认）' : ''}` });
        if (n.ip === ip) opt.selected = true;
        select.appendChild(opt);
      }
      select.addEventListener('change', () => {
        state.admin.selectedIP = select.value;
        state.admin.qrStamp = Date.now();
        renderOverview(data);
      });
      inviteCard.appendChild(h('label', { class: 'field-label-sm', text: '使用的局域网地址（多网卡/VPN 时可切换）' }));
      inviteCard.appendChild(select);
      const layout = h('div', { class: 'qr-layout', style: { marginTop: '12px' } });
      layout.appendChild(h('img', {
        class: 'qr-img', alt: '加入房间二维码',
        src: `/api/admin/qr?ip=${enc(ip)}&t=${state.admin.qrStamp}`,
      }));
      const side = h('div', { class: 'invite-side' });
      side.appendChild(h('div', { class: 'field-label-sm', text: '访客扫这个二维码加入' }));
      const url = adminInviteURL(data, ip);
      side.appendChild(h('div', { class: 'url-box', text: url }));
      side.appendChild(h('div', { class: 'btn-row' },
        h('button', { class: 'btn small primary', type: 'button', on: { click: () => copyInviteLink(data, ip) } }, icon('copy', 14), '复制链接'),
        h('button', { class: 'btn small', type: 'button', on: { click: () => rotateInvite(data) } }, '轮换邀请码'),
      ));
      layout.appendChild(side);
      inviteCard.appendChild(layout);
      inviteCard.appendChild(h('p', { class: 'hint', text: '访客需要与本机在同一个 Wi-Fi/局域网。若手机打不开，请检查路由器是否开启了“AP 隔离/访客网络隔离”，以及电脑防火墙是否允许入站连接。' }));
    }
    frag.appendChild(inviteCard);

    // --- stats card
    const statsCard = h('div', { class: 'admin-card' });
    statsCard.appendChild(h('h3', null, '房间状态', h('span', { class: 'h3-sub', text: `LanRoom ${stats.version || ''}` })));
    const grid = h('div', { class: 'stats-grid' });
    grid.appendChild(statBlock('在线人数', `${stats.online ?? 0} 人`, `已加入设备 ${stats.devices ?? 0} 台`));
    grid.appendChild(statBlock('已用存储', fmtBytes(stats.files_bytes || 0), `${stats.files ?? 0} 个文件`));
    const usedPct = room.total_storage > 0 ? Math.min(100, Math.round(((stats.files_bytes || 0) / room.total_storage) * 100)) : 0;
    grid.appendChild(statBlock('总存储上限', fmtBytes(room.total_storage || 0), `已用 ${usedPct}% · 单文件上限 ${fmtBytes(room.max_file_size || 0)}`));
    const free = stats.disk_free_bytes;
    grid.appendChild(statBlock('磁盘剩余', free == null ? '—' : fmtBytes(free), '房主电脑数据盘'));
    statsCard.appendChild(grid);
    const track = h('div', { class: 'usage-track' });
    track.appendChild(h('div', { class: `usage-fill${usedPct >= 90 ? ' high' : ''}`, style: { width: `${usedPct}%` } }));
    statsCard.appendChild(track);
    if (stats.reserved_bytes > 0) statsCard.appendChild(h('p', { class: 'hint', text: `另有上传中预留 ${fmtBytes(stats.reserved_bytes)}，完成后才计入已用存储。` }));
    statsCard.appendChild(h('p', { class: 'hint', text: '修改单文件上限、总存储和文件过期时间，请前往“设置”。' }));
    frag.appendChild(statsCard);

    // --- data dir card
    const dirCard = h('div', { class: 'admin-card' });
    dirCard.appendChild(h('h3', null, '数据目录', h('span', { class: 'h3-sub', text: '聊天、文件、设备与设置' })));
    const dirRow = h('div', { class: 'data-dir-row' });
    dirRow.appendChild(h('div', { class: 'path-code', text: data.data_dir || '—' }));
    dirRow.appendChild(h('button', {
      class: 'btn small', type: 'button',
      on: { click: async () => { try { await api('/api/admin/open-data-dir', { method: 'POST' }); } catch (e) { if (!handleAdminAuthError(e)) toast(e.message || '打开失败', 'error'); } } },
    }, icon('folder', 15), '打开目录'));
    dirCard.appendChild(dirRow);
    dirCard.appendChild(h('p', { class: 'hint', text: '退出服务后可整体复制该目录进行备份或迁移。聊天记录、原文件、缩略图和设备状态都在其中。' }));
    frag.appendChild(dirCard);

    // --- rules card
    const rulesCard = h('div', { class: 'admin-card' });
    rulesCard.appendChild(h('h3', null, '管理说明'));
    rulesCard.appendChild(h('p', { class: 'hint', text: '· 禁言：立即阻止对方发送文字、图片和文件，但仍可查看和下载；支持 10 分钟、1 小时或直到解除。' }));
    rulesCard.appendChild(h('p', { class: 'hint', text: '· 踢出：立即断开连接并作废对方浏览器凭证，不能自动回来。本软件不提供拉黑；对方清空浏览器数据或换浏览器后，可凭有效邀请链接作为新设备重新加入。' }));
    rulesCard.appendChild(h('p', { class: 'hint', text: '· 文件到期后自动从磁盘删除，聊天卡片会显示已过期；也可在“文件”页手动删除。' }));
    rulesCard.appendChild(h('p', { class: 'hint', text: '· 公告：在“概览”顶部编辑或清除，保存后所有成员聊天界面顶部立即显示；成员只能查看，不能编辑。' }));
    frag.appendChild(rulesCard);

    body.replaceChildren(frag);
    if (state.admin.focusAnnouncement) {
      state.admin.focusAnnouncement = false;
      requestAnimationFrame(() => {
        const ta = $id('admin-announce-input');
        if (!ta) return;
        try {
          ta.focus({ preventScroll: true });
          ta.setSelectionRange(ta.value.length, ta.value.length);
          ta.scrollIntoView({ block: 'nearest' });
        } catch { /* ignore */ }
      });
    }
  }

  async function copyInviteLink(data, ip) {
    const url = adminInviteURL(data, ip);
    let ok = false;
    try {
      if (navigator.clipboard && window.isSecureContext) { await navigator.clipboard.writeText(url); ok = true; }
    } catch { ok = false; }
    if (!ok) {
      try {
        const ta = h('textarea', { style: { position: 'fixed', top: '-1000px', left: '-1000px', opacity: '0' } });
        ta.value = url;
        document.body.appendChild(ta);
        ta.focus(); ta.select();
        ok = document.execCommand('copy');
        ta.remove();
      } catch { ok = false; }
    }
    toast(ok ? '邀请链接已复制' : '复制失败，请长按/手动选择链接复制', ok ? 'info' : 'error');
  }

  async function rotateInvite(data) {
    if (!window.confirm('轮换邀请码后，旧二维码和旧链接会立即失效；已经加入的设备不受影响。确定继续？')) return;
    try {
      const res = await api('/api/admin/invite/rotate', { method: 'POST' });
      data.invite_code = res.invite_code;
      state.admin.overview = data;
      state.admin.qrStamp = Date.now();
      renderOverview(data);
      toast('邀请码已轮换，旧二维码已失效');
    } catch (e) {
      if (handleAdminAuthError(e)) return;
      toast(e.message || '轮换失败', 'error');
    }
  }

  // --- devices tab
  function renderDevicesTab(devices) {
    const body = $id('admin-body');
    const frag = document.createDocumentFragment();
    if (!devices.length) {
      frag.appendChild(h('div', { class: 'empty-mini' }, '还没有设备加入房间。', h('br'), '把“概览”里的二维码给访客扫一扫即可。'));
      body.replaceChildren(frag);
      return;
    }
    const summary = h('p', { class: 'hint', style: { margin: '0 0 10px' }, text: `已加入设备 ${devices.length} 台（在线 ${devices.filter((d) => d.online).length} 台）。设备身份保存在各自浏览器中。` });
    frag.appendChild(summary);
    for (const d of devices) frag.appendChild(deviceItem(d));
    body.replaceChildren(frag);
  }

  function deviceItem(d) {
    const item = h('div', { class: 'device-item' });
    const top = h('div', { class: 'device-top' });
    top.appendChild(avatarEl('device', d.id, d.nickname));
    const main = h('div', { class: 'device-main' });
    const name = h('div', { class: 'device-name' });
    name.appendChild(h('span', { text: d.nickname }));
    name.appendChild(h('span', { class: `tag ${d.online ? 'ok' : ''}`, text: d.online ? '在线' : '离线' }));
    if (d.muted) name.appendChild(h('span', { class: 'tag warn', text: d.muted_until && d.muted_until > 0 ? `禁言至 ${fmtTime(d.muted_until)}` : '禁言中' }));
    main.appendChild(name);
    const meta1 = h('div', { class: 'device-meta', text: `最后活跃：${d.online ? '在线' : relativeTime(d.last_seen_at)} · IP ${d.last_ip || '—'}` });
    const meta2 = h('div', { class: 'device-meta', text: `加入时间：${fmtDateTime(d.created_at)}` });
    main.appendChild(meta1);
    main.appendChild(meta2);
    top.appendChild(main);
    item.appendChild(top);

    const actions = h('div', { class: 'device-actions' });
    actions.appendChild(h('button', { class: 'btn small', type: 'button', text: '改名', on: { click: () => renameDevice(d) } }));
    if (d.muted) {
      actions.appendChild(h('button', { class: 'btn small primary', type: 'button', text: '解除禁言', on: { click: () => unmuteDevice(d) } }));
    } else {
      actions.appendChild(h('span', { class: 'mute-label', text: '禁言：' }));
      actions.appendChild(h('button', { class: 'btn small outline', type: 'button', text: '10 分钟', on: { click: () => muteDevice(d, 10, '10 分钟') } }));
      actions.appendChild(h('button', { class: 'btn small outline', type: 'button', text: '1 小时', on: { click: () => muteDevice(d, 60, '1 小时') } }));
      actions.appendChild(h('button', { class: 'btn small outline', type: 'button', text: '直到解除', on: { click: () => muteDevice(d, 0, '直到解除') } }));
    }
    actions.appendChild(h('span', { class: 'flex-spacer' }));
    actions.appendChild(h('button', { class: 'btn small danger-outline', type: 'button', text: '踢出', on: { click: () => kickDevice(d) } }));
    item.appendChild(actions);
    return item;
  }

  async function renameDevice(d) {
    const v = window.prompt('修改设备昵称（最多 24 个字）', d.nickname);
    if (v === null) return;
    const nickname = v.trim();
    if (!nickname) { toast('昵称不能为空', 'error'); return; }
    if (nickname === d.nickname) return;
    try {
      await api(`/api/admin/devices/${enc(d.id)}`, { method: 'PATCH', json: { nickname } });
      toast('已修改昵称');
      if (state.admin.open) refreshAdmin(false);
    } catch (e) {
      if (handleAdminAuthError(e)) return;
      toast(e.message || '修改失败', 'error');
      if (e.status === 404 && state.admin.open) refreshAdmin(false);
    }
  }

  async function muteDevice(d, minutes, label) {
    try {
      await api(`/api/admin/devices/${enc(d.id)}/mute`, { method: 'POST', json: { duration_minutes: minutes } });
      toast(`已禁言「${d.nickname}」：${label}`);
      if (state.admin.open) refreshAdmin(false);
    } catch (e) {
      if (handleAdminAuthError(e)) return;
      toast(e.message || '禁言失败', 'error');
      if (e.status === 404 && state.admin.open) refreshAdmin(false);
    }
  }

  async function unmuteDevice(d) {
    try {
      await api(`/api/admin/devices/${enc(d.id)}/unmute`, { method: 'POST' });
      toast(`已解除「${d.nickname}」的禁言`);
      if (state.admin.open) refreshAdmin(false);
    } catch (e) {
      if (handleAdminAuthError(e)) return;
      toast(e.message || '解除禁言失败', 'error');
      if (e.status === 404 && state.admin.open) refreshAdmin(false);
    }
  }

  async function kickDevice(d) {
    if (!window.confirm(`确定把「${d.nickname}」移出房间？\n\n对方会立即断开，当前浏览器凭证作废，不能自动回来。\n本软件不提供拉黑：对方清空浏览器数据或换浏览器后，仍可凭有效邀请链接作为新设备重新加入。`)) return;
    try {
      await api(`/api/admin/devices/${enc(d.id)}/kick`, { method: 'POST' });
      toast(`已将「${d.nickname}」移出房间`);
      if (state.admin.open) refreshAdmin(false);
    } catch (e) {
      if (handleAdminAuthError(e)) return;
      toast(e.message || '踢出失败', 'error');
      if (e.status === 404 && state.admin.open) refreshAdmin(false);
    }
  }

  // --- files tab
  function renderFilesTab(data) {
    const body = $id('admin-body');
    const frag = document.createDocumentFragment();
    const files = data.files || [];
    frag.appendChild(h('div', { class: 'admin-card' },
      h('div', { class: 'data-dir-row' },
        h('div', { style: { flex: '1', minWidth: '0' } },
          h('div', { class: 'stat-label', text: '当前文件' }),
          h('div', { class: 'stat-value', text: `${files.length} 个 · ${fmtBytes(data.used_bytes || 0)}` }),
          (data.reserved_bytes > 0 ? h('div', { class: 'stat-sub', text: `上传中预留 ${fmtBytes(data.reserved_bytes)}` }) : null),
        ),
      ),
      h('p', { class: 'hint', text: '删除文件后，聊天中的文件卡片会变为“已过期或已删除”。文件到期后也会自动清理。' }),
    ));
    const card = h('div', { class: 'admin-card' });
    card.appendChild(h('h3', null, '文件列表'));
    if (!files.length) {
      card.appendChild(h('div', { class: 'empty-mini', text: '还没有上传文件' }));
    } else {
      for (const f of files) {
        const row = h('div', { class: 'file-admin-item' });
        row.appendChild(h('div', { class: 'file-icon' }, icon(f.kind === 'image' ? 'image' : 'file', 19)));
        const info = h('div', { class: 'file-admin-info' });
        info.appendChild(h('div', { class: 'file-admin-name', text: f.name }));
        info.appendChild(h('div', {
          class: 'file-admin-meta',
          text: `${fmtBytes(f.size)} · ${f.uploader_name || '成员'} · 上传于 ${fmtDateTime(f.created_at)}`,
        }));
        info.appendChild(h('div', {
          class: 'file-admin-meta',
          text: f.expires_at ? `过期时间：${fmtDateTime(f.expires_at)}` : '永久有效（不过期）',
        }));
        row.appendChild(info);
        row.appendChild(h('button', {
          class: 'icon-btn small danger', type: 'button', title: '删除文件', attrs: { 'aria-label': `删除文件 ${f.name}` },
          on: { click: () => deleteAdminFile(f) },
        }, icon('trash', 17)));
        card.appendChild(row);
      }
    }
    frag.appendChild(card);
    body.replaceChildren(frag);
  }

  async function deleteAdminFile(f) {
    if (!window.confirm(`确定删除文件「${f.name}」？\n\n文件将从磁盘移除，聊天中的文件卡片会显示为已过期或已删除，无法恢复。`)) return;
    try {
      await api(`/api/files/${enc(f.id)}`, { method: 'DELETE' });
      toast('文件已删除');
      if (state.admin.open) refreshAdmin(false);
    } catch (e) {
      if (handleAdminAuthError(e)) return;
      toast(e.message || '删除失败', 'error');
      if (state.admin.open) refreshAdmin(false);
    }
  }

  // --- settings tab
  function renderSettingsTab(data) {
    const body = $id('admin-body');
    const room = data.room || state.room || {};
    const frag = document.createDocumentFragment();

    const form = h('form', { class: 'admin-card', attrs: { autocomplete: 'off' } });
    form.appendChild(h('h3', null, '房间设置', h('span', { class: 'h3-sub', text: '新设置对之后的上传生效' })));
    const errBox = h('p', { class: 'form-error hidden', role: 'alert' });
    errBox.style.margin = '0 0 12px';

    const nameRow = h('div', { class: 'form-row' });
    nameRow.appendChild(h('label', { attrs: { for: 'set-room-name' }, text: '房间名' }));
    const nameInput = h('input', { class: 'input', id: 'set-room-name', type: 'text', attrs: { maxlength: '40', placeholder: '房间名' }, value: room.name || '' });
    nameRow.appendChild(nameInput);
    form.appendChild(nameRow);

    const ttlRow = h('div', { class: 'form-row' });
    ttlRow.appendChild(h('label', { attrs: { for: 'set-ttl' }, text: '文件默认过期时间' }));
    const ttlSel = h('select', { class: 'input', id: 'set-ttl' });
    const ttlValues = new Set(TTL_OPTIONS.map((o) => o.seconds));
    for (const o of TTL_OPTIONS) {
      const opt = h('option', { value: String(o.seconds), text: o.label });
      if ((room.file_ttl_seconds ?? 0) === o.seconds) opt.selected = true;
      ttlSel.appendChild(opt);
    }
    if (!ttlValues.has(room.file_ttl_seconds ?? 0)) {
      const opt = h('option', { value: String(room.file_ttl_seconds), text: `${Math.round((room.file_ttl_seconds || 0) / 3600)} 小时（当前）` });
      opt.selected = true;
      ttlSel.appendChild(opt);
    }
    ttlRow.appendChild(ttlSel);
    ttlRow.appendChild(h('p', { class: 'hint', text: '只影响修改后新上传的文件；已有文件按上传时的过期时间继续有效。' }));
    form.appendChild(ttlRow);

    const grid = h('div', { class: 'form-grid' });
    const maxWrap = h('div', { class: 'form-row' });
    maxWrap.appendChild(h('label', { attrs: { for: 'set-max-file' }, text: '单文件上限' }));
    const maxInput = h('input', { class: 'input', id: 'set-max-file', type: 'number', attrs: { min: '1', step: '1', inputmode: 'numeric' }, value: String(Math.max(1, Math.round((room.max_file_size || 0) / 1048576))) });
    maxWrap.appendChild(h('div', { class: 'unit-input' }, maxInput, h('span', { class: 'unit', text: 'MB' })));
    grid.appendChild(maxWrap);
    const totalWrap = h('div', { class: 'form-row' });
    totalWrap.appendChild(h('label', { attrs: { for: 'set-total-storage' }, text: '总存储上限' }));
    const totalInput = h('input', { class: 'input', id: 'set-total-storage', type: 'number', attrs: { min: '1', step: '1', inputmode: 'numeric' }, value: String(Math.max(1, Math.round((room.total_storage || 0) / 1048576))) });
    totalWrap.appendChild(h('div', { class: 'unit-input' }, totalInput, h('span', { class: 'unit', text: 'MB' })));
    grid.appendChild(totalWrap);
    form.appendChild(grid);
    form.appendChild(h('p', { class: 'hint', text: '单位 MB（1 MB = 1024 × 1024 字节）。总存储上限不能小于单文件上限；调低上限不会删除已有文件，只限制之后的上传。' }));
    form.appendChild(errBox);
    const saveBtn = h('button', { class: 'btn primary block', type: 'submit', text: '保存设置' });
    form.appendChild(saveBtn);

    form.addEventListener('submit', async (ev) => {
      ev.preventDefault();
      errBox.classList.add('hidden');
      const name = nameInput.value.trim();
      const ttl = Number(ttlSel.value);
      const maxMB = Number(maxInput.value);
      const totalMB = Number(totalInput.value);
      const fail = (msg) => { errBox.textContent = msg; errBox.classList.remove('hidden'); };
      if (!name) { fail('房间名不能为空'); return; }
      if (!Number.isFinite(maxMB) || maxMB < 1 || !Number.isFinite(totalMB) || totalMB < 1) { fail('请输入有效的大小（至少 1 MB）'); return; }
      if (totalMB < maxMB) { fail('总存储上限不能小于单文件上限'); return; }
      const maxBytes = Math.round(maxMB * 1048576);
      const totalBytes = Math.round(totalMB * 1048576);
      saveBtn.disabled = true;
      saveBtn.textContent = '保存中…';
      try {
        const res = await api('/api/admin/settings', {
          method: 'PUT',
          json: { room_name: name, file_ttl_seconds: ttl, max_file_size: maxBytes, total_storage: totalBytes },
        });
        state.room = res.room;
        applyRoomUI();
        data.room = res.room;
        data.invite_code = res.invite_code;
        toast('设置已保存');
        if (state.admin.open) refreshAdmin(false);
      } catch (e) {
        if (handleAdminAuthError(e)) return;
        fail(e.message || '保存失败');
        saveBtn.disabled = false;
        saveBtn.textContent = '保存设置';
      }
    });
    frag.appendChild(form);

    // danger zone
    const danger = h('div', { class: 'admin-card danger-zone' });
    danger.appendChild(h('h3', null, '清空与退出'));
    danger.appendChild(h('p', { class: 'hint', style: { marginTop: '0' }, text: '以下操作不可撤销，请确认后再执行。' }));
    const row = h('div', { class: 'danger-row' });
    row.appendChild(h('button', { class: 'btn small danger-outline', type: 'button', text: '清空聊天记录', on: { click: clearAllMessages } }));
    row.appendChild(h('button', { class: 'btn small danger-outline', type: 'button', text: '删除全部文件', on: { click: clearAllFiles } }));
    danger.appendChild(row);
    danger.appendChild(h('p', { class: 'hint', text: '“清空聊天记录”会删除全部文字和文件消息，但已上传的文件仍保留在文件列表中；“删除全部文件”会移除所有原文件和缩略图，聊天卡片显示已过期或已删除。' }));
    const exitBtn = h('button', {
      class: 'btn danger block', type: 'button',
      on: { click: () => shutdownRoom(exitBtn) },
    }, '退出 LanRoom（关闭房间）');
    danger.appendChild(exitBtn);
    danger.appendChild(h('p', { class: 'hint', text: '退出后本机服务立即停止，所有访客断开连接；再次使用需要重新运行可执行文件。数据会保存在数据目录中。' }));
    frag.appendChild(danger);

    if (data.data_dir) {
      const info = h('div', { class: 'admin-card' });
      info.appendChild(h('h3', null, '关于', h('span', { class: 'h3-sub', text: `LanRoom ${data.stats?.version || ''}` })));
      info.appendChild(h('p', { class: 'hint', text: '纯局域网、离线可用、无注册登录。大文件采用分片直传与断线续传，图片在浏览器端生成缩略图。' }));
      frag.appendChild(info);
    }
    body.replaceChildren(frag);
  }

  async function clearAllMessages() {
    if (!window.confirm('确定清空全部聊天记录？\n\n所有文字消息和文件消息卡片将被删除，已上传的文件仍保留在文件列表中。此操作不可撤销。')) return;
    try {
      await api('/api/admin/clear/messages', { method: 'POST' });
      toast('聊天记录已清空');
      if (state.admin.open) refreshAdmin(false);
    } catch (e) {
      if (handleAdminAuthError(e)) return;
      toast(e.message || '清空失败', 'error');
    }
  }

  async function clearAllFiles() {
    if (!window.confirm('确定删除全部文件？\n\n所有已上传的图片和文件将从磁盘移除，聊天中的文件卡片会显示为已过期或已删除。此操作不可撤销。')) return;
    try {
      const res = await api('/api/admin/clear/files', { method: 'POST' });
      toast(`已删除全部文件（${res.count ?? 0} 个）`);
      if (state.admin.open) refreshAdmin(false);
    } catch (e) {
      if (handleAdminAuthError(e)) return;
      toast(e.message || '删除失败', 'error');
    }
  }

  async function shutdownRoom(btn) {
    if (!window.confirm('确定退出 LanRoom 并关闭房间？\n\n服务会立即停止，所有访客断开连接；再次使用需要重新运行程序。')) return;
    if (btn) { btn.disabled = true; btn.textContent = '正在关闭…'; }
    try {
      await api('/api/admin/shutdown', { method: 'POST' });
      showEnded('服务已停止', 'LanRoom 已关闭，可以关闭此页面。', { kind: 'host-stop' });
    } catch (e) {
      if (btn) { btn.disabled = false; btn.textContent = '退出 LanRoom（关闭房间）'; }
      if (handleAdminAuthError(e)) return;
      toast(e.message || '退出失败', 'error');
    }
  }

  // ---------------------------------------------------------------- event bindings
  function bindEvents() {
    // join
    $id('join-form').addEventListener('submit', submitJoin);
    $id('join-nickname').addEventListener('input', () => {
      const err = $id('join-error');
      if (err && !err.classList.contains('hidden')) err.classList.add('hidden');
    });

    // header
    $id('btn-online').addEventListener('click', openOnlineDrawer);
    $id('btn-admin').addEventListener('click', () => {
      state.admin.focusAnnouncement = false;
      openAdminDrawer('overview');
    });
    $id('btn-announcement').addEventListener('click', openAnnouncementSheet);
    $id('announcement-sheet-x').addEventListener('click', () => closeAnnouncementSheet(true));
    $id('announcement-sheet-close').addEventListener('click', () => closeAnnouncementSheet(true));
    $id('announcement-backdrop').addEventListener('click', () => closeAnnouncementSheet(true));
    $id('announcement-sheet-edit').addEventListener('click', editAnnouncementFromSheet);
    $id('online-close').addEventListener('click', closeOnlineDrawer);
    $id('admin-close').addEventListener('click', closeAdminDrawer);
    $id('admin-refresh').addEventListener('click', () => { if (state.admin.open) refreshAdmin(true); });
    $id('backdrop').addEventListener('click', () => { closeOnlineDrawer(); closeAdminDrawer(); });

    // admin tabs
    document.querySelectorAll('.admin-tab').forEach((b) => {
      b.addEventListener('click', () => {
        const tab = b.dataset.tab;
        if (!tab || tab === state.admin.tab) return;
        if (state.admin.tab === 'settings' && tab !== 'settings') {
          // leaving settings silently discards unsaved form edits, which is expected
        }
        state.admin.tab = tab;
        syncAdminTabs();
        refreshAdmin(true);
      });
    });

    // composer
    els.msgInput.addEventListener('input', () => { autoGrowInput(); updateSendButtonState(); });
    els.msgInput.addEventListener('keydown', (ev) => {
      if (ev.key !== 'Enter') return;
      if (ev.isComposing || ev.keyCode === 229) return; // Chinese IME composition confirmation
      if (ev.shiftKey) return;
      if (state.isTouch) return;
      ev.preventDefault();
      sendText();
    });
    $id('btn-send').addEventListener('click', sendText);
    $id('btn-attach').addEventListener('click', () => {
      if (!state.me || state.me.muted || state.ended) return;
      if (state.isTouch) openAttachSheet();
      else pickFromInput('file-input');
    });
    $id('pick-media').addEventListener('click', () => pickFromInput('media-input'));
    $id('pick-files').addEventListener('click', () => pickFromInput('file-input'));
    $id('attach-cancel').addEventListener('click', () => closeAttachSheet(true));
    $id('attach-backdrop').addEventListener('click', () => closeAttachSheet(true));
    $id('file-input').addEventListener('change', onFileInputChange);
    $id('media-input').addEventListener('change', onFileInputChange);

    // scroll / unread
    els.messagesWrap.addEventListener('scroll', () => {
      if (isNearBottom() && state.unread > 0) setUnread(0);
    }, { passive: true });
    window.addEventListener('focus', () => { if (state.view === 'chat' && isNearBottom() && state.unread > 0) setUnread(0); });

    // drag & drop upload
    let dragDepth = 0;
    const overlay = $id('drop-overlay');
    const hasFiles = (ev) => {
      if (!ev.dataTransfer) return false;
      const types = ev.dataTransfer.types;
      if (!types) return false;
      for (let i = 0; i < types.length; i++) if (types[i] === 'Files') return true;
      return false;
    };
    window.addEventListener('dragenter', (ev) => {
      if (state.view !== 'chat' || !hasFiles(ev)) return;
      ev.preventDefault();
      dragDepth++;
      overlay.classList.remove('hidden');
    });
    window.addEventListener('dragover', (ev) => {
      if (state.view !== 'chat' || !hasFiles(ev)) return;
      ev.preventDefault();
      if (ev.dataTransfer) ev.dataTransfer.dropEffect = 'copy';
    });
    window.addEventListener('dragleave', (ev) => {
      if (state.view !== 'chat' || !hasFiles(ev)) return;
      dragDepth = Math.max(0, dragDepth - 1);
      if (dragDepth === 0) overlay.classList.add('hidden');
    });
    window.addEventListener('drop', (ev) => {
      if (state.view !== 'chat') return;
      dragDepth = 0;
      overlay.classList.add('hidden');
      if (!ev.dataTransfer || !ev.dataTransfer.files || !ev.dataTransfer.files.length) return;
      ev.preventDefault();
      enqueueFiles(ev.dataTransfer.files);
    });
    // paste files/images (e.g. screenshot) while in chat and not pasting text into the textarea
    window.addEventListener('paste', (ev) => {
      if (state.view !== 'chat' || !ev.clipboardData) return;
      const files = ev.clipboardData.files;
      if (files && files.length) {
        ev.preventDefault();
        enqueueFiles(files);
      }
    });

    // load older
    $id('btn-load-more').addEventListener('click', loadOlder);

    // lightbox
    $id('lightbox-close').addEventListener('click', closeLightbox);
    $id('lightbox').addEventListener('click', (ev) => { if (ev.target === $id('lightbox') || ev.target.classList.contains('lightbox-stage')) closeLightbox(); });
    $id('lightbox-img').addEventListener('click', (ev) => { if (ev.target === $id('lightbox-img')) closeLightbox(); });

    // keyboard
    window.addEventListener('keydown', (ev) => {
      if (ev.key !== 'Escape') return;
      if (!$id('announcement-sheet').classList.contains('hidden')) { closeAnnouncementSheet(true); return; }
      if (!$id('attach-sheet').classList.contains('hidden')) { closeAttachSheet(true); return; }
      if (!$id('lightbox').classList.contains('hidden')) { closeLightbox(); return; }
      if (!$id('admin-drawer').classList.contains('hidden')) { closeAdminDrawer(); return; }
      if (!$id('online-drawer').classList.contains('hidden')) { closeOnlineDrawer(); return; }
    });

    // visibility / network
    document.addEventListener('visibilitychange', () => {
      if (document.visibilityState !== 'visible' || state.view !== 'chat' || state.ended) return;
      if (!state.ws || state.ws.readyState !== WebSocket.OPEN) {
        state.reconnectDelay = 400;
        connectWS();
      } else {
        clearUnreadIfAtBottom();
      }
    });
    window.addEventListener('online', () => {
      if (state.view === 'chat' && !state.ended && !state.wsConnected) {
        state.reconnectDelay = 400;
        connectWS();
      }
    });

    // best-effort cancel of active uploads when the page closes (avoid stale quota reservations)
    window.addEventListener('pagehide', () => {
      for (const item of state.uploads) {
        if (item.uploadId && (item.status === 'uploading' || item.status === 'preparing')) {
          try {
            fetch(`/api/uploads/${enc(item.uploadId)}`, {
              method: 'DELETE', headers: { 'X-LanRoom': '1' }, credentials: 'same-origin', keepalive: true,
            }).catch(() => {});
          } catch { /* ignore */ }
        }
      }
    });
  }

  function clearUnreadIfAtBottom() {
    if (state.view === 'chat' && isNearBottom() && state.unread > 0) setUnread(0);
  }

  // ---------------------------------------------------------------- init
  function init() {
    els = {
      msgInput: $id('msg-input'),
      messagesWrap: $id('messages-wrap'),
      messages: $id('messages'),
      uploadQueue: $id('upload-queue'),
      connStatus: $id('conn-status'),
    };
    pendingBox = h('div', { id: 'pending-messages' });
    bindEvents();
    // If IndexedDB/history returns via bfcache, resync when shown.
    window.addEventListener('pageshow', (ev) => {
      if (ev.persisted && state.view === 'chat' && !state.ended) {
        state.reconnectDelay = 400;
        connectWS();
      }
    });
    boot().catch((e) => {
      console.error(e);
      showLanding();
      toast('页面初始化失败，请刷新重试', 'error');
    });
  }

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init);
  else init();
})();
