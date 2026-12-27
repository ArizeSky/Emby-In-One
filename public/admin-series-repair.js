/* Per-series ID repair for the admin panel.
 *
 * Loaded by admin.html before admin.js; exposes one global,
 * EIOAdminSeriesRepair. The administrator searches a series by name, picks it
 * and confirms; POST /admin/api/series-repair does the work. The search goes
 * through the ordinary item listing, so the picked ID is the virtual one.
 */
(function (root) {
  'use strict';

  function newState() {
    return { open: false, term: '', searching: false, searched: false, truncated: false, rows: [], picked: null, running: false, result: '', error: '', servers: [], serial: 0 };
  }

  function reset(panel) {
    // A reply still on its way belongs to the old serial and is dropped.
    if (panel) Object.assign(panel, newState(), { serial: panel.serial + 1 });
  }

  function open(panel) {
    reset(panel);
    panel.open = true;
  }

  function errorText(e) { return e && e.message ? e.message : '未知错误'; }

  async function search(panel, ctx) {
    var term = panel.term.trim();
    if (!term || panel.running) return;
    var serial = ++panel.serial;
    Object.assign(panel, { searching: true, searched: false, rows: [], picked: null, result: '', error: '', servers: [] });
    try {
      var query = new URLSearchParams({ SearchTerm: term, IncludeItemTypes: 'Series', Recursive: 'true', Fields: 'ProductionYear', Limit: '30' });
      var body = await ctx.api('/Users/Me/Items?' + query);
      if (serial !== panel.serial) return;
      var items = body && Array.isArray(body.Items) ? body.Items : [];
      panel.rows = items.filter(function (item) { return item && item.Id && item.Type === 'Series'; }).map(function (item) {
        return { id: String(item.Id), name: item.Name || '未命名', year: item.ProductionYear || '' };
      });
      panel.truncated = items.length >= 30;
      panel.searched = true;
    } catch (e) {
      if (serial === panel.serial) panel.error = '搜索失败：' + errorText(e);
    } finally {
      if (serial === panel.serial) panel.searching = false;
    }
  }

  function pick(panel, row) {
    if (!panel.running) Object.assign(panel, { picked: row, result: '', error: '', servers: [] });
  }

  function resultText(result) {
    var r = result || {};
    if (r.separated > 0) {
      return '已把误合并的剧集拆开：分出 ' + r.separated + ' 部剧、' + (r.episodesSeparated || 0) + ' 集。请在客户端刷新后查看。';
    }
    return '没有发现误合并。已清除这部剧的缓存并重新查找，现有 ' + (r.copies || 0) + ' 个来源。';
  }

  async function run(panel, ctx) {
    if (!panel.picked || panel.running) return;
    var serial = ++panel.serial;
    Object.assign(panel, { running: true, searching: false, result: '', error: '', servers: [] });
    try {
      var result = await ctx.api('/admin/api/series-repair', { method: 'POST', body: JSON.stringify({ itemId: panel.picked.id }) });
      if (serial === panel.serial) panel.result = resultText(result);
    } catch (e) {
      if (serial !== panel.serial) return;
      panel.error = errorText(e);
      panel.servers = e && e.data && Array.isArray(e.data.servers) ? e.data.servers : [];
    } finally {
      if (serial === panel.serial) panel.running = false;
    }
  }

  root.EIOAdminSeriesRepair = { newState: newState, reset: reset, open: open, search: search, pick: pick, run: run, resultText: resultText };
})(typeof window !== 'undefined' ? window : globalThis);
