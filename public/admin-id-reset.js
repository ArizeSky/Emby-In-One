(function (root) {
  'use strict';

  var path = '/admin/api/id-reset';
  var timers = new WeakMap();

  function newState() {
    return { open: false, generation: 0, records: null, mappings: 0, unmatched: 0,
      running: false, pending: false, phase: '', error: '', result: '', deadline: 0, last: null };
  }

  function reset(panel) {
    clearTimeout(timers.get(panel));
    timers.delete(panel);
    Object.assign(panel, newState(), { generation: panel.generation + 1 });
  }

  function poll(panel, ctx) {
    timers.set(panel, setTimeout(function () { refresh(panel, ctx); }, 1500));
  }

  function waitForRestart(panel, ctx) {
    if (!panel.deadline) panel.deadline = Date.now() + 60000;
    if (Date.now() >= panel.deadline) {
      panel.running = false;
      panel.phase = '';
      panel.error = '未能确认重启结果，请重新打开查看';
      return;
    }
    panel.running = true;
    panel.phase = '正在等待程序重启';
    poll(panel, ctx);
  }

  async function refresh(panel, ctx) {
    var generation = panel.generation;
    try {
      var data = await ctx.api(path);
      if (generation !== panel.generation) return;
      var job = data.job;
      var last = data.last;
      panel.records = data.records;
      panel.mappings = data.mappings;
      panel.unmatched = data.unmatched;
      // A failed backup leaves only the job; it can be cleared like a result.
      panel.last = last || (job && job.error ? { phase: 'failed' } : null);
      panel.pending = !!last && last.phase === 'pending';
      panel.running = !!job && job.running;
      panel.error = panel.result = panel.phase = '';
      if (panel.running) {
        panel.phase = job.phase || '正在备份';
        poll(panel, ctx);
      } else if (job && job.error) {
        panel.error = job.error;
      } else if (panel.pending && data.canRestart) {
        waitForRestart(panel, ctx);
      } else if (panel.pending) {
        panel.phase = '请手动重启程序以完成重置';
      } else if (last && last.phase === 'done') {
        panel.result = '重置完成，已迁移 ' + last.migrated + ' 条记录';
      } else if (last && last.phase === 'failed') {
        panel.error = '重置失败，数据未改动：' + last.message;
      }
    } catch (err) {
      if (generation !== panel.generation) return;
      if (panel.running && (!err.status || err.status >= 500)) return waitForRestart(panel, ctx);
      panel.running = false;
      panel.phase = '';
      panel.error = err.message || '读取重置状态失败';
    }
  }

  function open(panel, ctx) {
    reset(panel);
    panel.open = true;
    return refresh(panel, ctx);
  }

  async function submit(panel, ctx, cancel) {
    if (!panel.open || panel.running || !panel.records) return;
    if (!cancel && (panel.pending || !ctx.confirm('确定重置全部 ID 映射？程序将重启，播放会中断，所有客户端都需要刷新或重新登录。'))) return;
    var generation = panel.generation;
    panel.running = true;
    panel.deadline = 0;
    panel.phase = cancel ? '正在清除' : '正在备份';
    panel.error = panel.result = '';
    try {
      await ctx.api(path, { method: cancel ? 'DELETE' : 'POST' });
      if (generation === panel.generation) await refresh(panel, ctx);
    } catch (err) {
      if (generation !== panel.generation) return;
      if (!cancel && !err.status) return waitForRestart(panel, ctx);
      panel.running = false;
      panel.phase = '';
      panel.error = err.message || '操作失败';
    }
  }

  root.EIOAdminIdReset = { newState: newState, reset: reset, open: open, submit: submit };
})(typeof window !== 'undefined' ? window : globalThis);
