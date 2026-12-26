/* Logs page logic for the admin panel.
 *
 * Loaded by admin.html before admin.js; exposes one global, EIOAdminLogs.
 * Owns the level filter counts and search, the log-level switch that talks to
 * GET/PUT /admin/api/logs/level, and refresh/download/clear.
 */
(function (root) {
  'use strict';

  var LEVELS = ['debug', 'info', 'warn', 'error'];
  var LABELS = { debug: '调试', info: '信息', warn: '警告', error: '错误' };

  function newLevelState() {
    return { level: 'info', defaultLevel: 'info', loaded: false, saving: false, notice: '', error: '' };
  }

  function resetLevel(panel) {
    if (!panel) return;
    panel.level = 'info';
    panel.defaultLevel = 'info';
    panel.loaded = false;
    panel.saving = false;
    panel.notice = '';
    panel.error = '';
  }

  function normalizeLevel(value, fallback) {
    var v = String(value || '').toLowerCase();
    return LEVELS.indexOf(v) >= 0 ? v : fallback;
  }

  function levelOptions(defaultLevel) {
    return LEVELS.map(function (v) {
      return { value: v, label: LABELS[v] + (v === defaultLevel ? '（默认）' : '') };
    });
  }

  function levelLabel(level) {
    return LABELS[normalizeLevel(level, 'info')] || '信息';
  }

  function counts(logs) {
    var c = { ALL: 0, ERROR: 0, WARN: 0, INFO: 0, DEBUG: 0 };
    (Array.isArray(logs) ? logs : []).forEach(function (l) {
      c.ALL++;
      var key = String(l && l.level ? l.level : '').toUpperCase();
      if (key !== 'ALL' && Object.prototype.hasOwnProperty.call(c, key)) c[key]++;
    });
    return c;
  }

  function filtered(logs, levelFilter, search) {
    var q = String(search || '').toLowerCase();
    return (Array.isArray(logs) ? logs : []).filter(function (l) {
      if (levelFilter !== 'ALL' && String(l.level || '').toUpperCase() !== levelFilter) return false;
      if (q && !String(l.message || '').toLowerCase().includes(q)) return false;
      return true;
    });
  }

  async function refreshLevel(vm, ctx, signal) {
    var panel = vm.logLevelPanel;
    if (!panel) return;
    var epoch = ctx.epoch();
    try {
      var res = await ctx.api('/admin/api/logs/level', { signal: signal });
      if (ctx.stale(epoch) || (signal && signal.aborted)) return;
      if (res && typeof res === 'object') {
        panel.defaultLevel = normalizeLevel(res.defaultLevel, 'info');
        panel.level = normalizeLevel(res.level, panel.defaultLevel);
        panel.loaded = true;
        panel.error = '';
      }
    } catch (e) {
      if (ctx.stale(epoch) || (signal && signal.aborted) || ctx.isAbort(e)) return;
      panel.error = '日志级别加载失败：' + (e && e.message ? e.message : '未知错误');
    }
  }

  async function changeLevel(vm, ctx, level) {
    var panel = vm.logLevelPanel;
    if (!panel || panel.saving) return false;
    var next = normalizeLevel(level, '');
    if (!next) return false;
    if (next === panel.level && panel.loaded) return false;
    var epoch = ctx.epoch();
    panel.saving = true;
    panel.notice = '';
    panel.error = '';
    try {
      var res = await ctx.api('/admin/api/logs/level', { method: 'PUT', body: JSON.stringify({ level: next }) });
      if (ctx.stale(epoch)) return false;
      if (res && typeof res === 'object') {
        panel.defaultLevel = normalizeLevel(res.defaultLevel, panel.defaultLevel);
        panel.level = normalizeLevel(res.level, next);
      } else {
        panel.level = next;
      }
      panel.loaded = true;
      panel.notice = '已切换为' + levelLabel(panel.level) + '级别，重启后恢复默认';
      return true;
    } catch (e) {
      if (ctx.stale(epoch)) return false;
      panel.error = '切换日志级别失败：' + (e && e.message ? e.message : '未知错误');
      return false;
    } finally {
      if (!ctx.stale(epoch)) panel.saving = false;
    }
  }

  async function refreshLogs(vm, ctx, signal) {
    var epoch = ctx.epoch();
    vm.isLoadingLogs = true;
    try {
      var logs = await ctx.api('/admin/api/logs?limit=500', { signal: signal });
      if (ctx.stale(epoch)) return;
      vm.logs = logs;
      vm.listErrors.logs = '';
      ctx.nextTick(function () {
        var b = ctx.refs() && ctx.refs().logBox;
        if (b) b.scrollTop = b.scrollHeight;
      });
    } catch (e) {
      if (ctx.stale(epoch) || ctx.isAbort(e)) return;
      vm.listErrors.logs = e && e.message ? e.message : '加载日志失败';
    } finally {
      if (!ctx.stale(epoch)) vm.isLoadingLogs = false;
    }
  }

  async function downloadLogs(vm, ctx) {
    var res;
    try {
      res = await ctx.api('/admin/api/logs/download', { raw: true });
    } catch (e) {
      if (e && e.status === 401) return;
      ctx.alert('下载日志失败：' + (e && e.message ? e.message : '未知错误'));
      return;
    }
    try {
      var blob = await res.blob();
      var url = URL.createObjectURL(blob);
      var a = document.createElement('a');
      a.href = url;
      a.download = 'emby-in-one.log';
      a.click();
      // Some browsers cancel a download revoked in the same turn.
      setTimeout(function () { URL.revokeObjectURL(url); }, 1000);
    } catch (e) {
      ctx.alert('下载日志失败：' + (e && e.message ? e.message : '未知错误'));
    }
  }

  async function clearLogs(vm, ctx) {
    if (!ctx.confirm('确认清空所有日志？')) return;
    try {
      await ctx.api('/admin/api/logs', { method: 'DELETE' });
      vm.logs = [];
    } catch (e) {
      ctx.alert('清空失败：' + (e && e.message ? e.message : '未知错误'));
    }
  }

  root.EIOAdminLogs = {
    LEVELS: LEVELS,
    LABELS: LABELS,
    newLevelState: newLevelState,
    resetLevel: resetLevel,
    normalizeLevel: normalizeLevel,
    levelOptions: levelOptions,
    levelLabel: levelLabel,
    counts: counts,
    filtered: filtered,
    refreshLevel: refreshLevel,
    changeLevel: changeLevel,
    refreshLogs: refreshLogs,
    downloadLogs: downloadLogs,
    clearLogs: clearLogs
  };
})(typeof window !== 'undefined' ? window : globalThis);
