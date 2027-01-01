/* Read-only "current playback" panel (admin).
 *
 * Loaded by admin.html before admin.js; exposes one global, EIOAdminPlayback.
 * admin.js only wires methods to it (same pattern as admin-activity.js and
 * admin-theme.js), so the panel logic does not grow admin.js.
 *
 * Rules:
 *  - strictly observational: the only request is GET /admin/api/playback/active.
 *    There is no release/stop action here (manual release is a later design).
 *  - remaining time is computed from the server's own serverNow/expiresAt pair,
 *    never from the browser clock, so a skewed client cannot misreport expiry.
 *  - auto-refresh runs only while the page is open; leave()/reset() stop the
 *    timer and abort the in-flight request, and a late response from an older
 *    generation is dropped.
 */
(function (root) {
  'use strict';

  var REFRESH_MS = 10000;
  var doc = root.document || (typeof document !== 'undefined' ? document : null);

  // Timers and AbortControllers never live on the (Vue-reactive) state: a
  // proxied AbortController throws "Illegal invocation" on abort(). They are
  // kept here, keyed by the state object the panel always passes back.
  var runtime = typeof WeakMap === 'function' ? new WeakMap() : null;
  function rt(state) {
    if (!runtime) return state.__rt || (state.__rt = {});
    var entry = runtime.get(state);
    if (!entry) { entry = { timer: null, controller: null, active: false }; runtime.set(state, entry); }
    return entry;
  }

  var STATE_META = {
    playing: { label: '播放中', className: 'bg-green-50 text-green-700', hint: '有存活的播放会话持有该名额' },
    reserved: { label: '已预留', className: 'bg-blue-50 text-blue-600', hint: '已获取播放信息，播放尚未开始' },
    takeover: { label: '切换中', className: 'bg-amber-50 text-amber-700', hint: '新的播放协商进行中，上一个播放仍在计入' },
    unclaimed: { label: '无会话', className: 'bg-slate-100 text-slate-600', hint: '仅由取流请求或心跳计入，没有确认的播放会话' }
  };

  function stateMeta(state) {
    return STATE_META[state] || { label: state || '未知', className: 'bg-slate-100 text-slate-600', hint: '' };
  }

  function newState() {
    return {
      loading: false, loadedOnce: false, error: '',
      serverNow: '', heartbeatSeconds: 0, servers: [], units: [],
      generation: 0, autoRefresh: true
    };
  }

  function parseTime(value) {
    if (!value) return NaN;
    var ms = Date.parse(value);
    return isFinite(ms) ? ms : NaN;
  }

  // "剩余 2 分 05 秒" relative to the server's own clock.
  function remaining(expiresAt, serverNow) {
    var end = parseTime(expiresAt);
    var now = parseTime(serverNow);
    if (!isFinite(end) || !isFinite(now)) return '';
    var seconds = Math.max(0, Math.round((end - now) / 1000));
    var minutes = Math.floor(seconds / 60);
    var rest = seconds % 60;
    return minutes > 0 ? minutes + ' 分 ' + (rest < 10 ? '0' : '') + rest + ' 秒' : rest + ' 秒';
  }

  // "35 秒前" relative to the server's own clock.
  function ago(at, serverNow) {
    var then = parseTime(at);
    var now = parseTime(serverNow);
    if (!isFinite(then) || !isFinite(now)) return '暂无记录';
    var seconds = Math.max(0, Math.round((now - then) / 1000));
    if (seconds < 60) return seconds + ' 秒前';
    var minutes = Math.floor(seconds / 60);
    if (minutes < 60) return minutes + ' 分钟前';
    return Math.floor(minutes / 60) + ' 小时前';
  }

  function localTime(value) {
    var ms = parseTime(value);
    if (!isFinite(ms)) return '暂无记录';
    var d = new Date(ms);
    function pad(n) { return (n < 10 ? '0' : '') + n; }
    return d.getFullYear() + '-' + pad(d.getMonth() + 1) + '-' + pad(d.getDate()) + ' ' +
      pad(d.getHours()) + ':' + pad(d.getMinutes()) + ':' + pad(d.getSeconds());
  }

  function serverLabel(entry) {
    if (!entry) return '';
    if (entry.serverName) return entry.serverName;
    return entry.serverKnown === false ? '已移除的服务器 (' + entry.serverId + ')' : entry.serverId;
  }

  function userLabel(unit) {
    if (!unit) return '';
    if (unit.username) return unit.username;
    return unit.userKnown === false ? '已删除的用户 (' + unit.userId + ')' : unit.userId;
  }

  function limitLabel(server) {
    var max = Number(server && server.maxConcurrent) || 0;
    return max > 0 ? (server.active + ' / ' + max) : (server.active + ' / 不限');
  }

  function atLimit(server) {
    var max = Number(server && server.maxConcurrent) || 0;
    return max > 0 && server.active >= max;
  }

  // Human description of the external-player part of a unit.
  function handoffLabel(handoff) {
    if (!handoff) return '';
    if (handoff.inFlight > 0) return '外部播放器读取中（' + handoff.inFlight + ' 个请求）';
    return handoff.confirmed ? '外部播放器（等待重连）' : '外部播放器（未确认）';
  }

  // Human description of the actual media delivery part of a unit.
  function mediaStreamLabel(mediaStream) {
    if (!mediaStream) return '';
    if (mediaStream.inFlight > 0) return '视频流读取中（' + mediaStream.inFlight + ' 个请求）';
    return mediaStream.confirmed ? '视频流（等待重连）' : '视频流（未确认）';
  }

  // Capacity metadata prefers the proof that is closing the gap between
  // requests: actual media writes first, then session heartbeats and handoffs.
  function lastActivityAt(unit) {
    if (!unit) return '';
    if (unit.mediaStream) return unit.mediaStream.lastActivityAt || '';
    if (unit.session) return unit.session.lastHeartbeatAt || '';
    if (unit.handoff) return unit.handoff.lastActivityAt || '';
    return '';
  }

  function expiresAt(unit) {
    if (!unit) return '';
    if (unit.mediaStream) return unit.mediaStream.expiresAt || '';
    if (unit.session) return unit.session.expiresAt || '';
    if (unit.handoff) return unit.handoff.expiresAt || '';
    return '';
  }

  function reading(unit) {
    return !!(unit && ((unit.mediaStream && unit.mediaStream.inFlight > 0) || (unit.handoff && unit.handoff.inFlight > 0)));
  }

  function apply(state, payload) {
    state.serverNow = payload && payload.serverNow || '';
    state.heartbeatSeconds = Number(payload && payload.heartbeatSeconds) || 0;
    state.servers = Array.isArray(payload && payload.servers) ? payload.servers : [];
    state.units = Array.isArray(payload && payload.units) ? payload.units : [];
  }

  function abort(state) {
    var r = rt(state);
    if (r.controller) {
      try { r.controller.abort(); } catch (e) { /* ignore */ }
    }
    r.controller = null;
  }

  function stopTimer(state) {
    var r = rt(state);
    if (r.timer) {
      clearTimeout(r.timer);
      r.timer = null;
    }
  }

  function schedule(state, options) {
    stopTimer(state);
    var r = rt(state);
    if (!state.autoRefresh || !r.active || doc?.hidden) return;
    r.timer = setTimeout(function () {
      r.timer = null;
      refresh(state, options);
    }, REFRESH_MS);
  }

  // refresh(state, { api }) loads one snapshot; options.api is admin.js's
  // authenticated fetch helper (it handles 401 itself).
  function refresh(state, options) {
    if (!state || !options || typeof options.api !== 'function') return Promise.resolve();
    var r = rt(state);
    r.active = true;
    r.options = options;
    if (!r.onVisibility && doc) {
      r.onVisibility = function () {
        if (doc.hidden) suspend(state);
        else refresh(state, r.options);
      };
      doc.addEventListener('visibilitychange', r.onVisibility);
    }
    suspend(state);
    if (doc?.hidden) return Promise.resolve();
    var generation = state.generation;
    var controller = typeof AbortController === 'function' ? new AbortController() : null;
    r.controller = controller;
    state.loading = true;
    var request;
    try {
      request = Promise.resolve(options.api('/admin/api/playback/active', controller ? { signal: controller.signal } : {}));
    } catch (error) {
      request = Promise.reject(error);
    }
    return request
      .then(function (payload) {
        if (generation !== state.generation) return;
        apply(state, payload);
        state.error = '';
        state.loadedOnce = true;
      }, function (error) {
        if (generation !== state.generation) return;
        if (error && error.name === 'AbortError') return;
        state.error = (error && error.message) || '加载失败';
      })
      .then(function () {
        if (generation !== state.generation) return;
        state.loading = false;
        if (r.controller === controller) r.controller = null;
        schedule(state, options);
      });
  }

  function setAutoRefresh(state, enabled, options) {
    if (!state) return;
    state.autoRefresh = !!enabled;
    if (state.autoRefresh) schedule(state, options);
    else stopTimer(state);
  }

  function suspend(state) {
    state.generation++;
    stopTimer(state);
    abort(state);
    state.loading = false;
  }

  function leave(state) {
    if (!state) return;
    var r = rt(state);
    r.active = false;
    if (r.onVisibility) {
      doc.removeEventListener('visibilitychange', r.onVisibility);
      r.onVisibility = null;
    }
    r.options = null;
    suspend(state);
  }

  // reset() is called on logout: forget everything the previous session saw.
  function reset(state) {
    if (!state) return;
    leave(state);
    var fresh = newState();
    for (var key in fresh) {
      if (key !== 'generation' && Object.prototype.hasOwnProperty.call(fresh, key)) state[key] = fresh[key];
    }
  }

  root.EIOAdminPlayback = {
    REFRESH_MS: REFRESH_MS,
    newState: newState,
    refresh: refresh,
    setAutoRefresh: setAutoRefresh,
    leave: leave,
    reset: reset,
    stateMeta: stateMeta,
    remaining: remaining,
    ago: ago,
    localTime: localTime,
    serverLabel: serverLabel,
    userLabel: userLabel,
    limitLabel: limitLabel,
    atLimit: atLimit,
    handoffLabel: handoffLabel,
    mediaStreamLabel: mediaStreamLabel,
    lastActivityAt: lastActivityAt,
    expiresAt: expiresAt,
    reading: reading
  };
})(typeof window !== 'undefined' ? window : globalThis);
