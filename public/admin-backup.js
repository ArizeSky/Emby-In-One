/* Backup and restore page of the admin panel.
 *
 * Loaded by admin.html before admin.js; exposes one global, EIOAdminBackup.
 * admin.js only wires methods to it (same pattern as admin-metrics.js).
 *
 * Rules:
 *  - the server runs one job at a time and owns its state. The page polls only
 *    while a job or a restart it is waiting for runs.
 *  - polling never touches the settings form, so typed text is not lost.
 *  - the form is edited in a drawer, one topic at a time; closing it without
 *    saving puts the stored settings back.
 *  - secrets are sent but never received: an empty field keeps the stored one.
 */
(function (root) {
  'use strict';

  var BASE = '/admin/api/backup';
  var POLL_MS = 1000;
  // How long the page waits for the new process before it reports a problem.
  var RESTART_WAIT_MS = 120000;
  var UPLOAD_TRIES = 3;
  var TARGETS = [
    { id: 'local', name: '本机目录' }, { id: 's3', name: 'S3 对象存储' }, { id: 'webdav', name: 'WebDAV' }
  ];
  var KINDS = { auto: '定时', manual: '手动', prerestore: '恢复前自动备份', prereset: '重置前自动备份' };
  var doc = root.document || (typeof document !== 'undefined' ? document : null);

  // Timers, controllers and files stay out of the (Vue-reactive) state.
  var runtime = new WeakMap();
  function rt(state) {
    var entry = runtime.get(state);
    if (!entry) { entry = { timer: null, controller: null, active: false, options: null, listId: 0, rereadForm: false }; runtime.set(state, entry); }
    return entry;
  }

  function newState() {
    return {
      generation: 0, loading: false, error: '', data: null, form: null, currentPassword: '',
      saving: false, saveError: '', notice: '', actionError: '',
      testing: '', tests: {},
      drawer: '', // 'schedule' | 'encryption' | id of a location
      list: { target: 'local', loading: false, error: '', items: null },
      upload: null, // { name, percent }
      watching: '', // kind of the job whose result this page is waiting for
      watchingJob: '', // and its id: after a restart, or with another panel open, the server may show a different job
      source: null, // what the last "prepare" read, to repeat it with a password
      dialog: null, // { kind: 'download' | 'password' | 'restore', … }
      restartingFrom: '', restartDeadline: 0
    };
  }

  // --- formatting -----------------------------------------------------------
  function bytes(value) {
    if (typeof value !== 'number' || !isFinite(value)) return '未知';
    var units = ['B', 'KB', 'MB', 'GB', 'TB'];
    var i = 0;
    while (value >= 1024 && i < units.length - 1) { value /= 1024; i++; }
    return (i === 0 || value >= 100 ? Math.round(value) : value.toFixed(1)) + ' ' + units[i];
  }
  function when(value) {
    var date = new Date(value);
    return value && !isNaN(date) ? date.toLocaleString() : '未知';
  }
  function message(error) { return (error && error.message) || '未知错误'; }
  function targetName(id) {
    for (var i = 0; i < TARGETS.length; i++) if (TARGETS[i].id === id) return TARGETS[i].name;
    return id;
  }

  // --- derived view ---------------------------------------------------------
  function restoreNotice(data) {
    var restore = data.restore;
    if (!restore) return null;
    var from = when(restore.backupAt);
    if (restore.phase === 'done') return { tone: 'ok', text: '已恢复到 ' + from + ' 的备份。', button: '知道了' };
    if (restore.phase === 'failed') return { tone: 'bad', text: '恢复 ' + from + ' 的备份失败，已自动还原为原来的数据。原因：' + (restore.message || '未知'), button: '知道了' };
    if (restore.phase === 'pending') return { tone: 'wait', text: from + ' 的备份已准备好，下次启动程序时恢复。请手动重启程序；在此之前的改动会被备份内容覆盖。', button: '取消恢复' };
    return null;
  }

  function remoteEnabled(form) { return form.s3.enabled || form.webdav.enabled; }

  // address says where a location points, for the closed row.
  function address(id, settings, data) {
    if (id === 'local') return settings.local.dir || data.defaultDir;
    if (id === 's3') return settings.s3.bucket ? settings.s3.bucket + '，' + settings.s3.endpoint : 'AWS S3、Cloudflare R2、MinIO、阿里云 OSS 等';
    return settings.webdav.url || 'Nextcloud、坚果云、群晖、OpenList 等';
  }

  function view(state) {
    var data = state && state.data;
    if (!data) return null;
    var settings = data.settings;
    var job = data.job;
    var running = !!(job && job.running);
    var schedule = settings.schedule;
    var form = state.form;
    var drawer = state.drawer;
    var remote = !!form && remoteEnabled(form);
    var rows = [
      {
        id: 'schedule', name: '定时备份', on: schedule.enabled,
        text: schedule.enabled ? (schedule.everyDays === 1 ? '每天 ' : '每 ' + schedule.everyDays + ' 天，') + schedule.time + '，每个位置保留最近 ' + settings.keep + ' 份' : '目前只能手动备份'
      },
      { id: 'encryption', name: '加密', on: settings.encryption.enabled, text: settings.encryption.enabled ? '新备份使用密码加密' : '备份里有上游账号和密码，建议加密' }
    ];
    TARGETS.forEach(function (target) {
      var result = (data.results || {})[target.id];
      var enabled = settings[target.id].enabled;
      rows.push({
        id: target.id, name: target.name, on: enabled, text: address(target.id, settings, data),
        tone: result ? (result.ok ? 'ok' : 'bad') : '',
        last: result ? '上次备份：' + when(result.at) + (result.ok ? ' 成功，' + bytes(result.size) : ' 失败，' + result.error) : ''
      });
    });
    return {
      running: running,
      phase: running ? (job.phase || '正在处理') : '',
      blocked: running || !!state.restartingFrom || !!state.upload,
      rows: rows,
      hasTarget: TARGETS.some(function (target) { return settings[target.id].enabled; }),
      next: !schedule.enabled ? '未开启定时备份' : data.next && new Date(data.next) > new Date() ? '下次定时备份：' + when(data.next) : '定时备份即将开始',
      retry: data.retryAt ? '上次有位置备份失败，将在 ' + when(data.retryAt) + ' 自动重试。' : '',
      database: bytes(data.databaseBytes),
      timezone: data.timezone,
      notice: restoreNotice(data),
      drawerTitle: rows.filter(function (row) { return row.id === drawer; }).map(function (row) { return row.name; })[0] || '',
      remote: remote,
      // A remote location needs a backup password; ask for it right there.
      askEncryption: !!form && (drawer === 'encryption' || !form.encryption.set && (drawer === 's3' || drawer === 'webdav') && form[drawer].enabled),
      // Files can be listed only where the saved settings point to.
      listTargets: TARGETS.filter(function (target) {
        return target.id === 'local' || (target.id === 's3' ? settings.s3.endpoint && settings.s3.bucket : settings.webdav.url);
      }),
      items: (state.list.items || []).map(function (item) {
        return {
          name: item.name, when: when(item.createdAt), size: bytes(item.size), kind: KINDS[item.kind] || item.kind,
          encrypted: item.encrypted, foreign: !item.own
        };
      })
    };
  }

  // --- form -----------------------------------------------------------------
  function newForm(settings) {
    var copy = JSON.parse(JSON.stringify(settings));
    copy.encryption.password = '';
    copy.encryption.repeat = '';
    copy.encryption.set = copy.encryption.enabled;
    copy.s3.secretAccessKey = '';
    copy.webdav.password = '';
    return copy;
  }
  function locations(form) {
    var s3 = Object.assign({}, form.s3);
    var webdav = Object.assign({}, form.webdav);
    delete s3.secretSet;
    delete webdav.passwordSet;
    return { local: { enabled: form.local.enabled, dir: form.local.dir }, s3: s3, webdav: webdav };
  }

  // --- requests -------------------------------------------------------------
  function call(state, path, init) {
    var r = rt(state);
    if (!r.options) return Promise.reject(new Error('页面已关闭'));
    return r.options.api(BASE + path, init || {});
  }
  function send(state, method, path, body) {
    return call(state, path, { method: method, body: body === undefined ? undefined : JSON.stringify(body) });
  }
  // guard drops whatever arrives after the page was left or the session ended.
  function guard(state) {
    var generation = state.generation;
    return function () { return generation === state.generation; };
  }

  function schedulePoll(state) {
    var r = rt(state);
    clearTimeout(r.timer);
    r.timer = null;
    var job = state.data && state.data.job;
    if (!r.active || !(state.restartingFrom || state.watching || job && job.running)) return;
    r.timer = setTimeout(function () { r.timer = null; load(state); }, POLL_MS);
  }

  // load reads the overview once and polls on while something is running.
  function load(state) {
    var r = rt(state);
    if (!r.active) return Promise.resolve();
    if (r.controller) r.controller.abort();
    var controller = r.controller = new AbortController();
    var alive = guard(state);
    var current = function () { return alive() && r.controller === controller; };
    // After a restore the login of this page may no longer exist. That is an
    // expected end, not an expired session.
    var init = { signal: controller.signal, skipAuthLogout: !!state.restartingFrom };
    return Promise.resolve().then(function () { return call(state, '', init); }).then(function (data) {
      if (!current()) return;
      state.data = data;
      state.error = '';
      if (!state.form || r.rereadForm) { state.form = newForm(data.settings); r.rereadForm = false; }
      settle(state, data);
    }, function (error) {
      if (!current()) return;
      if (state.restartingFrom) {
        if (error && error.status === 401) {
          var options = r.options;
          state.restartingFrom = '';
          state.watching = '';
          options.signedOut('程序已用备份中的数据重新启动。请用备份时的管理员账号和密码重新登录。');
          return;
        }
        if (Date.now() < state.restartDeadline) return; // expected while it is down
        state.restartingFrom = '';
        state.watching = '';
        state.error = '程序没有按预期恢复运行，请检查服务状态和日志。';
        return;
      }
      if (error && error.status === 401) { leave(state); state.error = '登录已失效，请刷新页面重新登录'; return; }
      state.error = '读取备份状态失败：' + message(error);
    }).then(function () {
      if (!current()) return;
      r.controller = null;
      state.loading = false;
      schedulePoll(state);
    });
  }

  // settle reacts once to the end of the job or restart this page waits for.
  function settle(state, data) {
    var job = data.job;
    if (state.restartingFrom) {
      if (data.startedAt !== state.restartingFrom) {
        state.restartingFrom = '';
        state.watching = '';
        state.drawer = '';
        state.form = newForm(data.settings);
        loadList(state);
        return;
      }
      if (job && job.running) { state.restartDeadline = Date.now() + RESTART_WAIT_MS; return; }
      if (job && job.error) state.actionError = '恢复失败：' + job.error;
      else if (data.canRestart && Date.now() < state.restartDeadline) return;
      else if (data.canRestart) state.actionError = '程序没有按预期重启，请手动重启。备份会在启动时恢复。';
      state.restartingFrom = '';
      state.watching = '';
      loadList(state);
      return;
    }
    if (!state.watching) return;
    if (state.watchingJob && (!job || job.id !== state.watchingJob)) {
      state.watching = '';
      state.actionError = '无法确认这次操作的结果：程序已重新启动，或已开始其他任务。请查看各位置的备份状态。';
      loadList(state);
      return;
    }
    if (!job || job.running) return;
    var kind = state.watching;
    state.watching = '';
    if (kind === 'backup') {
      if (job.error) state.actionError = '备份未全部完成：' + job.error;
      else state.notice = '备份完成。';
      loadList(state);
    } else if (kind === 'prepare') {
      if (job.needPassword && state.source) {
        state.dialog = { kind: 'password', password: '', error: state.source.tried ? job.error : '', busy: false };
      } else if (job.error) {
        state.actionError = '无法使用这份备份：' + job.error;
      } else if (data.staged) {
        openRestore(state, data.staged);
      }
    }
  }

  // refresh(state, { api, confirm, signedOut }) opens the page.
  function refresh(state, options) {
    if (!state || !options || typeof options.api !== 'function') return Promise.resolve();
    var r = rt(state);
    r.active = true;
    r.options = options;
    state.loading = true;
    var alive = guard(state);
    var first = load(state).then(function () {
      // A backup checked earlier and never answered, e.g. after a page reload.
      var data = alive() && state.data;
      // A job started before this visit: report its end like one started here.
      var job = data && data.job;
      if (job && job.running && !state.watching && !state.restartingFrom) {
        if (job.kind === 'apply') {
          state.restartingFrom = data.startedAt;
          state.restartDeadline = Date.now() + RESTART_WAIT_MS;
        } else {
          state.watching = job.kind;
          state.watchingJob = job.id || '';
        }
      }
      if (data && data.staged && !state.dialog && !(data.job && data.job.running)) openRestore(state, data.staged);
    });
    return Promise.all([first, loadList(state)]);
  }

  function leave(state) {
    if (!state) return;
    var r = rt(state);
    r.active = false;
    state.generation++;
    clearTimeout(r.timer);
    r.timer = null;
    if (r.controller) r.controller.abort();
    r.controller = null;
    r.options = null;
    r.listId++;
    // Everything tied to this visit goes, typed secrets included. A running job
    // belongs to the server and shows up again on the next visit.
    var fresh = newState();
    for (var key in fresh) if (key !== 'generation') state[key] = fresh[key];
  }

  // --- settings -------------------------------------------------------------
  // focus runs after Vue has shown or removed the drawer.
  function focus(id) {
    Promise.resolve().then(function () {
      var element = doc && doc.getElementById && doc.getElementById(id);
      if (element) element.focus({ preventScroll: true });
    });
  }
  function resetForm(state) {
    state.form = newForm(state.data.settings);
    state.currentPassword = '';
    state.saveError = '';
    state.tests = {};
  }
  function openDrawer(state, id) {
    if (!state.data || !state.form || state.saving || state.drawer === id) return;
    if (state.drawer && !closeDrawer(state)) return;
    resetForm(state);
    state.notice = '';
    state.drawer = id;
    focus('backup-drawer');
  }
  function closeDrawer(state) {
    var r = rt(state);
    if (!state.drawer || state.saving) return;
    var changed = JSON.stringify(state.form) !== JSON.stringify(newForm(state.data.settings));
    if (changed && r.options && r.options.confirm && !r.options.confirm('修改还没有保存，确定放弃？')) return;
    var row = 'backup-row-' + state.drawer;
    state.drawer = '';
    resetForm(state);
    focus(row);
    return true;
  }

  function save(state) {
    var form = state.form;
    if (!form || state.saving) return Promise.resolve();
    state.saveError = '';
    state.notice = '';
    if (remoteEnabled(form)) form.encryption.enabled = true;
    if (form.encryption.enabled && !form.encryption.set && !form.encryption.password) {
      state.saveError = '请设置备份密码（至少 8 个字符）';
      return Promise.resolve();
    }
    if (form.encryption.enabled && form.encryption.password !== form.encryption.repeat) {
      state.saveError = '两次输入的备份密码不一致';
      return Promise.resolve();
    }
    if (!state.currentPassword) {
      state.saveError = '请输入当前管理员密码';
      return Promise.resolve();
    }
    var alive = guard(state);
    var body = Object.assign(locations(form), {
      version: form.version,
      schedule: { enabled: form.schedule.enabled, everyDays: Number(form.schedule.everyDays), time: form.schedule.time },
      keep: Number(form.keep),
      encryption: { enabled: form.encryption.enabled, password: form.encryption.enabled ? form.encryption.password : '' },
      currentPassword: state.currentPassword
    });
    state.saving = true;
    return send(state, 'PUT', '/settings', body).then(function () {
      if (!alive()) return;
      rt(state).rereadForm = true;
      if (state.drawer) focus('backup-row-' + state.drawer);
      state.drawer = '';
      state.currentPassword = '';
      state.tests = {};
      state.notice = '设置已保存。';
      return load(state).then(function () {
        if (!alive()) return;
        // The location shown below may just have been removed.
        var now = view(state);
        var shown = now && now.listTargets.some(function (target) { return target.id === state.list.target; });
        return loadList(state, shown ? undefined : 'local');
      });
    }).catch(function (error) {
      if (!alive()) return;
      state.saveError = message(error);
      if (error.status === 409) return load(state);
    }).then(function () { if (alive()) state.saving = false; });
  }

  function test(state, target) {
    if (!state.form || state.testing) return Promise.resolve();
    var alive = guard(state);
    state.testing = target;
    delete state.tests[target];
    return send(state, 'POST', '/test', Object.assign(locations(state.form), { target: target })).then(function () {
      if (alive()) state.tests[target] = { ok: true, text: '可以正常写入、读取和删除' };
    }, function (error) {
      if (alive()) state.tests[target] = { ok: false, text: message(error) };
    }).then(function () { if (alive()) state.testing = ''; });
  }

  // --- jobs -----------------------------------------------------------------
  function begin(state, kind, path, body) {
    var alive = guard(state);
    state.actionError = '';
    state.notice = '';
    return send(state, 'POST', path, body).then(function (started) {
      if (!alive()) return;
      state.watching = kind;
      state.watchingJob = started && started.job || '';
      return load(state);
    });
  }
  function report(state, alive, prefix) {
    return function (error) { if (alive()) state.actionError = prefix + message(error); };
  }

  function run(state) {
    return begin(state, 'backup', '/run').catch(report(state, guard(state), '备份没有开始：'));
  }

  function prepare(state, source, password) {
    state.source = Object.assign({}, source, { tried: !!password });
    var body = Object.assign({ password: password || '' }, source);
    return begin(state, 'prepare', '/restore/prepare', body);
  }

  // --- archive list ---------------------------------------------------------
  function loadList(state, target) {
    var r = rt(state);
    if (!r.active) return Promise.resolve();
    var id = ++r.listId;
    var list = state.list;
    if (target && target !== list.target) { list.target = target; list.items = null; }
    list.loading = true;
    list.error = '';
    var alive = guard(state);
    var current = function () { return alive() && r.listId === id; };
    return call(state, '/archives/' + list.target).then(function (data) {
      if (current()) list.items = data.archives;
    }, function (error) {
      if (current()) { list.error = message(error); list.items = null; }
    }).then(function () { if (current()) list.loading = false; });
  }

  function remove(state, name) {
    var r = rt(state);
    var target = state.list.target;
    if (r.options && r.options.confirm && !r.options.confirm('确定删除这份备份？删除后无法找回。\n' + name)) return Promise.resolve();
    var alive = guard(state);
    state.actionError = '';
    return send(state, 'DELETE', '/archives/' + target + '/' + encodeURIComponent(name)).then(function () {
      if (alive()) return loadList(state);
    }).catch(report(state, alive, '删除失败：'));
  }

  function restoreFrom(state, name) {
    var alive = guard(state);
    return prepare(state, { target: state.list.target, name: name }).catch(report(state, alive, '无法读取备份：'));
  }

  // --- upload ---------------------------------------------------------------
  function sendPiece(state, alive, id, offset, piece, tries) {
    return call(state, '/upload/' + id + '?offset=' + offset, {
      method: 'PUT', body: piece, headers: { 'Content-Type': 'application/octet-stream' }
    }).catch(function (error) {
      // No status: the connection broke. The same piece may safely be repeated.
      if (!alive() || error && error.status || tries <= 1) throw error;
      return sendPiece(state, alive, id, offset, piece, tries - 1);
    });
  }

  function upload(state, file) {
    if (!file || state.upload || !state.data) return Promise.resolve();
    var alive = guard(state);
    var size = state.data.chunkBytes;
    state.actionError = '';
    state.notice = '';
    if (!file.size) { state.actionError = '这个文件是空的'; return Promise.resolve(); }
    state.upload = { name: file.name, percent: 0 };
    return send(state, 'POST', '/upload').then(function (started) {
      function next(offset) {
        if (!alive()) return;
        if (offset >= file.size) {
          state.upload = null;
          return prepare(state, { uploadId: started.id, fileName: file.name });
        }
        return sendPiece(state, alive, started.id, offset, file.slice(offset, offset + size), UPLOAD_TRIES).then(function () {
          if (!alive()) return;
          var done = Math.min(offset + size, file.size);
          state.upload.percent = Math.floor(done / file.size * 100);
          return next(done);
        });
      }
      return next(0);
    }).catch(function (error) {
      if (!alive()) return;
      state.upload = null;
      state.actionError = '上传失败：' + message(error);
    });
  }

  // --- dialogs --------------------------------------------------------------
  function openDownload(state, name) {
    state.dialog = { kind: 'download', target: state.list.target, name: name, password: '', error: '', busy: false };
  }
  function openRestore(state, staged) {
    state.dialog = {
      kind: 'restore', id: staged.id, password: '', error: '', busy: false,
      sameServer: staged.sameServer,
      rows: [
        { label: '备份时间', value: when(staged.createdAt) },
        { label: '系统名称', value: staged.serverName || '未知' },
        { label: '程序版本', value: staged.appVersion || '未知' },
        { label: '上游服务器', value: staged.upstreams + ' 台' },
        { label: '普通用户', value: staged.users + ' 个' }
      ]
    };
  }

  function submitDialog(state) {
    var dialog = state.dialog;
    if (!dialog || dialog.busy) return Promise.resolve();
    if (!dialog.password) { dialog.error = '请输入密码'; return Promise.resolve(); }
    var alive = guard(state);
    var work;
    dialog.busy = true;
    dialog.error = '';
    if (dialog.kind === 'download') {
      work = send(state, 'POST', '/download', { target: dialog.target, name: dialog.name, currentPassword: dialog.password }).then(function (result) {
        if (!alive() || state.dialog !== dialog) return;
        state.dialog = null;
        var link = doc.createElement('a');
        link.href = result.url;
        link.download = dialog.name;
        link.click();
      });
    } else if (dialog.kind === 'password') {
      var source = Object.assign({}, state.source);
      delete source.tried;
      work = prepare(state, source, dialog.password).then(function () {
        if (alive() && state.dialog === dialog) state.dialog = null;
      });
    } else {
      var from = state.data.startedAt;
      work = send(state, 'POST', '/restore/apply', { id: dialog.id, currentPassword: dialog.password }).then(function () {
        if (!alive()) return;
        state.dialog = null;
        state.actionError = '';
        state.restartingFrom = from;
        state.restartDeadline = Date.now() + RESTART_WAIT_MS;
        return load(state);
      });
    }
    return work.catch(function (error) {
      if (!alive() || state.dialog !== dialog) return;
      dialog.busy = false;
      dialog.error = message(error);
    });
  }

  function closeDialog(state) {
    var dialog = state.dialog;
    if (!dialog || dialog.busy) return Promise.resolve();
    state.dialog = null;
    // The unpacked copy holds credentials; do not leave it lying around.
    return dialog.kind === 'restore' ? dismiss(state, dialog.id) : Promise.resolve();
  }

  // dismiss drops the checked backup with this id. Without one it cancels a
  // restore that waits for the next start, or clears the last result.
  function dismiss(state, id) {
    var alive = guard(state);
    return send(state, 'DELETE', '/restore' + (id ? '?id=' + encodeURIComponent(id) : '')).then(function () {
      if (alive()) return load(state);
    }).catch(report(state, alive, '操作失败：'));
  }

  root.EIOAdminBackup = {
    POLL_MS: POLL_MS, RESTART_WAIT_MS: RESTART_WAIT_MS,
    newState: newState, view: view, refresh: refresh, leave: leave, reset: leave,
    openDrawer: openDrawer, closeDrawer: closeDrawer, save: save, test: test, run: run, loadList: loadList, remove: remove, restoreFrom: restoreFrom,
    upload: upload, openDownload: openDownload, submitDialog: submitDialog, closeDialog: closeDialog,
    dismiss: dismiss, targetName: targetName
  };
})(typeof window !== 'undefined' ? window : globalThis);
