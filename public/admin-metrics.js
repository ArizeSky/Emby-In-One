/* Real-time performance block on the admin overview page.
 *
 * Loaded by admin.html before admin.js; exposes one global, EIOAdminMetrics.
 * admin.js only wires methods to it (same pattern as admin-playback.js).
 *
 * Rules:
 *  - the server keeps no history: each poll returns one sample, and CPU time and
 *    forwarded bytes are cumulative. Percentages and rates are computed here from
 *    two samples and the server's own uptime, never from the browser clock.
 *  - polling runs only while the overview page is open and the tab is visible.
 *  - a missing counter is shown as unknown and never as zero.
 */
(function (root) {
  'use strict';

  var REFRESH_MS = 2000;
  var WINDOW_MS = 5 * 60 * 1000;
  // Two samples further apart than this (hidden tab, page left, lost requests)
  // are not joined by a line and not used for a rate.
  var GAP_MS = 4 * REFRESH_MS;
  // How long the panel waits for the new process before it reports a problem.
  var RESTART_WAIT_MS = 60000;
  var CHART_W = 300;
  var CHART_H = 64;
  var CHART_PAD = 2;
  var PROFILE_NAMES = { standard: '标准', low: '低配' };
  var doc = root.document || (typeof document !== 'undefined' ? document : null);

  // Timers and AbortControllers stay out of the (Vue-reactive) state: a proxied
  // AbortController throws "Illegal invocation" on abort().
  var runtime = new WeakMap();
  function rt(state) {
    var entry = runtime.get(state);
    if (!entry) { entry = { timer: null, controller: null, active: false, action: null }; runtime.set(state, entry); }
    return entry;
  }

  function newState() {
    return {
      loadedOnce: false, error: '', sample: null, points: [], hover: null,
      detailsOpen: false, saving: false, actionError: '', generation: 0,
      // While a restart runs: the startedAt of the process being replaced.
      restartingFrom: '', restartDeadline: 0, notice: ''
    };
  }

  function number(value) { return typeof value === 'number' && isFinite(value) ? value : null; }

  // --- formatting -----------------------------------------------------------
  function bytes(value) {
    var n = number(value);
    if (n === null) return '未知';
    var units = ['B', 'KB', 'MB', 'GB', 'TB'];
    var i = 0;
    while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
    return (i === 0 || n >= 100 ? Math.round(n) : n.toFixed(1)) + ' ' + units[i];
  }
  function rate(value) { return number(value) === null ? '—' : bytes(value) + '/s'; }
  function percent(value) {
    var n = number(value);
    if (n === null) return '—';
    return (n < 10 ? n.toFixed(1) : Math.round(n)) + '%';
  }
  function cores(value) {
    var n = number(value);
    return n === null ? '未知' : (Math.round(n * 10) / 10) + ' 核';
  }
  function duration(ms) {
    var n = number(ms);
    if (n === null) return '未知';
    var minutes = Math.floor(n / 60000);
    if (minutes < 1) return Math.floor(n / 1000) + ' 秒';
    var days = Math.floor(minutes / 1440);
    var hours = Math.floor(minutes % 1440 / 60);
    if (days > 0) return days + ' 天 ' + hours + ' 小时';
    return hours > 0 ? hours + ' 小时 ' + minutes % 60 + ' 分' : minutes + ' 分钟';
  }
  function scopeName(part) { return part && part.scope === 'cgroup' ? '容器' : '整机'; }
  function profileName(name) { return PROFILE_NAMES[name] || name || '未知'; }

  // --- samples --------------------------------------------------------------
  function share(used, limit) {
    return number(used) === null || !(limit > 0) ? null : Math.min(100, used / limit * 100);
  }
  function growth(now, before) {
    return number(now) === null || number(before) === null || now < before ? null : now - before;
  }

  function apply(state, sample) {
    if (!sample || typeof sample !== 'object' || !sample.process || !sample.system || number(sample.uptimeMs) === null) {
      throw new Error('性能数据格式无效');
    }
    var previous = state.sample;
    // After a restart every counter starts again, so the old curve is dropped.
    if (previous && previous.startedAt !== sample.startedAt) { previous = null; state.points = []; }
    var elapsed = previous ? sample.uptimeMs - previous.uptimeMs : 0;
    var usable = elapsed > 0 && elapsed <= GAP_MS;
    function cpu(now, before, count) {
      var used = usable ? growth(now, before) : null;
      return used === null || !(count > 0) ? null : Math.min(100, used / (elapsed / 1000) / count * 100);
    }
    var forwarded = usable ? growth(sample.forwardedBytes, previous.forwardedBytes) : null;
    var system = sample.system;
    // Frozen points are plain data for Vue: no proxy per point on each poll.
    var point = Object.freeze({
      t: sample.uptimeMs,
      cpu: cpu(sample.process.cpuSeconds, previous && previous.process.cpuSeconds, sample.process.cores),
      cpuAll: cpu(system.cpu.usedSeconds, previous && previous.system.cpu.usedSeconds, system.cpu.cores),
      memory: share(sample.process.memory, system.memory.limit),
      memoryAll: share(system.memory.used, system.memory.limit),
      memoryBytes: number(sample.process.memory),
      memoryAllBytes: number(system.memory.used),
      inFlight: number(sample.inFlight),
      rate: forwarded === null ? null : forwarded / (elapsed / 1000)
    });
    state.points = state.points.filter(function (p) { return p.t < point.t && p.t >= point.t - WINDOW_MS; }).concat(point);
    state.sample = sample;
    if (state.restartingFrom && state.restartingFrom !== sample.startedAt) {
      state.restartingFrom = '';
      state.notice = '重启完成，当前按「' + profileName(sample.profile && sample.profile.running) + '」模式运行。';
    }
  }

  // --- charts ---------------------------------------------------------------
  function round(n) { return Math.round(n * 10) / 10; }

  function linePath(points, key, max) {
    if (!points.length) return '';
    var start = points[points.length - 1].t - WINDOW_MS;
    var path = '';
    var last = null;
    points.forEach(function (p) {
      if (p[key] === null) { last = null; return; }
      var x = round((p.t - start) / WINDOW_MS * CHART_W);
      var y = round(CHART_H - CHART_PAD - Math.min(1, p[key] / max) * (CHART_H - 2 * CHART_PAD));
      // "h0" gives a lone sample a visible dot through the round line cap.
      path += last !== null && p.t - last <= GAP_MS ? 'L' + x + ' ' + y : 'M' + x + ' ' + y + 'h0';
      last = p.t;
    });
    return path;
  }

  function peak(points, key) {
    return points.reduce(function (max, p) { return p[key] !== null && p[key] > max ? p[key] : max; }, 0);
  }

  // The sample under the pointer, or null when that moment has no sample.
  function hoveredPoint(state) {
    if (state.hover === null || !state.points.length) return null;
    var target = state.points[state.points.length - 1].t - WINDOW_MS * (1 - state.hover);
    var best = null;
    state.points.forEach(function (p) {
      if (best === null || Math.abs(p.t - target) < Math.abs(best.t - target)) best = p;
    });
    return Math.abs(best.t - target) <= GAP_MS ? best : null;
  }

  // The four charts share the pointer position, so one hover compares them.
  function hover(state, event) {
    if (!state || !event || !event.currentTarget) return;
    var box = event.currentTarget.getBoundingClientRect();
    state.hover = box.width > 0 ? Math.min(1, Math.max(0, (event.clientX - box.left) / box.width)) : null;
  }
  function unhover(state) { if (state) state.hover = null; }

  function card(state, shown, spec) {
    var points = state.points;
    var series = spec.series.map(function (s) {
      return { name: s.name, className: s.className, text: s.text(shown), path: linePath(points, s.key, spec.max) };
    });
    return {
      key: spec.key, title: spec.title, hint: spec.hint, value: spec.value, sub: spec.sub,
      top: spec.top, series: series, label: spec.title + '，最近 5 分钟曲线，当前 ' + spec.value + '，' + spec.sub
    };
  }

  function buildCards(state) {
    var sample = state.sample;
    var points = state.points;
    var now = points[points.length - 1];
    var shown = hoveredPoint(state) || now;
    var cpuScope = scopeName(sample.system.cpu);
    var memory = sample.system.memory;
    var memoryScope = scopeName(memory);
    var inFlightPeak = peak(points, 'inFlight');
    var ratePeak = peak(points, 'rate');
    return [
      card(state, shown, {
        key: 'cpu', title: 'CPU 占用', max: 100, top: '100%',
        hint: '本程序占可用核心的比例；' + cpuScope + '为所有进程合计',
        value: percent(now.cpu), sub: '可用 ' + cores(sample.process.cores),
        series: [
          { key: 'cpu', name: '本程序', className: 'metrics-own', text: function (p) { return percent(p.cpu); } },
          { key: 'cpuAll', name: cpuScope, className: 'metrics-all', text: function (p) { return percent(p.cpuAll); } }
        ]
      }),
      card(state, shown, {
        key: 'memory', title: '内存占用', max: 100, top: memory.limit > 0 ? bytes(memory.limit) : '上限未知',
        hint: '本程序实际占用的物理内存；' + memoryScope + '不含可回收的文件缓存',
        value: bytes(now.memoryBytes), sub: '可用上限 ' + (memory.limit > 0 ? bytes(memory.limit) : '未知'),
        series: [
          { key: 'memory', name: '本程序', className: 'metrics-own', text: function (p) { return bytes(p.memoryBytes); } },
          { key: 'memoryAll', name: memoryScope, className: 'metrics-all', text: function (p) { return bytes(p.memoryAllBytes); } }
        ]
      }),
      card(state, shown, {
        key: 'inFlight', title: '处理中的请求', max: Math.max(4, inFlightPeak), top: String(Math.max(4, inFlightPeak)),
        hint: '尚未结束的请求，包含正在播放的视频流；不含本监控自身的请求',
        value: now.inFlight === null ? '未知' : String(now.inFlight), sub: '5 分钟内最高 ' + inFlightPeak,
        series: [{ key: 'inFlight', name: '请求数', className: 'metrics-own', text: function (p) { return p.inFlight === null ? '未知' : String(p.inFlight); } }]
      }),
      card(state, shown, {
        key: 'rate', title: '媒体转发流量', max: Math.max(1024 * 1024, ratePeak), top: rate(Math.max(1024 * 1024, ratePeak)),
        hint: '经本机转发给客户端的媒体数据；直连播放（302）不经过本机，不计入',
        value: rate(now.rate), sub: '启动以来共 ' + bytes(sample.forwardedBytes),
        series: [{ key: 'rate', name: '流量', className: 'metrics-own', text: function (p) { return rate(p.rate); } }]
      })
    ];
  }

  function cacheText(cache) {
    if (!cache) return '未知';
    return bytes(cache.bytes) + ' / ' + bytes(cache.maxBytes) + '（' + cache.entries + ' 项）';
  }

  function buildDetails(sample) {
    var go = sample.process.runtime || {};
    var caches = sample.caches || {};
    var profile = sample.profile || {};
    return [
      { label: '运行时间', value: duration(sample.uptimeMs) },
      { label: '资源模式', value: profileName(profile.running) },
      { label: '可用核心与内存', value: cores(sample.process.cores) + (sample.system.cpu.cores !== sample.process.cores ? '（整机 ' + cores(sample.system.cpu.cores) + '）' : '') + '，' + (sample.system.memory.limit > 0 ? bytes(sample.system.memory.limit) : '内存未知') },
      { label: '协程数', value: number(go.goroutines) === null ? '未知' : String(go.goroutines) },
      { label: 'Go 堆内存', value: bytes(go.heapBytes) },
      { label: '最近一次 GC 暂停', value: go.gcCount > 0 ? go.lastGcPauseMs.toFixed(2) + ' 毫秒（累计 ' + go.gcCount + ' 次）' : '尚未发生' },
      { label: '数据库大小', value: bytes(sample.databaseBytes) },
      { label: 'ID 映射数', value: String(sample.idMappings) },
      { label: '上游列表缓存', value: cacheText(caches.snapshots) },
      { label: '浏览结果缓存', value: cacheText(caches.browse) }
    ];
  }

  // Everything the template needs, or null before the first sample.
  function view(state) {
    if (!state || !state.sample || !state.points.length) return null;
    var sample = state.sample;
    var profile = sample.profile || {};
    var reasons = Array.isArray(profile.lowReasons) ? profile.lowReasons : [];
    var point = hoveredPoint(state);
    var newest = state.points[state.points.length - 1];
    return {
      cards: buildCards(state),
      details: state.detailsOpen ? buildDetails(sample) : [],
      cursor: point ? round((1 - (newest.t - point.t) / WINDOW_MS) * CHART_W) : null,
      moment: point && point !== newest ? Math.round((newest.t - point.t) / 1000) + ' 秒前' : '',
      lackCPU: reasons.indexOf('cpu') >= 0,
      lackMemory: reasons.indexOf('memory') >= 0,
      recommendLow: reasons.length > 0,
      canRestart: sample.canRestart === true,
      machine: cores(sample.process.cores) + '、' + (sample.system.memory.limit > 0 ? bytes(sample.system.memory.limit) + ' 内存' : '内存大小未知'),
      pendingRestart: profile.saved && profile.running && profile.saved !== profile.running
        ? '资源模式已改为「' + profileName(profile.saved) + '」，重启后生效；当前仍按「' + profileName(profile.running) + '」运行。' : ''
    };
  }

  // --- polling --------------------------------------------------------------
  function suspend(state) {
    var r = rt(state);
    state.generation++;
    clearTimeout(r.timer);
    r.timer = null;
    if (r.controller) r.controller.abort();
    r.controller = null;
  }

  function restartOverdue(state) {
    if (Date.now() < state.restartDeadline) return false;
    state.restartingFrom = '';
    return true;
  }

  // refresh(state, { api }) starts polling; options.api is admin.js's
  // authenticated fetch helper (it handles 401 itself).
  function refresh(state, options) {
    if (!state || !options || typeof options.api !== 'function') return Promise.resolve();
    var r = rt(state);
    r.active = true;
    r.options = options;
    if (!r.onVisibility && doc && doc.addEventListener) {
      r.onVisibility = function () {
        if (doc.hidden) suspend(state);
        else refresh(state, r.options);
      };
      doc.addEventListener('visibilitychange', r.onVisibility);
    }
    suspend(state);
    if (doc && doc.hidden) return Promise.resolve();
    var generation = state.generation;
    var controller = r.controller = new AbortController();
    return Promise.resolve()
      .then(function () { return options.api('/admin/api/metrics', { signal: controller.signal }); })
      .then(function (sample) {
        if (generation !== state.generation) return;
        apply(state, sample);
        state.error = '';
        // Still the old process: it may never have stopped.
        if (state.restartingFrom && restartOverdue(state)) state.actionError = '程序没有按预期重启，请重试或手动重启';
        state.loadedOnce = true;
      })
      .catch(function (error) {
        if (generation !== state.generation) return;
        if (error && error.status === 401) {
          // Signed out in another tab: api() has no token left to end this
          // session with, and retrying cannot succeed.
          leave(state);
          state.restartingFrom = '';
          state.error = '登录已失效，请刷新页面重新登录';
          return;
        }
        // Expected while the program is down; polling goes on either way.
        if (state.restartingFrom && !restartOverdue(state)) return;
        state.error = '性能数据获取失败：' + ((error && error.message) || '未知错误') + '（自动重试中）';
      })
      .then(function () {
        if (generation !== state.generation) return;
        r.controller = null;
        r.timer = setTimeout(function () { r.timer = null; refresh(state, r.options); }, REFRESH_MS);
      });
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
    state.hover = null;
    suspend(state);
  }

  // reset() is called on logout: forget everything the previous session saw.
  function reset(state) {
    if (!state) return;
    leave(state);
    rt(state).action = null;
    var fresh = newState();
    for (var key in fresh) if (key !== 'generation') state[key] = fresh[key];
  }

  // A restart cuts off running playback, so somebody watching needs a yes.
  function confirmRestart(state, options) {
    var playing = state.sample && state.sample.playing;
    return !(playing > 0) || !options.confirm ||
      options.confirm('当前有 ' + playing + ' 个播放正在进行，重启可能会中断它们。确定现在重启？');
  }

  function put(options, body) {
    return options.api('/admin/api/settings', { method: 'PUT', body: JSON.stringify(body) });
  }

  // run guards one button action: no double clicks, and nothing is sent or
  // written back after a logout. work gets a check for that and resolves to the
  // startedAt of the process it asked to restart, if any.
  function run(state, work) {
    var r = rt(state);
    var action = r.action = {};
    state.saving = true;
    state.actionError = '';
    state.notice = '';
    return Promise.resolve().then(function () {
      return work(function () { return r.action === action; });
    }).then(function (from) { return { from: from || '' }; }, function (error) {
      return { from: '', message: ((error && error.prefix) || '保存失败：') + ((error && error.message) || '未知错误') };
    }).then(function (result) {
      if (r.action !== action) return;
      state.saving = false;
      state.actionError = result.message || '';
      if (result.from) {
        state.error = '';
        state.restartingFrom = result.from;
        state.restartDeadline = Date.now() + RESTART_WAIT_MS;
      }
      // A poll sent before the action would show the old answer once more;
      // starting a new one drops it.
      if (r.active) return refresh(state, r.options);
    });
  }

  function requestRestart(state, options, prefix) {
    var from = state.sample.startedAt;
    return options.api('/admin/api/restart', { method: 'POST' }).then(function () {
      return from;
    }, function (error) {
      throw { prefix: prefix, message: error && error.message };
    });
  }

  // choose(state, 'low' | 'keep', { api, confirm }) stores the answer to the
  // low-resource recommendation on the server, so no other browser asks again.
  // The profile only takes effect at the next start, so 'low' also restarts the
  // program where that is possible.
  function choose(state, answer, options) {
    if (!state || state.saving || !state.sample) return Promise.resolve();
    if (answer !== 'low') return run(state, function () { return put(options, { resourceHintDismissed: true }); });
    var restarts = state.sample.canRestart === true;
    if (restarts && !confirmRestart(state, options)) return Promise.resolve();
    return run(state, function (alive) {
      return put(options, { resourceProfile: 'low' }).then(function () {
        if (restarts && alive()) return requestRestart(state, options, '设置已保存，但重启失败：');
      });
    });
  }

  // The button is always on the page, so it asks even when nothing is playing.
  function restart(state, options) {
    if (!state || state.saving || !state.sample || !confirmRestart(state, options)) return Promise.resolve();
    if (!(state.sample.playing > 0) && options.confirm && !options.confirm('确定重启程序？通常需要十几秒，期间无法访问。')) return Promise.resolve();
    return run(state, function () { return requestRestart(state, options, '重启失败：'); });
  }

  root.EIOAdminMetrics = {
    REFRESH_MS: REFRESH_MS, RESTART_WAIT_MS: RESTART_WAIT_MS, WINDOW_MS: WINDOW_MS, CHART_W: CHART_W, CHART_H: CHART_H,
    newState: newState, refresh: refresh, leave: leave, reset: reset, choose: choose, restart: restart,
    view: view, hover: hover, unhover: unhover
  };
})(typeof window !== 'undefined' ? window : globalThis);
