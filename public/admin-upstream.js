/* Upstream node logic for the admin panel.
 *
 * Loaded by admin.html before admin.js; exposes one global, EIOAdminUpstream.
 * admin.js keeps the thin method wiring so the existing tests and templates
 * keep calling the same methods. This module owns the server form, the
 * playback-mode choice (proxy / direct), the node tabs and search filters, and
 * the node actions (save, delete, reconnect, aggregation switch).
 */
(function (root) {
  'use strict';

  var DIRECT_CONFIRM_TEXT = '开启后仅管理员直连，普通用户仍由 EIO 中转。如需授权：用户管理 → 编辑用户 → 打开「允许直连播放」。';

  function normalizePlaybackMode(mode) {
    return mode === 'direct' ? 'direct' : 'proxy';
  }

  function playbackModeLabel(mode) {
    return normalizePlaybackMode(mode) === 'direct' ? '直连' : '中转';
  }

  function playbackModeHint(mode) {
    if (normalizePlaybackMode(mode) === 'direct') {
      return '管理员和已授权用户的视频、音频与字幕请求会 302 跳转到上游，由客户端直接从上游下载，不经过 EIO；可选开启下方「图片直连」；其他用户和内置网页播放仍由 EIO 中转。';
    }
    return '视频由 EIO 从上游取回，再发给播放器，流量经过本机。上游跳转到网盘或 CDN 时，可开启下方「播放 302 直通」，让播放器直接下载。';
  }

  function nodeKey(server) {
    if (!server) return '';
    return server.id !== undefined && server.id !== null ? server.id : server.index;
  }

  function emptyServerForm() {
    return {
      name: '', url: '', username: '', password: '', apiKey: '',
      streamingUrlsText: '', authType: 'password', playbackMode: 'proxy',
      spoofClient: 'passthrough', uaProfileId: '', expectedIdentityBinding: null,
      followRedirects: true, proxyId: null, priorityMetadata: false, directRedirect: false,
      directImages: false,
      pagedScan: false, maxConcurrent: 0, clearPassword: false,
      customUserAgent: '', customClient: '', customClientVersion: '', customDeviceName: '', customDeviceId: ''
    };
  }

  // List rows carry read-only runtime state, so the edit form picks only the
  // writable fields and remembers the identity binding the operator saw.
  function serverFormFromRow(s) {
    s = s || {};
    var streaming = (s.streamingUrls && s.streamingUrls.length ? s.streamingUrls : (s.streamingUrl ? [s.streamingUrl] : []));
    var spoofClient = s.spoofClient || 'passthrough';
    var uaProfileId = s.uaProfileId || '';
    return {
      name: s.name || '', url: s.url || '',
      username: s.username || '', password: '', apiKey: '',
      authType: s.authType || 'password',
      playbackMode: normalizePlaybackMode(s.playbackMode),
      spoofClient: spoofClient,
      uaProfileId: uaProfileId,
      expectedIdentityBinding: { spoofClient: spoofClient, uaProfileId: uaProfileId },
      followRedirects: s.followRedirects !== false,
      proxyId: s.proxyId || null,
      priorityMetadata: !!s.priorityMetadata,
      directRedirect: !!s.directRedirect,
      directImages: !!s.directImages,
      pagedScan: !!s.pagedScan,
      maxConcurrent: s.maxConcurrent || 0,
      clearPassword: false,
      customUserAgent: s.customUserAgent || '',
      customClient: s.customClient || '',
      customClientVersion: s.customClientVersion || '',
      customDeviceName: s.customDeviceName || '',
      customDeviceId: s.customDeviceId || '',
      streamingUrlsText: streaming.join('\n')
    };
  }

  // The write body is built explicitly: the list DTO's read-only fields must
  // never be echoed back to the strict JSON endpoint.
  function writePayload(form, isEdit) {
    form = form || {};
    var maxConcurrent = parseInt(form.maxConcurrent, 10);
    var payload = {
      name: form.name || '',
      url: form.url || '',
      username: form.username || '',
      password: form.password || '',
      apiKey: form.apiKey || '',
      authType: form.authType || 'password',
      playbackMode: normalizePlaybackMode(form.playbackMode),
      spoofClient: form.spoofClient || 'passthrough',
      followRedirects: form.followRedirects !== false,
      // An empty string clears the bound proxy; null would mean "unchanged".
      proxyId: form.proxyId || '',
      priorityMetadata: form.priorityMetadata === true,
      directRedirect: form.directRedirect === true,
      directImages: form.directImages === true,
      pagedScan: form.pagedScan === true,
      customUserAgent: form.customUserAgent || '',
      customClient: form.customClient || '',
      customClientVersion: form.customClientVersion || '',
      customDeviceName: form.customDeviceName || '',
      customDeviceId: form.customDeviceId || '',
      maxConcurrent: Number.isFinite(maxConcurrent) ? Math.max(0, maxConcurrent) : 0,
      uaProfileId: form.uaProfileId || '',
      streamingUrls: (form.streamingUrlsText || '').split(/[\n,]/).map(function (x) { return x.trim(); }).filter(function (x) { return x !== ''; })
    };
    if (isEdit) {
      if (form.clearPassword === true) payload.clearPassword = true;
      payload.expectedIdentityBinding = {
        spoofClient: (form.expectedIdentityBinding && form.expectedIdentityBinding.spoofClient) || 'passthrough',
        uaProfileId: (form.expectedIdentityBinding && form.expectedIdentityBinding.uaProfileId) || ''
      };
    }
    return payload;
  }

  function loginRetryText(row, clock) {
    if (!row || row.online || !row.loginRetryFailures) return '';
    var labels = {
      unauthorized: '账号或密码被拒绝',
      forbidden: '上游拒绝访问（账号、客户端或 IP 可能受限）',
      'rate-limited': '上游限流',
      unavailable: '上游暂时不可用'
    };
    var reason = Object.hasOwn(labels, row.loginRetryFailure) ? labels[row.loginRetryFailure] : '上游响应异常';
    var at = Date.parse(row.loginRetryNextAt);
    var next = at > Math.max(clock || 0, Date.now()) ? '，下次重试 ' + new Date(at).toLocaleString() : '';
    return reason + '，连续失败 ' + row.loginRetryFailures + ' 次' + next;
  }

  function nodeTabs(list) {
    var l = Array.isArray(list) ? list : [];
    return [
      { id: 'all', name: '全部', n: l.length },
      { id: 'on', name: '在线', n: l.filter(function (s) { return !!s.online; }).length },
      { id: 'off', name: '离线', n: l.filter(function (s) { return !s.online; }).length },
      { id: 'paused', name: '暂停聚合', n: l.filter(function (s) { return s.aggregationEnabled === false; }).length }
    ];
  }

  function visibleRows(rows, tab, search) {
    var q = String(search || '').trim().toLowerCase();
    return (Array.isArray(rows) ? rows : []).filter(function (row) {
      var s = row.server || {};
      if (q && !((s.name || '') + (s.url || '')).toLowerCase().includes(q)) return false;
      if (tab === 'on') return !!s.online;
      if (tab === 'off') return !s.online;
      if (tab === 'paused') return s.aggregationEnabled === false;
      return true;
    });
  }

  function visibleTiles(list, search, state) {
    var q = String(search || '').trim().toLowerCase();
    return (Array.isArray(list) ? list : []).filter(function (s) {
      if (q && !((s.name || '') + (s.url || '')).toLowerCase().includes(q)) return false;
      if (state === 'all') return true;
      return (state === 'on') === !!s.online;
    });
  }

  function onlinePercent(stats) {
    if (!stats || !stats.upstreamCount) return 0;
    return Math.round(stats.upstreamOnline / stats.upstreamCount * 100);
  }

  // The select shows the new mode at once; switching to direct asks for
  // confirmation first and cancel puts the previous mode back.
  function requestPlaybackMode(vm, mode) {
    var next = normalizePlaybackMode(mode);
    vm.serverForm.playbackMode = next;
    if (next === 'direct' && vm.serverModePrev !== 'direct') {
      vm.serverDirectConfirm = { from: normalizePlaybackMode(vm.serverModePrev) };
    } else {
      vm.serverModePrev = next;
    }
  }

  function confirmDirectPlayback(vm) {
    vm.serverModePrev = 'direct';
    vm.serverDirectConfirm = null;
  }

  function cancelDirectPlayback(vm) {
    var from = vm.serverDirectConfirm ? vm.serverDirectConfirm.from : 'proxy';
    vm.serverForm.playbackMode = from;
    vm.serverModePrev = from;
    vm.serverDirectConfirm = null;
  }

  function openAddServer(vm, ctx) {
    vm.editID = null;
    vm.editIndex = null;
    vm.serverForm = emptyServerForm();
    vm.serverModePrev = 'proxy';
    vm.serverDirectConfirm = null;
    vm.showModal = true;
    ctx.refreshServerUAOptions();
  }

  function editServer(vm, s, ctx) {
    vm.editID = s.id || s.index;
    vm.editIndex = s.index;
    vm.serverForm = serverFormFromRow(s);
    vm.serverModePrev = normalizePlaybackMode(vm.serverForm.playbackMode);
    vm.serverDirectConfirm = null;
    vm.showModal = true;
    ctx.refreshServerUAOptions();
  }

  async function saveServer(vm, ctx) {
    if (vm._savingServer) return;
    var form = vm.serverForm || {};
    var target = vm.editID !== null && vm.editID !== undefined ? vm.editID : vm.editIndex;
    var isEdit = target !== null && target !== undefined;
    var payload = writePayload(form, isEdit);
    // Local validation runs before the in-flight flag is taken so an early
    // return cannot leave the guard stuck.
    if (payload.spoofClient === 'resident') {
      var resident = (vm.uaResident || []).find(function (r) { return r.id === payload.uaProfileId; });
      if (!resident) { ctx.alert('请选择一个常驻 UA'); return; }
      payload.uaExpectedProfileRevision = resident.revision;
    }
    vm._savingServer = true;
    var epoch = ctx.epoch();
    try {
      var res = await ctx.api('/admin/api/upstream' + (isEdit ? '/' + target : ''), {
        method: isEdit ? 'PUT' : 'POST', body: JSON.stringify(payload)
      });
      if (ctx.stale(epoch)) return;
      if (res && res.warning) ctx.alert('提示：' + res.warning);
      vm.showModal = false;
      vm.serverDirectConfirm = null;
      await ctx.refreshServers();
      await ctx.refreshDashboard();
    } catch (e) {
      if (ctx.stale(epoch)) return;
      if (e && e.status === 409) ctx.alert('保存冲突：' + (e.message || '数据已变化，请刷新后重试'));
      else ctx.alert('保存失败：' + (e && e.message ? e.message : '未知错误'));
    } finally {
      vm._savingServer = false;
    }
  }

  async function deleteServer(vm, id, ctx) {
    if (!ctx.confirm('删除服务器？')) return;
    try {
      await ctx.api('/admin/api/upstream/' + id, { method: 'DELETE' });
      await ctx.refreshServers();
    } catch (e) {
      ctx.alert('删除失败：' + (e && e.message ? e.message : '未知错误'));
    }
  }

  async function reconnectServer(vm, id, ctx) {
    try {
      await ctx.api('/admin/api/upstream/' + id + '/reconnect', { method: 'POST' });
      await ctx.refreshServers();
    } catch (e) {
      ctx.alert('重连失败：' + (e && e.message ? e.message : '未知错误'));
    }
  }

  async function setServerAggregation(vm, s, ctx) {
    var id = s && s.id;
    if (!id || vm.aggregationPending[id]) return;
    var enabled = s.aggregationEnabled === false;
    var epoch = ctx.epoch();
    vm.aggregationPending[id] = true;
    try {
      var result = await ctx.api(
        '/admin/api/upstream/' + encodeURIComponent(id) + '/aggregation',
        { method: 'PATCH', body: JSON.stringify({ aggregationEnabled: enabled }) }
      );
      if (ctx.stale(epoch)) return;
      ctx.abortRefresh();
      vm.upstreamList = vm.upstreamList.map(function (row) {
        return row.id === id ? Object.assign({}, row, { aggregationEnabled: result.aggregationEnabled }) : row;
      });
      vm.stats.upstream = (vm.stats.upstream || []).map(function (row) {
        return row.id === id ? Object.assign({}, row, { aggregationEnabled: result.aggregationEnabled }) : row;
      });
      if (vm.currentPage === 'servers') await ctx.refreshServers(ctx.refreshSignal());
      if (vm.currentPage === 'dashboard') await ctx.refreshDashboard(ctx.refreshSignal());
    } catch (e) {
      if (ctx.stale(epoch)) return;
      ctx.alert('聚合设置失败：' + (e && e.message ? e.message : '未知错误'));
    } finally {
      if (!ctx.stale(epoch)) delete vm.aggregationPending[id];
    }
  }

  root.EIOAdminUpstream = {
    DIRECT_CONFIRM_TEXT: DIRECT_CONFIRM_TEXT,
    normalizePlaybackMode: normalizePlaybackMode,
    playbackModeLabel: playbackModeLabel,
    playbackModeHint: playbackModeHint,
    nodeKey: nodeKey,
    emptyServerForm: emptyServerForm,
    serverFormFromRow: serverFormFromRow,
    writePayload: writePayload,
    loginRetryText: loginRetryText,
    nodeTabs: nodeTabs,
    visibleRows: visibleRows,
    visibleTiles: visibleTiles,
    onlinePercent: onlinePercent,
    requestPlaybackMode: requestPlaybackMode,
    confirmDirectPlayback: confirmDirectPlayback,
    cancelDirectPlayback: cancelDirectPlayback,
    openAddServer: openAddServer,
    editServer: editServer,
    saveServer: saveServer,
    deleteServer: deleteServer,
    reconnectServer: reconnectServer,
    setServerAggregation: setServerAggregation
  };
})(typeof window !== 'undefined' ? window : globalThis);
