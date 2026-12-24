const { createApp } = Vue;
// K4：观看/保活提醒的逻辑集中在 admin-activity.js（模板中先于本文件加载），
// 本文件只保留薄接线，避免继续把管理面板逻辑堆进 admin.js。
const activityModule = typeof EIOAdminActivity === 'undefined' ? null : EIOAdminActivity;
// T3：主题管理的状态机/CAS/预览集中在 admin-theme.js（模板中也先于本文件加载）。
const themeModule = typeof EIOAdminTheme === 'undefined' ? null : EIOAdminTheme;
// 当前播放（只读）：快照、自动刷新与格式化都在 admin-playback.js。
const playbackModule = typeof EIOAdminPlayback === 'undefined' ? null : EIOAdminPlayback;
// 实时性能：轮询、差值计算与曲线都在 admin-metrics.js。
const metricsModule = typeof EIOAdminMetrics === 'undefined' ? null : EIOAdminMetrics;
// 备份与恢复：任务轮询、分片上传与恢复流程都在 admin-backup.js。
const backupModule = typeof EIOAdminBackup === 'undefined' ? null : EIOAdminBackup;
// 会话级状态的初值工厂：data() 与 clearSession() 共用同一份字面量，退出后才能
// 精确回到“首次登录”的状态（尤其是 settings 里的口令字段），不会因为两处各写
// 一份字面量而漂移。
function emptyStats() {
  return { upstreamCount: 0, upstreamOnline: 0, idMappings: { mappingCount: 0, persistent: true }, upstream: [] };
}
function emptySettings() {
  return {
    serverName: '', resourceProfile: 'standard', logLevel: 'info', playbackMode: 'proxy', proxyImages: false, dualCache: false,
    adminUsername: '', adminPassword: '', currentPassword: '',
    timeouts: { api: 30000, global: 15000, login: 10000, healthCheck: 10000, healthInterval: 60000, retryJitterPercent: 30, searchGracePeriod: 3000, metadataGracePeriod: 3000, latestGracePeriod: 0 }
  };
}
function normalizeProxyImagesMode(value) {
  return value === 'direct' || value === 'proxy' ? value : 'inherit';
}
// Keep the DOM order stable during a drag. Each tbody contains one server and its optional details.
// Pointer and keyboard movement only preview positions. A drop writes one pair of original indices.
function nodeMovePreview(grip, from, scroller, announce) {
  const table = grip.closest('table');
  const groups = Array.from(table.tBodies);
  const bounds = groups.map(group => group.getBoundingClientRect());
  const source = groups[from];
  const origin = bounds[from];
  const initialScroll = scroller.scrollTop;
  let target = from;
  let frame = 0;

  function preview(to, delta) {
    source.style.transform = 'translateY(' + delta + 'px)';
    if (to === target) return;
    target = to;
    groups.forEach((group, index) => {
      if (index === from) return;
      const shift = index > from && index <= to ? -1 : index < from && index >= to ? 1 : 0;
      group.style.transform = shift ? 'translateY(' + (shift * origin.height) + 'px)' : '';
    });
    announce(to);
  }

  table.classList.add('moving-node');
  source.classList.add('moving-source');
  announce(from);
  return {
    get target() { return target; },
    point(startY, y) {
      cancelAnimationFrame(frame);
      const update = () => {
        const delta = y - startY + scroller.scrollTop - initialScroll;
        const cursor = startY + delta;
        let to = 0;
        while (to + 1 < bounds.length && cursor >= bounds[to + 1].top) to++;
        preview(to, Math.max(bounds[0].top - origin.top,
          Math.min(delta, bounds[bounds.length - 1].bottom - origin.bottom)));
        // Scroll only while the pointer is near a visible edge, including below the mobile toolbar.
        const top = Math.max(table.tHead.getBoundingClientRect().bottom,
          document.querySelector('.mobile-bar')?.getBoundingClientRect().bottom || 0);
        const bottom = scroller.getBoundingClientRect().bottom;
        const step = y < top + 35 ? -10 : y > bottom - 35 ? 10 : 0;
        if (!step || (step < 0 ? to === 0 : to === groups.length - 1)) return;
        const before = scroller.scrollTop;
        scroller.scrollTop += step;
        if (scroller.scrollTop !== before) frame = requestAnimationFrame(update);
      };
      update();
    },
    step(direction) {
      const to = Math.max(0, Math.min(target + direction, groups.length - 1));
      const delta = to > from ? bounds[to].bottom - origin.bottom : bounds[to].top - origin.top;
      preview(to, delta);
      grip.scrollIntoView({ block: 'nearest' });
    },
    clear() {
      cancelAnimationFrame(frame);
      groups.forEach(group => { group.style.transform = ''; });
      source.classList.remove('moving-source');
      table.classList.remove('moving-node');
    },
  };
}

createApp({
  components: {
    PlaybackHelp: { template: '#playback-help', props: { mode: String, proxyImages: Boolean } },
  },
  data() {
    return {
      isLoggedIn: false, loginForm: { user: '', pass: '' }, loginError: '',
      showSidebar: false,
      clientInfo: null,
      currentPage: 'dashboard', pages: [
        {id:'dashboard', name:'系统概览', icon:'layout-dashboard', section:'监控'},
        {id:'playback', name:'当前播放', icon:'activity', summary:'查看各节点的并发用量和播放会话。'},
        {id:'logs', name:'运行日志', icon:'terminal', summary:'按级别和关键词筛选最近 500 条记录。'},
        {id:'servers', name:'上游节点', icon:'server', section:'管理', summary:'拖动左侧手柄排序，点击铃铛设置保活提醒。'},
        {id:'users', name:'用户管理', icon:'users', summary:'管理账号、内容分级和服务器访问权限。'},
        {id:'ua', name:'UA 管理', icon:'fingerprint', summary:'查看采集到的客户端身份，并分配给上游节点。'},
        {id:'proxies', name:'网络代理', icon:'shield', summary:'配置 EIO 连接上游时可用的网络代理。'},
        {id:'settings', name:'全局设置', icon:'settings', section:'系统', summary:'配置系统、管理员账户和各节点的默认行为。'},
        {id:'themes', name:'主题管理', icon:'palette', summary:'管理 Web 媒体库的主题和默认外观。'},
        {id:'backup', name:'备份与恢复', icon:'database-backup', summary:'管理数据备份、定时计划与一键恢复。'}
      ],
      statusTime: '', statusError: false, statusLoading: false,
      mappingRebuildPending: false, mappingRebuildError: '', mappingRebuildSuccess: '',
      nodeSearch: '', nodeState: 'all', userSearch: '', userState: 'all',
      stats: emptyStats(), retryClock: Date.now(),
      upstreamList: [], proxyList: [],
      settings: emptySettings(),
      settingsLoadState: 'loading', settingsLoadedOnce: false, settingsError: '', settingsRequestID: 0,
      // 会话 epoch：clearSession 递增它，在发起时捕获的异步处理器据此把迟到的
      // 成功/失败响应一起丢弃（成功的旧 200 回写是 401 令牌校验挡不住的）。
      sessionEpoch: 0,
      listErrors: { upstream: '', proxies: '', users: '', logs: '' }, listLoaded: {},
      adminUsernameOriginal: '',   // 服务端当前的管理员用户名，用于判断这次保存是否真的改了用户名
      logs: [], isLoadingLogs: false, saveSuccess: false,
      logLevelFilter: 'ALL', logSearch: '',
      showModal: false, editID: null, editIndex: null, serverForm: {},
      showProxyModal: false, proxyForm: { name: '', url: '' },
      proxyTestState: { loading: false, result: null },
      userList: [], showUserModal: false, editUserId: null, userForm: { username: '', password: '', enabled: true, allowedServers: [], maxParentalRating: 0, blockUnratedItems: false },
      userLibraryGroups: [], adminHomeOpen: false, adminLibraryGroups: [], libraryGroupsLoading: false, adminHomeError: '',
      uaTab: 'resident', uaRecent: [], uaResident: [], uaServers: [],
      uaLoading: false, uaLoadedOnce: false, uaRequestID: 0, uaError: '', uaDetail: null,
      uaSaveDialog: null, uaReplaceDialog: null, uaAssignmentDialog: null, uaPending: {},
      aggregationPending: {},
      // 观看/保活：筛选与排序只影响派生视图，不改 upstreamList 顺序。
      activityFilter: 'all', activitySort: 'default',
      serverState: 'all', serverSearch: '', expandedServer: null, reorderPending: false, moveNotice: '',
      activityDialog: activityModule ? activityModule.newDialogState() : null,
      // 主题管理只保存可序列化视图；AbortController/File 在 admin-theme.js 内部。
      themeAdmin: themeModule ? themeModule.newState() : null,
      playbackPanel: playbackModule ? playbackModule.newState() : null,
      metricsPanel: metricsModule ? metricsModule.newState() : null,
      backupPanel: backupModule ? backupModule.newState() : null,
    };
  },
  computed: {
    activePage() { return this.pages.find(p => p.id === this.currentPage); },
    pageTitle() { return this.activePage?.name || '管理面板'; },
    dashboardNodes() {
      const term = this.nodeSearch.trim().toLowerCase();
      return this.stats.upstream.filter(s =>
        (this.nodeState === 'all' || s.online === (this.nodeState === 'online')) &&
        (!term || [s.name, s.url].some(v => v?.toLowerCase().includes(term))));
    },
    visibleUsers() {
      const term = this.userSearch.trim().toLowerCase();
      return this.userList.filter(u =>
        (this.userState === 'all' || u.enabled === (this.userState === 'enabled')) &&
        (!term || u.username.toLowerCase().includes(term)));
    },
    searchedLogs() {
      const query = this.logSearch.trim().toLowerCase();
      return query ? this.logs.filter(entry => entry.message.toLowerCase().includes(query)) : this.logs;
    },
    logCounts() {
      const counts = { ALL: this.searchedLogs.length, ERROR: 0, WARN: 0, INFO: 0, DEBUG: 0 };
      for (const entry of this.searchedLogs) {
        const level = entry.level.toUpperCase();
        if (level !== 'ALL' && Object.prototype.hasOwnProperty.call(counts, level)) counts[level]++;
      }
      return counts;
    },
    serverPlaybackMode() {
      return this.serverForm.playbackMode || (this.settingsLoadState === 'loaded' ? this.settings.playbackMode : '');
    },
    serverProxyImages() {
      if (this.serverForm.proxyImagesMode === 'proxy') return true;
      if (this.serverForm.proxyImagesMode === 'direct') return false;
      return this.settingsLoadState === 'loaded' ? this.settings.proxyImages : null;
    },
    onlinePercent() {
      return this.stats.upstreamCount ? Math.round(100 * this.stats.upstreamOnline / this.stats.upstreamCount) : 0;
    },
    dashStats() { return [
      {label:'默认播放', val:({proxy:'中转', direct:'直连', redirect:'302 重定向'})[this.stats.playbackMode] || '—', icon:'play-circle', bg:'bg-blue-50 text-blue-600'},
      {label:'ID 映射数', val:(this.stats.idMappings?.mappingCount ?? 0).toLocaleString(), icon:'link', bg:'bg-violet-50 text-violet-600'},
      {label:'存储引擎', val:this.stats.idMappings?.persistent ? 'SQLite' : 'Memory', icon:'database', bg:'bg-teal-50 text-teal-600'}
    ];},
    metricsView() { return metricsModule ? metricsModule.view(this.metricsPanel) : null; },
    backupView() { return backupModule ? backupModule.view(this.backupPanel) : null; },
    backupDrawerOpen() { return !!(this.backupPanel && this.backupPanel.drawer && this.backupPanel.form && this.backupView); },
    filteredLogs() {
      return this.logLevelFilter === 'ALL' ? this.searchedLogs :
        this.searchedLogs.filter(entry => entry.level.toUpperCase() === this.logLevelFilter);
    },
    serverTabs() {
      const list = this.upstreamList;
      const online = list.filter(s => s.online).length;
      return [
        {id:'all', label:'全部', count:list.length},
        {id:'online', label:'在线', count:online},
        {id:'offline', label:'离线', count:list.length - online},
        {id:'paused', label:'暂停聚合', count:list.filter(s => s.aggregationEnabled === false).length},
      ];
    },
    activityRows() {
      const rows = activityModule
        ? activityModule.deriveList(this.upstreamList, { filter:this.activityFilter, sort:this.activitySort })
        : this.upstreamList.map((server, index) => ({ server, index, state:'unknown' }));
      const term = this.serverSearch.trim().toLowerCase();
      return rows.filter(({server}) => {
        if (this.serverState === 'paused' && server.aggregationEnabled !== false) return false;
        if (this.serverState === 'online' && !server.online) return false;
        if (this.serverState === 'offline' && server.online) return false;
        return !term || [server.name, server.url].some(v => v?.toLowerCase().includes(term));
      }).map(row => ({
        ...row, key:row.server.id || row.index, badge:this.activityBadge(row.server),
        mode:row.server.playbackMode || (this.settingsLoadState === 'loaded' ? this.settings.playbackMode : ''),
      }));
    },
    activityReorderEnabled() {
      return this.serverState === 'all' && !this.serverSearch.trim() &&
        (!activityModule || activityModule.reorderAllowed({ filter:this.activityFilter, sort:this.activitySort }));
    },
    canMoveServer() {
      return this.upstreamList.length > 1 && this.activityReorderEnabled && !this.reorderPending && !this.listErrors.upstream;
    },
    activityFilterOptions() { return activityModule ? activityModule.filterOptions() : []; },
    activitySortOptions() { return activityModule ? activityModule.sortOptions() : []; },
    activityDetail() {
      return activityModule && this.activityDialog && this.activityDialog.dto
        ? activityModule.detailRows(this.activityDialog.dto) : [];
    },
    activityDialogBadge() {
      const dto = this.activityDialog && this.activityDialog.dto;
      return activityModule && dto ? activityModule.badgeForDTO(dto) : null;
    },
    activityDialogRemaining() {
      const dto = this.activityDialog && this.activityDialog.dto;
      return activityModule && dto ? activityModule.remainingText(dto) : '';
    },
    activityCanSave() { return activityModule ? activityModule.canSave(this.activityDialog) : false; },
    themePreviewSrc() { return themeModule && this.themeAdmin ? themeModule.previewSrc(this.themeAdmin) : ''; },
    themeDialogReady() { return themeModule && this.themeAdmin ? themeModule.dialogReady(this.themeAdmin) : false; },
    themeCanInstall() { return themeModule && this.themeAdmin ? themeModule.canInstall(this.themeAdmin) : false; }
  },
  watch: {
    stats: 'scheduleRetryClock',
    upstreamList() { this.endMove(); this.scheduleRetryClock(); },
    canMoveServer(allowed) { if (!allowed) this.endMove(); },
    currentPage(v) {
      this.endMove();
      this.statusLoading = false;
      this.expandedServer = null;
      this.$nextTick(() => this.$refs.mainPanel?.scrollTo(0, 0));
      if (v === 'settings' || v === 'servers') this.settingsLoadState = 'loading';
      if (v === 'ua') { this.uaLoading = true; if (!this.uaLoadedOnce) this.uaError = ''; }
      this.stopUAReconnectPoll();
      if (v !== 'servers') this.closeActivity();
      if (v !== 'themes') this.themeLeave();
      if (v !== 'playback') this.playbackLeave();
      if (v !== 'dashboard') this.metricsLeave();
      if (v !== 'backup') this.backupDo('leave');
      if (this._refreshTimer) clearTimeout(this._refreshTimer);
      this.abortRefresh();
      this._refreshTimer = setTimeout(() => { this.refresh(); this.$nextTick(() => lucide.createIcons()); }, 50);
    }
  },
  // New rows, tabs and dialogs also mount icons without a network refresh.
  updated() {
    if (this.$el.parentElement?.querySelector('i[data-lucide]')) lucide.createIcons();
  },
  mounted() { const t = localStorage.getItem('eio_admin_token'); if(t) this.checkAuth(t); this.$nextTick(() => lucide.createIcons()); },
  beforeUnmount() { clearTimeout(this._retryTimer); },
  methods: {
    scheduleRetryClock() {
      clearTimeout(this._retryTimer);
      this.retryClock = Date.now();
      let next = Infinity;
      for (const row of [...(this.stats.upstream || []), ...this.upstreamList]) {
        const at = Date.parse(row.loginRetryNextAt);
        if (!row.online && at > this.retryClock) next = Math.min(next, at);
      }
      if (Number.isFinite(next)) this._retryTimer = setTimeout(() => this.scheduleRetryClock(), Math.min(next - this.retryClock, 2147483647));
    },
    loginRetryText(row) {
      if (row.online || !row.loginRetryFailures) return '';
      const labels = {
        unauthorized: '账号或密码被拒绝',
        forbidden: '上游拒绝访问（账号、客户端或 IP 可能受限）',
        'rate-limited': '上游限流',
        unavailable: '上游暂时不可用'
      };
      const reason = Object.hasOwn(labels, row.loginRetryFailure) ? labels[row.loginRetryFailure] : '上游响应异常';
      const at = Date.parse(row.loginRetryNextAt);
      const next = at > Math.max(this.retryClock, Date.now()) ? '，下次重试 ' + new Date(at).toLocaleString() : '';
      return reason + '，连续失败 ' + row.loginRetryFailures + ' 次' + next;
    },
    navigateTo(id) { this.currentPage = id; this.showSidebar = false; },
    ratingLabel(value) {
      if (!value) return '不限制';
      const labels = { 1:'G / TV-Y', 3:'TV-Y7', 4:'TV-Y7-FV', 5:'PG', 7:'PG-13', 8:'TV-14', 9:'R / TV-MA', 10:'NC-17', 15:'全部' };
      return labels[value] ? value + ' · ' + labels[value] : String(value);
    },
    scrollToLatest() {
      const box = this.$refs.logBox;
      if (box) box.scrollTop = box.scrollHeight;
    },
    async api(path, opts = {}) {
      const t = localStorage.getItem('eio_admin_token');
      // skipAuthLogout：登出接口自身返回 401（令牌已失效/已被吊销）时不能再走一遍
      // 登出流程，否则 logout() → api() → logout() 会无限递归。
      // raw：只要原始 Response（日志下载是纯文本/附件，不能按 JSON 解析），
      // 但仍先经过下面的 401/错误统一处理。
      const { skipAuthLogout, raw, ...init } = opts;
      // 合并调用方 headers（主题上传的 application/zip 与 If-Match 需要它们）：
      // 默认仍是 JSON，但 Content-Type 可由调用方指定；X-Emby-Token 始终使用
      // localStorage 中的管理令牌，绝不能被 opts 覆盖或遗漏。
      const source = opts.headers || {};
      const h = {};
      for (const key of Object.keys(source)) {
        if (key.toLowerCase() === 'x-emby-token') continue;
        h[key] = source[key];
      }
      if (!Object.keys(h).some(key => key.toLowerCase() === 'content-type')) h['Content-Type'] = 'application/json';
      if(t) h['X-Emby-Token'] = t;
      const r = await fetch(path, { ...init, headers: h });
      if (!r.ok) {
        let data = {};
        try { data = await r.json(); } catch(e) {}
        // 401 只有在“发出请求的令牌仍是当前令牌、且请求没有被取消”时才登出：
        // 旧令牌的延迟 401 不能把刚登录的新会话踢下线（主题模块的 generation
        // 守卫管不到这一层）。无论是否登出，401 错误照旧抛给调用者，不吞掉。
        // 走 forceLogout 而不是 logout：令牌已被服务端拒绝，再调登出接口必然又
        // 401，本地清理加提示就够了。
        if (r.status === 401 && !skipAuthLogout && t && localStorage.getItem('eio_admin_token') === t
            && !(opts.signal && opts.signal.aborted)) this.forceLogout('登录已过期，请重新登录');
        const message = data && (data.error || data.message);
        const err = new Error(message || ('HTTP ' + r.status));
        err.status = r.status; err.data = data;
        throw err;
      }
      if (raw) return r;
      if (r.status === 204) return { success: true };
      let body;
      try { body = await r.text(); } catch(e) {
        const err = new Error('HTTP ' + r.status + ': response body could not be read'); err.status = r.status; throw err;
      }
      if (!body.trim()) { const err = new Error('HTTP ' + r.status + ': empty response'); err.status = r.status; throw err; }
      try { return JSON.parse(body); } catch(e) {
        const err = new Error('HTTP ' + r.status + ': invalid JSON response'); err.status = r.status; throw err;
      }
    },
    // 启动自检的迟到响应不能把已经退出的界面重新打开：clearSession（登出、401
    // 过期、改密强退）都会递增 sessionEpoch，发起时记下代次、返回后比对，变了就
    // 整份丢弃——否则先登出、后收到启动时那个 200，isLoggedIn 会被置回 true。
    async checkAuth(token = localStorage.getItem('eio_admin_token')) {
      const epoch = this.sessionEpoch;
      try {
        const s = await this.api('/admin/api/status');
        if (this.staleSession(epoch) || localStorage.getItem('eio_admin_token') !== token) return;
        if (!s || s.error) { this.logout(); return; }
        this.finishLogin(s);
      } catch(e) { /* api() already logs out on 401; a transient failure (server restart, network blip) keeps the stored token so a refresh can retry */ }
    },
    async doLogin() { try {
      const epoch = this.sessionEpoch;
      const r = await fetch('/Users/AuthenticateByName', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({Username:this.loginForm.user, Pw:this.loginForm.pass}) });
      if(!r.ok) throw new Error(); const data = await r.json();
      if (this.staleSession(epoch)) return;
      localStorage.setItem('eio_admin_token', data.AccessToken);
      let status;
      try { status = await this.api('/admin/api/status', { skipAuthLogout: true }); }
      catch(e) {
        if (!this.staleSession(epoch) && localStorage.getItem('eio_admin_token') === data.AccessToken) {
          localStorage.removeItem('eio_admin_token'); this.loginError = '需要管理员权限';
        }
        return;
      }
      if (!this.staleSession(epoch) && localStorage.getItem('eio_admin_token') === data.AccessToken) this.finishLogin(status);
    } catch(e) { this.loginError = '用户名或密码错误'; } },
    finishLogin(status) {
      this.isLoggedIn = true;
      this.refresh(status);
      if (this.currentPage !== 'dashboard') this.refreshClientInfo(this.refreshSignal());
    },
    // 只做本地清理：退出登录、401 过期、改密后强制重登都汇到这里，保证下一次
    // 会话拿不到上一个管理员的任何状态（列表、统计、客户端 UA/设备名、错误横幅、
    // 表单里的口令）。在途请求也要在这里统一失效：sessionEpoch 让早先发出的请求
    // 在响应到达时被丢弃（成功与失败都丢），abortRefresh 复用刷新链路已有的
    // AbortController 真正取消 fetch，settingsRequestID 让 settings 的迟到响应
    // 一并作废。
    clearSession() {
      this.endMove();
      this.sessionEpoch++;
      this.abortRefresh();
      // 切页的延迟刷新若在退出后才触发，会在登录页上重新开始轮询。
      clearTimeout(this._refreshTimer); this._refreshTimer = null;
      clearTimeout(this._retryTimer); this._retryTimer = null;
      this.settingsRequestID++;
      this.stopUAReconnectPoll(); this.closeActivity(); this.themeReset(); this.playbackReset(); this.metricsReset(); this.backupDo('reset');
      this.uaRequestID++; this.uaLoadedOnce = false; this.uaLoading = false; this.uaError = ''; this.uaRecent = []; this.uaResident = []; this.uaServers = [];
      this.uaDetail = null; this.uaSaveDialog = null; this.uaReplaceDialog = null; this.uaAssignmentDialog = null;
      this.uaPending = {}; this.aggregationPending = {};
      this.upstreamList = []; this.proxyList = []; this.userList = []; this.logs = []; this.isLoadingLogs = false;
      this.stats = emptyStats();
      this.statusTime = ''; this.statusError = this.statusLoading = this.showSidebar = false;
      this.mappingRebuildPending = false; this.mappingRebuildError = ''; this.mappingRebuildSuccess = '';
      this.nodeSearch = this.userSearch = ''; this.nodeState = this.userState = 'all';
      this.serverSearch = ''; this.serverState = 'all'; this.expandedServer = null; this.reorderPending = false;
      this.clientInfo = null;
      this.listErrors = { upstream: '', proxies: '', users: '', logs: '' }; this.listLoaded = {};
      this.userLibraryGroups = []; this.adminLibraryGroups = []; this.adminHomeError = '';
      this.adminHomeOpen = false; this.libraryGroupsLoading = false;
      // 表单态属于上一会话：留着口令或上次编辑的行，等于把它交给下一位管理员。
      // 与账户无关的纯本地 UI 偏好（当前页、日志筛选、观看筛选）刻意保留。
      this.settings = emptySettings();
      this.settingsLoadState = 'loading'; this.settingsLoadedOnce = false; this.settingsError = ''; this.adminUsernameOriginal = '';
      this.loginForm.pass = ''; // 登录框里只清口令；用户名是下次登录的便利预填
      this.userForm = { username: '', password: '', enabled: true, allowedServers: [], maxParentalRating: 0, blockUnratedItems: false };
      this.editUserId = null; this.showUserModal = false;
      this.proxyForm = { name: '', url: '' }; this.proxyTestState = { loading: false, result: null }; this.showProxyModal = false;
      this.serverForm = {}; this.showModal = false; this.editID = null; this.editIndex = null;
      this.isLoggedIn = false; this.saveSuccess = false; this.loginError = '';
      localStorage.removeItem('eio_admin_token');
    },
    // 会话已经不可用（401）或已被服务端吊销（改密）：不碰登出接口，只清本地
    // 并回到登录页，用面板现有的 alert 告知原因。
    forceLogout(message) { this.clearSession(); if (message) alert(message); },
    // 主动退出登录：令牌永不过期，只能靠这个接口吊销。必须先发出吊销请求
    // （此时 localStorage 里还有令牌，请求头才带得上它）再清本地会话：
    // 界面不等网络，吊销慢或挂起也不会把人卡在“已登录”界面上，而吊销失败
    // （离线、令牌已失效）也不影响退出结果。_logoutInFlight 挡重复点击，
    // skipAuthLogout 挡登出请求自身 401 引起的递归。
    async logout() {
      if (this._logoutInFlight) return;
      this._logoutInFlight = true;
      const revoke = localStorage.getItem('eio_admin_token') ? this.api('/admin/api/logout', { method: 'POST', skipAuthLogout: true }) : null;
      this.clearSession();
      this._logoutInFlight = false;
      try { if (revoke) await revoke; } catch (e) { /* 吊销失败只影响服务端令牌，本地会话已清理 */ }
    },
    async copyClientUA() {
      if (!this.clientInfo || !this.clientInfo.userAgent) return;
      try { await navigator.clipboard.writeText(this.clientInfo.userAgent); alert('UA 已复制到剪贴板'); } catch(e) {}
    },
    // Page switches abort the previous page's in-flight refreshes: without
    // this, a late response overwrote whatever the new page had already
    // loaded (or emptied its lists through the error path).
    abortRefresh() { if (this._refreshAbort) { this._refreshAbort.abort(); this._refreshAbort = null; } },
    refreshSignal() { if (!this._refreshAbort) this._refreshAbort = new AbortController(); return this._refreshAbort.signal; },
    isAbort(e) { return e && e.name === 'AbortError'; },
    // 会话已切换（退出/401/改密）：在途请求的响应无论成功还是失败都不得再写状态。
    staleSession(epoch) { return epoch !== this.sessionEpoch; },
    refresh(verifiedStatus) {
      this.abortRefresh();
      const signal = this.refreshSignal();
      if(this.currentPage === 'dashboard') { this.refreshDashboard(signal, verifiedStatus); this.metricsRefresh(); }
      if(this.currentPage === 'servers') this.refreshServers(signal);
      if(this.currentPage === 'users') this.refreshUsers(signal);
      if(this.currentPage === 'proxies') this.refreshProxies(signal);
      // 上游表单需要已保存的全局值，不能用初始值或全局设置页未保存的草稿预览继承结果。
      if(this.currentPage === 'settings' || this.currentPage === 'servers') this.refreshSettings(signal);
      if(this.currentPage === 'themes') this.themeRefresh();
      if(this.currentPage === 'playback') this.playbackRefresh();
      if(this.currentPage === 'backup') this.backupRefresh();
      if(this.currentPage === 'logs') this.refreshLogs(signal);
      if(this.currentPage === 'ua') this.refreshUAs(signal);
    },
    async refreshDashboard(signal, verifiedStatus) {
      this.statusLoading = true;
      const epoch = this.sessionEpoch;
      try {
        const stats = verifiedStatus ?? await this.api('/admin/api/status', { signal });
        // 退出后迟到的旧 200 是 401 校验挡不住的：epoch 变了就丢弃，不写 stats。
        if (this.staleSession(epoch) || signal?.aborted) return;
        this.stats = stats;
        this.statusError = false;
        this.statusTime = new Date().toLocaleTimeString('zh-CN', {hour12:false});
      } catch(e) {
        if (this.staleSession(epoch) || signal?.aborted || this.isAbort(e)) return;
        this.statusError = true;
      } finally {
        if (!this.staleSession(epoch) && !signal?.aborted) this.statusLoading = false;
      }
      this.refreshClientInfo(signal);
      this.$nextTick(()=>lucide.createIcons());
    },
    async rebuildIDMappings() {
      if (this.mappingRebuildPending || !confirm('重建 ID 映射数据库？此操作会创建备份并重发客户端 ID；收藏、观看进度、偏好与本地列表会按物理条目保留，客户端旧缓存 ID 需刷新。是否继续？')) return;
      const epoch = this.sessionEpoch;
      const token = localStorage.getItem('eio_admin_token');
      this.mappingRebuildPending = true;
      this.mappingRebuildError = '';
      this.mappingRebuildSuccess = '';
      try {
        const result = await this.api('/admin/api/id-mappings/rebuild', { method: 'POST' });
        if (this.staleSession(epoch) || localStorage.getItem('eio_admin_token') !== token) return;
        if (!result || result.success !== true || !result.idMappings) throw new Error('服务器返回了无效结果');
        this.stats = { ...this.stats, idMappings: result.idMappings };
        this.mappingRebuildSuccess = result.vacuumed === false
          ? `ID 映射已重建，压缩未完成但数据已保存。备份：${result.backupFile}`
          : `ID 映射已重建，本地状态保持不变。备份：${result.backupFile}`;
      } catch (e) {
        if (this.staleSession(epoch) || localStorage.getItem('eio_admin_token') !== token) return;
        this.mappingRebuildError = e.message || '重建 ID 映射失败';
      } finally {
        if (!this.staleSession(epoch) && localStorage.getItem('eio_admin_token') === token) {
          this.mappingRebuildPending = false;
          this.$nextTick(() => lucide.createIcons());
        }
      }
    },
    async refreshClientInfo(signal) {
      const epoch = this.sessionEpoch;
      try {
        const info = await this.api('/admin/api/client-info', { signal });
        if (this.staleSession(epoch) || signal?.aborted) return;
        this.clientInfo = info;
      } catch(e) { if (this.staleSession(epoch) || this.isAbort(e)) return; }
      this.$nextTick(()=>lucide.createIcons());
    },
    async refreshList(path, field, errorKey, errorText, signal) {
      const epoch = this.sessionEpoch;
      try {
        const list = await this.api('/admin/api/' + path, { signal });
        if (this.staleSession(epoch) || signal?.aborted) return;
        this[field] = list; this.listErrors[errorKey] = ''; this.listLoaded[errorKey] = true;
      } catch(e) {
        if (this.staleSession(epoch) || signal?.aborted || this.isAbort(e)) return;
        this.listErrors[errorKey] = e.message || errorText;
      }
      this.$nextTick(() => lucide.createIcons());
    },
    // 首次成功加载前不能说“没有数据”：数据可能只是还没到，或加载失败。
    listEmptyText(key, emptyText) {
      if (this.listLoaded[key]) return emptyText;
      return this.listErrors[key] ? '暂无数据' : '正在加载…';
    },
    refreshUpstream(signal) {
      return this.refreshList('upstream', 'upstreamList', 'upstream', '加载服务器列表失败', signal);
    },
    refreshServers(signal) {
      return Promise.all([this.refreshUpstream(signal), this.refreshProxies(signal), this.refreshServerUAOptions(signal)]);
    },
    refreshProxies(signal) {
      return this.refreshList('proxies', 'proxyList', 'proxies', '加载代理列表失败', signal);
    },
    async refreshSettings(signal) {
      const requestID = ++this.settingsRequestID;
      const epoch = this.sessionEpoch;
      this.settingsLoadState = 'loading';
      this.settingsError = '';
      this.saveSuccess = false;
      try {
        const s = await this.api('/admin/api/settings', { signal });
        if (requestID !== this.settingsRequestID || this.staleSession(epoch) || signal?.aborted) return;
        if (!s || typeof s !== 'object' || Array.isArray(s)) throw new Error('设置响应格式无效');
        this.settings = {
          ...this.settings, ...s, adminPassword: '', currentPassword: '', timeouts: s.timeouts || this.settings.timeouts,
          playbackMode: s.playbackMode || 'proxy', proxyImages: s.proxyImages === true, dualCache: s.dualCache === true,
          logLevel: s.logLevel || 'info',
        };
        this.adminUsernameOriginal = s.adminUsername || '';
        this.settingsLoadedOnce = true;
        this.settingsLoadState = 'loaded';
        if (this.currentPage === 'settings') this.$nextTick(() => lucide.createIcons());
      } catch(e) {
        if (requestID !== this.settingsRequestID || this.staleSession(epoch) || signal?.aborted || this.isAbort(e)) return;
        this.settingsLoadState = 'error';
        this.settingsError = e.message || '加载设置失败';
      }
    },
    // 全局设置保存只提交写入字段：GET /admin/api/settings 还返回 port 等只读
    // 运行状态，整份回传会被严格 JSON 写入接口当作未知字段拒绝（COMPLETION-REVIEW
    // §3）。口令字段仅在确实要修改时提交。
    settingsPayload() {
      const payload = {
        serverName: this.settings.serverName,
        resourceProfile: this.settings.resourceProfile,
        logLevel: this.settings.logLevel,
        playbackMode: this.settings.playbackMode,
        proxyImages: this.settings.proxyImages === true,
        dualCache: this.settings.dualCache === true,
        adminUsername: this.settings.adminUsername,
        timeouts: { ...this.settings.timeouts },
      };
      if (this.settings.adminPassword) payload.adminPassword = this.settings.adminPassword;
      if (this.settings.currentPassword) payload.currentPassword = this.settings.currentPassword;
      // 清空超时输入框时 v-model.number 得到 ''（或 NaN）。原样发送会被服务端的
      // parseTimeoutInteger 判为“非整数”并整次 400，连同一批其它修改一起丢失；
      // 这里剔除这些字段，服务端对该键保持现有配置。
      for (const key of Object.keys(payload.timeouts)) {
        const value = payload.timeouts[key];
        if (value === '' || value === null || value === undefined || (typeof value === 'number' && !Number.isFinite(value))) delete payload.timeouts[key];
      }
      return payload;
    },
    async saveSettings() {
      if (!this.settingsLoadedOnce || this.settingsLoadState !== 'loaded') { alert('设置尚未成功加载，无法保存'); return; }
      const nextUsername = (this.settings.adminUsername || '').trim();
      const usernameChanged = !!nextUsername && nextUsername !== this.adminUsernameOriginal;
      const passwordChanged = !!this.settings.adminPassword;
      if ((usernameChanged || passwordChanged) && !this.settings.currentPassword) { alert('修改管理员用户名或密码时，必须输入当前密码'); return; }
      if (passwordChanged && (this.settings.adminPassword.length < 8 || this.settings.adminPassword.length > 128)) { alert('密码长度必须介于 8 和 128 之间'); return; }
      const epoch = this.sessionEpoch;
      try {
        const res = await this.api('/admin/api/settings', { method:'PUT', body:JSON.stringify(this.settingsPayload()) });
        // 保存途中退出/被踢：迟到的成功响应既不能写表单，也不能弹“保存成功”。
        if (this.staleSession(epoch)) return;
        this.adminUsernameOriginal = this.settings.adminUsername || this.adminUsernameOriginal;
        this.settings.adminPassword = ''; this.settings.currentPassword = '';
        // 改密会吊销包括本次会话在内的全部令牌，下一个请求必然 401：保存成功
        // 后立刻回登录页，而不是先显示“保存成功”再静默失效。
        if (passwordChanged) { this.forceLogout('密码已修改，请使用新密码重新登录'); return; }
        this.saveSuccess = true; this.$nextTick(() => lucide.createIcons());
        setTimeout(()=>this.saveSuccess=false,3000);
      } catch(e) {
        if (this.staleSession(epoch)) return; // 会话已结束（含 401 已提示过期），不再二次报错
        alert('保存失败：' + (e.message || '未知错误'));
      }
    },
    async refreshLogs(signal) {
      const epoch = this.sessionEpoch;
      this.isLoadingLogs = true;
      try {
        const logs = await this.api('/admin/api/logs?limit=500', { signal });
        if (this.staleSession(epoch)) return;
        this.logs = logs; this.listErrors.logs = '';
        this.$nextTick(() => { this.scrollToLatest(); lucide.createIcons(); });
      } catch(e) {
        if (this.staleSession(epoch) || this.isAbort(e)) return;
        this.listErrors.logs = e.message || '加载日志失败';
      } finally {
        // 旧会话的 finally 不再拥有 loading：新会话可能已经开始自己的加载。
        if (!this.staleSession(epoch)) this.isLoadingLogs = false;
      }
    },
    async downloadLogs() {
      // 走 api() 才能复用 401 登出与统一错误处理；raw 只取响应体，不按 JSON 解析。
      let res;
      try {
        res = await this.api('/admin/api/logs/download', { raw: true });
      } catch (e) {
        if (e && e.status === 401) return; // api() 已经登出并提示“登录已过期”，不重复报错
        alert('下载日志失败：' + (e.message || '未知错误'));
        return;
      }
      try {
        const blob = await res.blob();
        const url = URL.createObjectURL(blob);
        const a = document.createElement('a');
        a.href = url;
        a.download = 'emby-in-one.log';
        a.click();
        // 立即 revoke 会让部分浏览器取消尚未开始的下载，等它接手后再释放。
        setTimeout(() => URL.revokeObjectURL(url), 1000);
      } catch (e) { alert('下载日志失败：' + (e.message || '未知错误')); }
    },
    async clearLogs() { if(!confirm('确认清空所有日志？')) return; try { await this.api('/admin/api/logs', { method:'DELETE' }); this.logs = []; } catch(e) { alert('清空失败：' + (e.message || '未知错误')); } },
    resetServerView() {
      this.serverSearch = ''; this.serverState = 'all';
      this.activityFilter = 'all'; this.activitySort = 'default';
    },
    traceOf(message) {
      return message.match(/\btrace[=:]([a-f\d]{24})\b/i)?.[1] || '';
    },
    playbackModeLabel(mode) {
      return ({ proxy: '中转模式', direct: '直连模式', redirect: '302 重定向模式' })[mode] || '未知模式';
    },
    getProxyName(id) {
      if (!id) return '不使用';
      const p = this.proxyList.find(x => x.id === id);
      return p ? p.name : (this.listLoaded.proxies ? '代理已删除' : '未知');
    },
    openAddServer() { this.openServerForm(null); },
    editServer(s) { this.openServerForm(s); },
    // 列表行同时携带只读运行状态（loginRetryFailure、activity、常驻 UA 元数据
    // 等），保存时不能把整行展开回传。编辑表单只取写入字段，expectedIdentityBinding
    // 固定为“打开表单时看到的绑定”，用于服务端识别过期保存（COMPLETION-REVIEW §3）。
    openServerForm(server) {
      const s = server || {};
      this.editID = s.id || (s.index ?? null);
      this.editIndex = s.index ?? null;
      const streaming = (s.streamingUrls && s.streamingUrls.length ? s.streamingUrls : (s.streamingUrl ? [s.streamingUrl] : []));
      const spoofClient = s.spoofClient || 'passthrough';
      const uaProfileId = s.uaProfileId || '';
      this.serverForm = {
        name: s.name || '', url: s.url || '',
        username: s.username || '', password: '', apiKey: '',
        authType: s.authType || 'password',
        playbackMode: s.playbackMode || '',
        // 列表中的 proxyImages 仅表示当前结果，不能据此推断是否继承。
        proxyImagesMode: normalizeProxyImagesMode(s.proxyImagesMode),
        spoofClient,
        uaProfileId,
        expectedIdentityBinding: server ? { spoofClient, uaProfileId } : null,
        followRedirects: s.followRedirects !== false,
        proxyId: s.proxyId || null,
        priorityMetadata: !!s.priorityMetadata,
        pagedScan: !!s.pagedScan,
        maxConcurrent: s.maxConcurrent || 0,
        clearPassword: false,
        customUserAgent: s.customUserAgent || '',
        customClient: s.customClient || '',
        customClientVersion: s.customClientVersion || '',
        customDeviceName: s.customDeviceName || '',
        customDeviceId: s.customDeviceId || '',
        streamingUrlsText: streaming.join('\n'),
      };
      this.showModal = true;
      this.refreshServerUAOptions();
    },
    // 提交体按写入 DTO 显式构造，不能包含列表 DTO 的只读字段。
    serverWritePayload(form, isEdit) {
      const maxConcurrent = parseInt(form.maxConcurrent, 10);
      const payload = {
        name: form.name || '',
        url: form.url || '',
        username: form.username || '',
        password: form.password || '',
        apiKey: form.apiKey || '',
        authType: form.authType || 'password',
        // 显式提交两种继承值，编辑时才会清除之前的单机设置。
        playbackMode: form.playbackMode || '',
        proxyImagesMode: normalizeProxyImagesMode(form.proxyImagesMode),
        spoofClient: form.spoofClient || 'passthrough',
        followRedirects: form.followRedirects !== false,
        // 空串表示“不使用代理”，编辑时才能把已绑定的代理清掉（null 会被服务端
        // 视为“未提供”而保持原值）。
        proxyId: form.proxyId || '',
        priorityMetadata: form.priorityMetadata === true,
        pagedScan: form.pagedScan === true,
        customUserAgent: form.customUserAgent || '',
        customClient: form.customClient || '',
        customClientVersion: form.customClientVersion || '',
        customDeviceName: form.customDeviceName || '',
        customDeviceId: form.customDeviceId || '',
        maxConcurrent: Number.isFinite(maxConcurrent) ? Math.max(0, maxConcurrent) : 0,
        uaProfileId: form.uaProfileId || '',
        streamingUrls: (form.streamingUrlsText || '').split(/[\n,]/).map(x => x.trim()).filter(x => x !== ''),
      };
      if (isEdit) {
        // 只有操作者显式勾选“清除已保存的密码”时才带这个标记；普通保存不能把
        // 已存凭据清掉。
        if (form.clearPassword === true) payload.clearPassword = true;
        payload.expectedIdentityBinding = {
          spoofClient: (form.expectedIdentityBinding && form.expectedIdentityBinding.spoofClient) || 'passthrough',
          uaProfileId: (form.expectedIdentityBinding && form.expectedIdentityBinding.uaProfileId) || '',
        };
      }
      return payload;
    },
    async saveServer() {
      // Double-click protection: a second submit while the first is in flight
      // would create a duplicate entry (review A-5); the server-side duplicate
      // checks are the second line of defence.
      if (this._savingServer) return;
      const form = this.serverForm || {};
      const target = this.editID !== null && this.editID !== undefined ? this.editID : this.editIndex;
      const isEdit = target !== null && target !== undefined;
      const payload = this.serverWritePayload(form, isEdit);
      // 本地校验必须发生在设置 _savingServer 之前：这里的提前 return 不能让标志
      // 永久留在 true，否则用户选好常驻 UA 后无法重试保存（COMPLETION-REVIEW §3）。
      if (payload.spoofClient === 'resident') {
        const resident = (this.uaResident || []).find(r => r.id === payload.uaProfileId);
        if (!resident) { alert('请选择一个常驻 UA'); return; }
        payload.uaExpectedProfileRevision = resident.revision;
      }
      this._savingServer = true;
      try {
        const res = await this.api('/admin/api/upstream' + (isEdit ? '/' + target : ''), { method: isEdit ? 'PUT' : 'POST', body: JSON.stringify(payload) });
        if (res.warning) { alert('提示：' + res.warning); }
        this.showModal = false;
        await this.refreshServers();
        await this.refreshDashboard();
      } catch (e) {
        if (e.status === 409) { alert('保存冲突：' + (e.message || '数据已变化，请刷新后重试')); }
        else { alert('保存失败：' + (e.message || '未知错误')); }
      } finally {
        this._savingServer = false;
      }
    },
    async deleteServer(id) { if(!confirm('删除服务器？')) return; try { await this.api('/admin/api/upstream/'+id, { method:'DELETE' }); await this.refreshServers(); } catch(e) { alert('删除失败：' + (e.message || '未知错误')); } },
    async reconnectServer(id) { try { await this.api('/admin/api/upstream/'+id+'/reconnect', { method:'POST' }); await this.refreshServers(); } catch(e) { alert('重连失败：' + (e.message || '未知错误')); } },
    startMove(event, row) {
      if (!this.canMoveServer || this._move || !event.isPrimary || event.button !== 0) return;
      const grip = event.currentTarget;
      grip.focus({ preventScroll: true });
      grip.setPointerCapture(event.pointerId);
      this._move = { grip, row, pointer: event.pointerId, startY: event.clientY };
    },
    previewMove(move) {
      return nodeMovePreview(move.grip, move.row.index, this.$refs.mainPanel, to => {
        this.moveNotice = move.row.server.name + '，第 ' + (to + 1) + ' 位，共 ' + this.upstreamList.length + ' 位';
      });
    },
    trackMove(event) {
      const move = this._move;
      if (!move || event.pointerId !== move.pointer) return;
      if (!move.preview && Math.abs(event.clientY - move.startY) < 5) return;
      if (!move.preview) move.preview = this.previewMove(move);
      move.preview.point(move.startY, event.clientY);
    },
    keyMove(event, row) {
      if (event.key === 'Escape') { this.endMove(); return; }
      if (!this.canMoveServer || this._move?.pointer != null) return;
      if (event.key === ' ' || event.key === 'Enter') {
        event.preventDefault();
        if (event.repeat) return;
        if (this._move) { this.endMove(true); return; }
        const move = { grip: event.currentTarget, row };
        move.preview = this.previewMove(move);
        this._move = move;
      } else if (this._move && ['ArrowUp', 'ArrowDown'].includes(event.key)) {
        event.preventDefault();
        this._move.preview.step(event.key === 'ArrowUp' ? -1 : 1);
      }
    },
    async endMove(commit = false, event) {
      const move = this._move;
      if (!move || (event && event.pointerId !== move.pointer)) return;
      this._move = null;
      const { grip, pointer, preview, row } = move;
      if (pointer != null && grip.hasPointerCapture(pointer)) grip.releasePointerCapture(pointer);
      if (!preview) return;
      preview.clear();
      this.moveNotice = '';
      if (!commit || preview.target === row.index || this.upstreamList[row.index] !== row.server) return;
      await this.reorder(row.index, preview.target);
      await this.$nextTick();
      if (pointer == null && grip.isConnected && document.activeElement === document.body) grip.focus();
    },
    async reorder(from, to) {
      // The API moves by index. Never reuse the previous list's positions while it reloads.
      if (!this.canMoveServer || !this.upstreamList[from] || !this.upstreamList[to]) return;
      const epoch = this.sessionEpoch;
      this.reorderPending = true;
      try {
        await this.api('/admin/api/upstream/reorder', {
          method: 'POST', body: JSON.stringify({ fromIndex: from, toIndex: to }),
        });
      } catch (e) {
        if (!this.staleSession(epoch)) alert('排序失败：' + (e.message || '未知错误'));
      } finally {
        // A lost acknowledgement may still mean the move was applied.
        if (!this.staleSession(epoch)) await this.refreshUpstream();
        if (!this.staleSession(epoch)) this.reorderPending = false;
      }
    },
    // --- 主题管理（逻辑在 admin-theme.js） ---------------------------------
    // 这里只做方法与事件接线：每个方法一行委托，状态与 CAS 规则都在模块里，
    // 避免把上传/预览/冲突处理重新堆回 admin.js。
    themeRefresh() {
      if (!themeModule || !this.themeAdmin) return Promise.resolve();
      return themeModule.refreshThemes(this.themeAdmin, { api: (path, opts) => this.api(path, opts) });
    },
    // --- 实时性能（逻辑在 admin-metrics.js） --------------------------------
    metricsOptions() { return { api: (path, opts) => this.api(path, opts), confirm: message => confirm(message) }; },
    metricsRefresh() { return metricsModule ? metricsModule.refresh(this.metricsPanel, this.metricsOptions()) : Promise.resolve(); },
    metricsLeave() { if (metricsModule) metricsModule.leave(this.metricsPanel); },
    metricsReset() { if (metricsModule) metricsModule.reset(this.metricsPanel); },
    metricsHover(event) { if (metricsModule) metricsModule.hover(this.metricsPanel, event); },
    metricsUnhover() { if (metricsModule) metricsModule.unhover(this.metricsPanel); },
    metricsChoose(answer) { return metricsModule ? metricsModule.choose(this.metricsPanel, answer, this.metricsOptions()) : Promise.resolve(); },
    backupDo(action, ...args) { return backupModule ? backupModule[action](this.backupPanel, ...args) : Promise.resolve(); },
    backupRefresh() { return this.backupDo('refresh', { api: (path, opts) => this.api(path, opts), confirm: message => confirm(message), signedOut: message => this.forceLogout(message) }); },
    backupFile(event) { const file = event.target.files[0]; event.target.value = ''; return this.backupDo('upload', file); },
    metricsRestart() { return metricsModule ? metricsModule.restart(this.metricsPanel, this.metricsOptions()) : Promise.resolve(); },
    // --- 当前播放（只读，逻辑在 admin-playback.js） ------------------------
    playbackRefresh() {
      if (!playbackModule || !this.playbackPanel) return Promise.resolve();
      return playbackModule.refresh(this.playbackPanel, { api: (path, opts) => this.api(path, opts) });
    },
    playbackSetAuto(enabled) {
      if (playbackModule && this.playbackPanel) playbackModule.setAutoRefresh(this.playbackPanel, enabled, { api: (path, opts) => this.api(path, opts) });
    },
    playbackLeave() { if (playbackModule && this.playbackPanel) playbackModule.leave(this.playbackPanel); },
    playbackReset() { if (playbackModule && this.playbackPanel) playbackModule.reset(this.playbackPanel); },
    playbackFmt(name, ...args) { return playbackModule && typeof playbackModule[name] === 'function' ? playbackModule[name](...args) : ''; },
    themeLeave() { if (themeModule && this.themeAdmin) themeModule.leave(this.themeAdmin); },
    themeReset() { if (themeModule && this.themeAdmin) themeModule.reset(this.themeAdmin); },
    themeOpenUpload() { if (themeModule && this.themeAdmin) themeModule.openUploadDialog(this.themeAdmin); },
    themeOpenUpdate(theme) { return themeModule && this.themeAdmin ? themeModule.openUpdateDialog(this.themeAdmin, theme) : false; },
    themeCloseDialog() { if (themeModule && this.themeAdmin) themeModule.closeDialog(this.themeAdmin); },
    themeSelectFile(event) {
      if (!themeModule || !this.themeAdmin) return;
      const input = event && event.target;
      themeModule.selectFile(this.themeAdmin, input && input.files ? input.files[0] : null);
    },
    themeSubmit() {
      if (!themeModule || !this.themeAdmin) return Promise.resolve(false);
      return themeModule.submitDialog(this.themeAdmin, { api: (path, opts) => this.api(path, opts) });
    },
    themeToggle(theme) {
      if (!themeModule || !this.themeAdmin) return Promise.resolve(false);
      return themeModule.toggleTheme(this.themeAdmin, theme, { api: (path, opts) => this.api(path, opts) });
    },
    themeSetDefault(theme) {
      if (!themeModule || !this.themeAdmin) return Promise.resolve(false);
      return themeModule.setSiteDefault(this.themeAdmin, theme, { api: (path, opts) => this.api(path, opts) });
    },
    themeDelete(theme) {
      if (!themeModule || !this.themeAdmin) return Promise.resolve(false);
      if (!confirm('删除主题「' + (theme && theme.name ? theme.name : '') + '」？删除后其公开资源链接将不再可用，此操作不可撤销。')) return Promise.resolve(false);
      return themeModule.deleteTheme(this.themeAdmin, theme, { api: (path, opts) => this.api(path, opts) });
    },
    themeOpenPreview(theme, mode) { return themeModule && this.themeAdmin ? themeModule.openPreview(this.themeAdmin, theme, mode) : false; },
    themePreviewMode(mode) { if (themeModule && this.themeAdmin) themeModule.setPreviewMode(this.themeAdmin, mode); },
    themeClosePreview() { if (themeModule && this.themeAdmin) themeModule.closePreview(this.themeAdmin); },
    themePending(theme) { return themeModule && this.themeAdmin && theme ? themeModule.isThemePending(this.themeAdmin, theme.id) : false; },
    themeFormatBytes(value) { return themeModule ? themeModule.formatBytes(value) : ''; },
    themeStateText(theme) { return themeModule ? themeModule.themeStateText(theme) : ''; },
    themeStateClass(theme) { return themeModule ? themeModule.themeStateClass(theme) : ''; },
    // --- 观看活动与保活提醒（逻辑在 admin-activity.js） -------------------
    activityBadge(s) { return activityModule ? activityModule.badgeFor(s) : { state: 'unknown', label: '—', className: '' }; },
    activityRemainingText(s) { return activityModule ? activityModule.remainingForServer(s) : '—'; },
    activitySourceText(s) { return activityModule ? activityModule.sourceForServer(s) : ''; },
    activityServerTitle(s) { return activityModule ? activityModule.serverTooltip(s) : ''; },
    activityObservedText(s, field) { return activityModule ? activityModule.evidenceText(s, field) : '—'; },
    activityObservedTitle(s, field) { return activityModule ? activityModule.evidenceTitle(s, field) : ''; },
    openActivity(s) {
      if (!activityModule || !s) return;
      activityModule.openActivity(this.activityDialog, {
        serverId: s.id !== undefined && s.id !== null ? s.id : s.index,
        serverName: s.name || '',
        api: (path, opts) => this.api(path, opts),
      });
      this.$nextTick(() => lucide.createIcons());
    },
    closeActivity() { if (activityModule) activityModule.closeActivity(this.activityDialog); },
    reloadActivity() {
      if (!activityModule) return;
      activityModule.refreshActivity(this.activityDialog, { api: (path, opts) => this.api(path, opts) });
    },
    async saveActivitySettings() {
      if (!activityModule) return;
      const dialog = this.activityDialog;
      const serverId = dialog && dialog.serverId;
      const saved = await activityModule.saveActivity(dialog, { api: (path, opts) => this.api(path, opts) });
      // 只有服务端返回成功后才刷新列表；切换节点后旧结果不覆盖新弹窗。
      if (!saved || !dialog || dialog.serverId !== serverId || this.currentPage !== 'servers') return;
      await this.refreshServers(this.refreshSignal());
      this.$nextTick(() => lucide.createIcons());
    },
    async setServerAggregation(s) {
      const id = s.id;
      if (!id || this.aggregationPending[id]) return;
      const enabled = s.aggregationEnabled === false;
      const epoch = this.sessionEpoch;
      this.aggregationPending[id] = true;
      try {
        const result = await this.api(
          '/admin/api/upstream/' + encodeURIComponent(id) + '/aggregation',
          { method: 'PATCH', body: JSON.stringify({ aggregationEnabled: enabled }) }
        );
        if (this.staleSession(epoch)) return;
        this.abortRefresh();
        this.upstreamList = this.upstreamList.map(row => row.id === id
          ? { ...row, aggregationEnabled: result.aggregationEnabled } : row);
        this.stats.upstream = (this.stats.upstream || []).map(row => row.id === id
          ? { ...row, aggregationEnabled: result.aggregationEnabled } : row);
        if (this.currentPage === 'servers') {
          // abortRefresh also cancelled any pending lookup of the inherited playback mode.
          if (this.settingsLoadState === 'loading') this.refreshSettings(this.refreshSignal());
          await this.refreshServers(this.refreshSignal());
        }
        if (this.currentPage === 'dashboard') await this.refreshDashboard(this.refreshSignal());
      } catch (e) {
        if (this.staleSession(epoch)) return;
        alert('聚合设置失败：' + (e.message || '未知错误'));
      } finally {
        if (!this.staleSession(epoch)) { delete this.aggregationPending[id]; this.$nextTick(() => lucide.createIcons()); }
      }
    },
    openAddProxy() { this.proxyForm = { name:'', url:'' }; this.proxyTestState = { loading: false, result: null }; this.showProxyModal = true; },
    async testProxy(proxyUrl, targetUrl) {
      try {
        const res = await this.api('/admin/api/proxies/test', { method:'POST', body:JSON.stringify({ proxyUrl, targetUrl }) });
        return res;
      } catch(e) {
        return { success: false, latency: 0, error: (e && e.message) ? e.message : '请求失败' };
      }
    },
    async testProxyById(proxyId, targetUrl) {
      try {
        const res = await this.api('/admin/api/proxies/test', { method:'POST', body:JSON.stringify({ proxyId, targetUrl }) });
        return res;
      } catch(e) {
        return { success: false, latency: 0, error: (e && e.message) ? e.message : '请求失败' };
      }
    },
    async testProxyModal() {
      if (!this.proxyForm.url) { alert('请先填写代理 URL'); return; }
      this.proxyTestState.loading = true;
      this.proxyTestState.result = null;
      const r = await this.testProxy(this.proxyForm.url, 'https://www.google.com');
      this.proxyTestState.loading = false;
      this.proxyTestState.result = r;
    },
    async testProxyCard(p) {
      p.testing = true;
      const r1 = await this.testProxyById(p.id, 'https://www.google.com');
      const bound = this.upstreamList.find(s => s.proxyId === p.id);
      let msg = r1.success ? `谷歌连通: ✓ ${r1.latency}ms` : `谷歌连通: ✗ ${r1.error || 'HTTP '+r1.statusCode}`;
      if (bound) {
        const r2 = await this.testProxyById(p.id, bound.url);
        msg += '\n' + (r2.success ? `${bound.name}: ✓ ${r2.latency}ms` : `${bound.name}: ✗ ${r2.error || 'HTTP '+r2.statusCode}`);
      }
      p.testing = false;
      alert(msg);
    },
    async saveProxy() { if (this._savingProxy) return; this._savingProxy = true; try { await this.api('/admin/api/proxies', { method:'POST', body:JSON.stringify(this.proxyForm) }); this.showProxyModal = false; await this.refreshProxies(); } catch(e) { alert('添加失败：' + (e.message || '未知错误')); } finally { this._savingProxy = false; } },
    async deleteProxy(id) { if(!confirm('删除代理？')) return; try { await this.api('/admin/api/proxies/'+id, { method:'DELETE' }); await this.refreshProxies(); } catch(e) { alert('删除失败：' + (e.message || '未知错误')); } },
    refreshUsers(signal) {
      return Promise.all([
        this.refreshList('users', 'userList', 'users', '加载用户列表失败', signal),
        this.refreshUpstream(signal),
      ]);
    },
    openAddUser() { this.editUserId = null; this.userForm = { username:'', password:'', enabled:true, allowedServers:[], maxParentalRating:0, blockUnratedItems:false }; this.userLibraryGroups = []; this.showUserModal = true; this.$nextTick(()=>lucide.createIcons()); },
    editUser(u) {
      this.editUserId = u.id;
      this.userForm = { username:u.username, password:'', enabled:u.enabled, allowedServers: u.allowedServers ? [...u.allowedServers] : [], maxParentalRating: u.maxParentalRating || 0, blockUnratedItems: !!u.blockUnratedItems };
      this.showUserModal = true;
      // 折叠列表：只渲染服务器骨架，点击条目时才按需拉取库列表，避免服务器多时打开卡顿。
      const scope = this.userForm.allowedServers.length > 0
        ? this.upstreamList.filter(s => this.userForm.allowedServers.includes(s.id))
        : this.upstreamList;
      this.userLibraryGroups = this.buildLibraryGroupSkeletons(scope, u.hiddenLibraries);
      this.$nextTick(()=>lucide.createIcons());
    },
    async saveUser() {
      if (this._savingUser) return;
      this._savingUser = true;
      try {
        if (this.editUserId) {
          // 清空用户名时后端收不到该键会保持原名，界面却弹“保存成功”：先中止并提示。
          const username = (this.userForm.username || '').trim();
          if (!username) { alert('用户名不能为空'); return; }
          const body = { username };
          if (this.userForm.password && (this.userForm.password.length < 8 || this.userForm.password.length > 128)) { alert('密码长度必须介于 8 和 128 之间'); return; }
          if (this.userForm.password) body.password = this.userForm.password;
          body.enabled = this.userForm.enabled;
          // 始终按数组提交勾选结果：空数组表示允许全部服务器；null 会被后端视为“不修改”，旧限制无法清除。
          body.allowedServers = [...this.userForm.allowedServers];
          body.maxParentalRating = parseInt(this.userForm.maxParentalRating || 0, 10);
          body.blockUnratedItems = !!this.userForm.blockUnratedItems;
          // 离线服务器不提交 key（后端保持原配置），在线服务器提交勾选结果（含空数组 = 全部显示）。
          body.hiddenLibraries = this.groupHiddenPayload(this.userLibraryGroups);
          await this.api('/admin/api/users/' + this.editUserId, { method:'PUT', body:JSON.stringify(body) });
        } else {
          if (!this.userForm.username || !this.userForm.password) { alert('用户名和密码不能为空'); return; }
          if (this.userForm.password.length < 8 || this.userForm.password.length > 128) { alert('密码长度必须介于 8 和 128 之间'); return; }
          const body = { username:this.userForm.username, password:this.userForm.password, allowedServers: this.userForm.allowedServers.length > 0 ? this.userForm.allowedServers : null, maxParentalRating: parseInt(this.userForm.maxParentalRating || 0, 10), blockUnratedItems: !!this.userForm.blockUnratedItems };
          await this.api('/admin/api/users', { method:'POST', body:JSON.stringify(body) });
        }
        this.showUserModal = false; await this.refreshUsers();
      } catch(e) { alert('保存失败：' + (e.message || '未知错误')); } finally { this._savingUser = false; }
    },
    // 折叠列表骨架：只含服务器元信息与已存隐藏项，库列表等展开时再按需拉取。
    buildLibraryGroupSkeletons(servers, hidden) {
      hidden = hidden || {};
      return this.decorateLibraryGroups((servers || []).map(s => ({
        serverId: s.id,
        name: s.name,
        online: !!s.online,
        libraries: [],
        hiddenIds: (hidden[s.id] || []).slice(),
        loaded: false, // 本次面板是否成功拉取过；未成功拉取则不提交 key，后端保留其已存配置
      })));
    },
    decorateLibraryGroups(groups) {
      for (const g of (groups || [])) { g.expanded = false; g.loading = false; g.error = ''; }
      return groups;
    },
    // 展开/折叠某个服务器；首次展开时按需拉取库列表，之后复用内存结果。
    async toggleLibraryGroup(g) {
      if (g.expanded) { g.expanded = false; return; }
      g.expanded = true;
      if (!g.loaded && g.libraries.length === 0 && !g.loading) await this.fetchLibraryGroup(g);
      this.$nextTick(()=>lucide.createIcons());
    },
    async fetchLibraryGroup(g, refresh) {
      if (g.loading) return;
      const epoch = this.sessionEpoch;
      g.loading = true; g.error = '';
      try {
        const libraries = await this.api('/admin/api/upstream/' + g.serverId + '/libraries' + (refresh ? '?refresh=1' : ''));
        if (this.staleSession(epoch)) return;
        g.libraries = libraries || [];
        g.online = true;
        g.loaded = true;
        g.hiddenIds = g.hiddenIds.filter(id => g.libraries.some(l => l.id === id));
      } catch (e) {
        if (this.staleSession(epoch)) return;
        g.online = false;
        g.error = (e && e.message) ? e.message : '加载失败';
      } finally {
        g.loading = false;
        this.$nextTick(()=>lucide.createIcons());
      }
    },
    async refreshLibraryGroup(g) { await this.fetchLibraryGroup(g, true); },
    toggleGroupAll(g, val) { g.hiddenIds = val ? g.libraries.map(l => l.id) : []; },
    isGroupAllHidden(g) { return g.libraries.length > 0 && g.libraries.every(l => g.hiddenIds.includes(l.id)); },
    groupHiddenPayload(groups) {
      const payload = {};
      for (const g of groups) {
        if (!g.loaded || g.error) continue; // 未成功加载的服务器不提交 key，后端不触碰其已存配置
        payload[g.serverId] = g.hiddenIds.slice();
      }
      return payload;
    },
    async openAdminHome() {
      const epoch = this.sessionEpoch;
      this.adminHomeOpen = true;
      this.adminLibraryGroups = [];
      this.adminHomeError = '';
      this.libraryGroupsLoading = true;
      try {
        const hidden = (await this.api('/admin/api/home-libraries')).hidden || {};
        if (this.staleSession(epoch)) return;
        this.adminLibraryGroups = this.buildLibraryGroupSkeletons(this.upstreamList, hidden);
      } catch (e) {
        if (this.staleSession(epoch)) return;
        // 失败必须是一个明确的错误状态，不能渲染成“暂无已配置的上游服务器”。
        this.adminHomeError = e && e.message ? e.message : '未知错误';
        alert('加载上游库失败：' + this.adminHomeError);
      } finally {
        if (!this.staleSession(epoch)) { this.libraryGroupsLoading = false; this.$nextTick(()=>lucide.createIcons()); }
      }
    },
    async saveAdminHome() {
      // 空列表可能只是加载失败：此时保存会用空 payload 抹掉已存的隐藏项。
      if (this.adminHomeError) { alert('上游库列表加载失败，请重试后再保存'); return; }
      const epoch = this.sessionEpoch;
      try {
        await this.api('/admin/api/home-libraries', { method:'PUT', body:JSON.stringify({ hidden: this.groupHiddenPayload(this.adminLibraryGroups) }) });
        if (this.staleSession(epoch)) return;
        this.adminHomeOpen = false;
      } catch(e) { if (!this.staleSession(epoch)) alert('保存失败：' + (e.message || '未知错误')); }
    },
    async toggleUser(u) { try { const enabled = !u.enabled; await this.api('/admin/api/users/' + u.id, { method:'PUT', body:JSON.stringify({enabled}) }); await this.refreshUsers(); } catch(e) { alert('操作失败：' + (e.message || '未知错误')); } },
    async deleteUser(id) { if(!confirm('删除用户？该操作不可撤销。')) return; try { await this.api('/admin/api/users/' + id, { method:'DELETE' }); await this.refreshUsers(); } catch(e) { alert('删除失败：' + (e.message || '未知错误')); } },
    async refreshServerUAOptions(signal) {
      const gen = this.uaRequestID;
      const epoch = this.sessionEpoch;
      const token = localStorage.getItem('eio_admin_token');
      try {
        const ua = await this.api('/admin/api/ua', { signal });
        // 选项预取不设置 uaLoadedOnce；旧账号、已离开页面或已被 refreshUAs 超越的结果不得回填。
        if (gen !== this.uaRequestID || this.staleSession(epoch) || (signal && signal.aborted)) return;
        if (localStorage.getItem('eio_admin_token') !== token) return;
        this.uaResident = ua.resident || []; this.uaServers = ua.servers || [];
      } catch(e) {}
    },
    async refreshUAs(signal) {
      const gen = ++this.uaRequestID;
      const epoch = this.sessionEpoch;
      const token = localStorage.getItem('eio_admin_token');
      this.uaLoading = true; this.uaError = '';
      try {
        const data = await this.api('/admin/api/ua', { signal });
        if (gen !== this.uaRequestID || this.staleSession(epoch) || (signal && signal.aborted)) return;
        if (localStorage.getItem('eio_admin_token') !== token) return;
        this.uaRecent = data.recent || []; this.uaResident = data.resident || []; this.uaServers = data.servers || [];
        this.uaLoadedOnce = true; this.uaError = '';
      } catch(e) {
        if (gen !== this.uaRequestID || this.staleSession(epoch) || (signal && signal.aborted) || this.isAbort(e)) return;
        if (localStorage.getItem('eio_admin_token') !== token) return;
        this.uaError = e.message || '加载失败';
        // 首次加载失败不能伪装成“没有数据”；已加载过的列表在刷新失败时保持原样。
        if (!this.uaLoadedOnce) { this.uaRecent = []; this.uaResident = []; this.uaServers = []; }
      } finally {
        // 旧请求被 abort 后已经离开过 UA 页（可能又快速回来，watch 已同步
        // 设置 uaLoading = true）：它不再拥有 UI 状态，不能清掉新页面的 loading。
        if (gen === this.uaRequestID && !this.staleSession(epoch) && !(signal && signal.aborted)
            && localStorage.getItem('eio_admin_token') === token) {
          this.uaLoading = false;
          this.$nextTick(()=>lucide.createIcons());
        }
      }
    },
    retryUAs() { this.refreshUAs(this.refreshSignal()); },
    formatUATime(v) { if(!v) return '—'; const d = new Date(v); return isNaN(d.getTime()) ? '—' : d.toLocaleString(); },
    uaAgeText(item) { if(!item || !item.ageKnown) return '采集时间未知，建议重新采集'; return '采集于 ' + item.ageDays + ' 天前'; },
    uaSummary(item) { const ua = (item && item.userAgent) || ''; return ua.length > 60 ? ua.slice(0, 60) + '…' : ua; },
    uaClientLabel(item) { if(!item) return '未知客户端'; const parts = []; if(item.client) parts.push(item.client); if(item.clientVersion) parts.push(item.clientVersion); return parts.join(' ') || '未知客户端'; },
    boundServerNames(servers) { return (servers || []).map(s => s.name).join('、'); },
    residentOptionLabel(r) { return r.name + ' · ' + this.uaClientLabel(r) + (r.isOld ? '（采集较早）' : ''); },
    selectedResidentIsOld() { if(this.serverForm.spoofClient !== 'resident') return false; const r = (this.uaResident || []).find(x => x.id === this.serverForm.uaProfileId); return !!(r && r.isOld); },
    selectedResidentMissing() {
      if (this.serverForm.spoofClient !== 'resident') return false;
      if (!this.serverForm.uaProfileId) return false;
      return !(this.uaResident || []).some(x => x.id === this.serverForm.uaProfileId);
    },
    openUADetail(item) { this.uaDetail = item; this.$nextTick(()=>lucide.createIcons()); },
    async copyText(text) { if(!text) return; try { await navigator.clipboard.writeText(text); } catch(e) {} },
    openSaveResident(recent) { this.uaSaveDialog = { rename: false, recentId: recent.id, name: this.uaClientLabel(recent) }; },
    openRenameResident(r) { this.uaSaveDialog = { rename: true, id: r.id, name: r.name, expectedRevision: r.revision }; },
    async saveRecentUA() {
      if (this.uaPending.save) return;
      if(!this.uaSaveDialog) return; const d = this.uaSaveDialog; this.uaPending.save = true;
      try { const res = await this.api('/admin/api/ua/resident', { method:'POST', body: JSON.stringify({ recentId: d.recentId, name: d.name }) }); this.uaSaveDialog = null; await this.refreshUAs(); if (res.alreadySaved) alert('该身份已存在常驻 UA'); }
      catch(e) { alert('保存失败：' + e.message); }
      finally { this.uaPending.save = false; }
    },
    async renameResidentUA() {
      if (this.uaPending.save) return;
      const d = this.uaSaveDialog; if(!d || !d.rename) return; this.uaPending.save = true;
      try { await this.api('/admin/api/ua/resident/' + d.id, { method:'PATCH', body: JSON.stringify({ name: d.name, expectedRevision: d.expectedRevision }) }); this.uaSaveDialog = null; await this.refreshUAs(); }
      catch(e) { alert('重命名失败：' + e.message); }
      finally { this.uaPending.save = false; }
    },
    openReplaceResident(r) { this.uaReplaceDialog = { id: r.id, name: r.name, revision: r.revision, recentId: '' }; },
    async replaceResidentUA() {
      if (this.uaPending.replace) return;
      const d = this.uaReplaceDialog; if(!d) return; if(!d.recentId) { alert('请选择一条最近采集'); return; } this.uaPending.replace = true;
      try { await this.api('/admin/api/ua/resident/' + d.id + '/replace', { method:'POST', body: JSON.stringify({ recentId: d.recentId, expectedRevision: d.revision }) }); this.uaReplaceDialog = null; await this.refreshUAs(); await this.refreshServers(); this.startUAReconnectPoll(); }
      catch(e) { alert('更新失败：' + e.message); }
      finally { this.uaPending.replace = false; }
    },
    async deleteResidentUA(r) {
      if (this.uaPending.delete) return;
      if (!confirm('删除常驻 UA「' + r.name + '」？')) return;
      this.uaPending.delete = true;
      try { await this.api('/admin/api/ua/resident/' + r.id, { method: 'DELETE', body: JSON.stringify({ expectedRevision: r.revision }) }); await this.refreshUAs(); }
      catch (e) { if (e.status === 409 && e.data && e.data.boundServers) { alert('该常驻 UA 正在被以下服务器引用，无法删除：' + e.data.boundServers.map(s => s.name).join('、')); } else { alert('删除失败：' + e.message); } }
      finally { this.uaPending.delete = false; }
    },
    openUAAssignments(r) {
      const bound = {}; (r.boundServers || []).forEach(s => { bound[s.id] = true; });
      this.uaAssignmentDialog = { id: r.id, name: r.name, revision: r.revision,
        rows: (this.uaServers || []).map(s => ({ id: s.id, name: s.name, currentSpoof: s.spoofClient, currentProfile: s.uaProfileId || '', bound: !!bound[s.id], checked: !!bound[s.id] })) };
    },
    async saveUAAssignments() {
      if (this.uaPending.assign) return;
      const d = this.uaAssignmentDialog; if(!d) return;
      const assignServerIds = []; const releaseServerIds = []; const expectedBindings = [];
      for (const row of d.rows) {
        expectedBindings.push({ serverId: row.id, spoofClient: row.currentSpoof, uaProfileId: row.currentProfile || '' });
        if (row.checked && !row.bound) assignServerIds.push(row.id);
        if (!row.checked && row.bound) releaseServerIds.push(row.id);
      }
      if (assignServerIds.length === 0 && releaseServerIds.length === 0) { alert('没有变更'); return; }
      this.uaPending.assign = true;
      try { await this.api('/admin/api/ua/resident/' + d.id + '/assignments', { method:'POST', body: JSON.stringify({ assignServerIds, releaseServerIds, expectedProfileRevision: d.revision, expectedBindings }) }); this.uaAssignmentDialog = null; await this.refreshUAs(); await this.refreshServers(); this.startUAReconnectPoll(); }
      catch(e) { alert('保存失败：' + e.message); }
      finally { this.uaPending.assign = false; }
    },
    // 方案 §8.1：绑定或更新成功后存在重连任务时，每 2 秒短时刷新服务器
    // 状态，最多 30 秒；离页或登出取消。轮询停止不等于任务失败，仍在
    // 重连的状态保留，用户可手动刷新。
    startUAReconnectPoll() {
      if (!this.isLoggedIn) return;
      clearTimeout(this._uaPollDeadline);
      this._uaPollDeadline = setTimeout(() => this.stopUAReconnectPoll(), 30000);
      if (this._uaPollController) return;
      const controller = this._uaPollController = new AbortController();
      const { signal } = controller;
      const poll = async () => {
        try {
          const list = await this.api('/admin/api/upstream', { signal });
          if (signal.aborted) return;
          this.upstreamList = list; this.$nextTick(() => lucide.createIcons());
        } catch (e) { /* 轮询失败不弹窗，下一轮重试 */ }
        if (!signal.aborted) this._uaPollTimer = setTimeout(poll, 2000);
      };
      this._uaPollTimer = setTimeout(poll, 2000);
    },
    stopUAReconnectPoll() {
      clearTimeout(this._uaPollTimer);
      clearTimeout(this._uaPollDeadline);
      this._uaPollTimer = this._uaPollDeadline = null;
      this._uaPollController?.abort();
      this._uaPollController = null;
    },
  }
}).mount('#app');
