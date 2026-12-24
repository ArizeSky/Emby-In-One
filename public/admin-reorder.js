/* Drag and keyboard ordering of the upstream list.
 *
 * Loaded by admin.html before admin.js; exposes one global, EIOAdminReorder.
 * admin.js only wires methods to it (same pattern as admin-playback.js).
 *
 * Rules:
 *  - a drag only moves pixels (transforms set through the CSSOM, the CSP forbids
 *    style attributes). The list itself changes once, on drop.
 *  - a list that arrives during a drag or a save is held back, so rows never
 *    change places under the pointer.
 *  - one move is saved at a time. The new order shows at once and is put back if
 *    the server refuses it.
 */
(function (root) {
  'use strict';

  var THRESHOLD = 4;
  var EDGE = 56;
  var MAX_STEP = 14;

  // Listeners, timers and DOM nodes of the running drag. Only one can exist.
  var drag = null;

  function newState() { return { saving: false, message: '' }; }

  // boxes: top/height of every row before the drag. offset: how far the row has
  // moved. It takes the place whose resting position is nearest, which also
  // holds for rows of different heights.
  function targetIndex(boxes, from, offset) {
    var own = boxes[from], top = own.top + offset, best = from, nearest = Infinity;
    boxes.forEach(function (box, i) {
      var rest = i <= from ? box.top : box.top + box.height - own.height;
      var distance = Math.abs(rest - top);
      if (distance < nearest) { nearest = distance; best = i; }
    });
    return best;
  }

  function moved(list, from, to) {
    var next = list.slice();
    next.splice(to, 0, next.splice(from, 1)[0]);
    return next;
  }

  // True when the caller must not apply this list now.
  function hold(state, list) {
    if (drag) { drag.pending = { list: list }; return true; }
    return !!(state && state.saving);
  }

  function start(state, event, index, ctx) {
    if (drag || !state || state.saving || !ctx.enabled() || event.button || event.isPrimary === false) return;
    var row = event.currentTarget.closest('li');
    drag = {
      ctx: ctx, state: state, id: ctx.list()[index]?.id, from: index, to: index, row: row, list: row.parentElement,
      scroller: row.closest('main'), pointerId: event.pointerId, startY: event.clientY, y: event.clientY,
      active: false, pending: null, frame: 0
    };
    try { event.currentTarget.setPointerCapture(event.pointerId); } catch (e) { /* the window listeners still work */ }
    root.addEventListener('pointermove', onMove);
    root.addEventListener('pointerup', onUp);
    root.addEventListener('pointercancel', cancel);
    root.addEventListener('blur', cancel);
    root.addEventListener('keydown', onKey, true);
  }

  function activate() {
    drag.active = true;
    drag.rows = Array.prototype.slice.call(drag.list.children);
    drag.scrollTop = drag.scroller.scrollTop;
    drag.boxes = drag.rows.map(function (el) {
      var r = el.getBoundingClientRect();
      return { top: r.top, height: r.height };
    });
    drag.list.classList.add('is-sorting');
    drag.row.classList.add('is-dragged');
    root.document.documentElement.classList.add('is-reordering');
    drag.scroller.addEventListener('scroll', paint);
    drag.frame = root.requestAnimationFrame(autoScroll);
  }

  function onMove(event) {
    if (!drag || event.pointerId !== drag.pointerId) return;
    drag.y = event.clientY;
    if (!drag.active) {
      if (Math.abs(drag.y - drag.startY) <= THRESHOLD) return;
      activate();
    }
    paint();
  }

  function paint() {
    if (!drag || !drag.active) return;
    var boxes = drag.boxes, own = boxes[drag.from], last = boxes[boxes.length - 1];
    var offset = drag.y - drag.startY + drag.scroller.scrollTop - drag.scrollTop;
    // The row stays inside its list.
    offset = Math.max(boxes[0].top - own.top, Math.min(last.top + last.height - own.top - own.height, offset));
    drag.to = targetIndex(boxes, drag.from, offset);
    drag.rows.forEach(function (el, i) {
      var shift = 0;
      if (i === drag.from) shift = offset;
      else if (i > drag.from && i <= drag.to) shift = -own.height;
      else if (i < drag.from && i >= drag.to) shift = own.height;
      el.style.transform = shift ? 'translateY(' + shift + 'px)' : '';
    });
  }

  function autoScroll() {
    if (!drag || !drag.active) return;
    var view = drag.scroller.getBoundingClientRect();
    var over = Math.max(view.top + EDGE - drag.y, 0) * -1 || Math.max(drag.y - view.bottom + EDGE, 0);
    if (over) drag.scroller.scrollTop += Math.max(-MAX_STEP, Math.min(MAX_STEP, over / 4));
    drag.frame = root.requestAnimationFrame(autoScroll);
  }

  function onKey(event) {
    if (event.key !== 'Escape') return;
    event.preventDefault();
    event.stopPropagation();
    cancel();
  }

  // Removes every trace of the drag and returns what it was.
  function finish() {
    var done = drag;
    if (!done) return null;
    drag = null;
    root.removeEventListener('pointermove', onMove);
    root.removeEventListener('pointerup', onUp);
    root.removeEventListener('pointercancel', cancel);
    root.removeEventListener('blur', cancel);
    root.removeEventListener('keydown', onKey, true);
    if (!done.active) return done;
    root.cancelAnimationFrame(done.frame);
    done.scroller.removeEventListener('scroll', paint);
    root.document.documentElement.classList.remove('is-reordering');
    done.list.classList.remove('is-sorting');
    done.row.classList.remove('is-dragged');
    done.rows.forEach(function (el) { el.style.transform = ''; });
    return done;
  }

  function cancel(event) {
    if (drag && event && event.type === 'pointercancel' && event.pointerId !== drag.pointerId) return;
    var done = finish();
    if (done && done.pending) done.ctx.setList(done.pending.list);
  }

  function onUp(event) {
    if (!drag || event.pointerId !== drag.pointerId) return;
    if (!drag.active || drag.to === drag.from) { cancel(); return; }
    var seen = drag.row.getBoundingClientRect().top;
    var done = finish();
    if (!done.ctx.enabled() || !done.id || done.ctx.list()[done.from]?.id !== done.id) {
      if (done.pending) done.ctx.setList(done.pending.list);
      else done.ctx.refresh();
      return;
    }
    move(done.state, done.from, done.to, done.ctx);
    done.ctx.nextTick(function () { settle(done.row, seen); });
  }

  // Let the row glide from where it was dropped to its place.
  function settle(row, seen) {
    if (!row.animate || root.matchMedia('(prefers-reduced-motion: reduce)').matches) return;
    var distance = seen - row.getBoundingClientRect().top;
    if (distance) row.animate([{ transform: 'translateY(' + distance + 'px)' }, { transform: 'none' }], { duration: 160, easing: 'ease-out' });
  }

  // Arrow keys on the handle move the row by one place and keep the focus on it.
  function key(state, event, index, ctx) {
    var step = { ArrowUp: -1, ArrowDown: 1 }[event.key];
    if (!step || event.altKey || event.ctrlKey || event.metaKey) return Promise.resolve(false);
    event.preventDefault();
    if (drag || !ctx.enabled()) return Promise.resolve(false);
    var handle = event.currentTarget;
    var saved = move(state, index, index + step, ctx);
    ctx.nextTick(function () { handle.focus(); });
    return saved;
  }

  async function move(state, from, to, ctx) {
    var before = ctx.list();
    var row = before[from];
    if (state.saving || from === to || !row || !before[to]) return false;
    state.saving = true;
    state.message = '';
    ctx.setList(moved(before, from, to));
    var error = null;
    try {
      var body = { fromIndex: from, toIndex: to, expectedIds: before.map(server => server.id) };
      if (row.id) body.id = row.id;
      await ctx.api('/admin/api/upstream/reorder', { method: 'POST', body: JSON.stringify(body) });
    } catch (e) { error = e; }
    // Signed out meanwhile: the list and this state belong to nobody or to the
    // next session, and reset() has already cleared them.
    if (ctx.stale()) return false;
    state.saving = false;
    if (error) {
      ctx.setList(before);
      state.message = '调序失败，已恢复原来的顺序';
      ctx.alert('排序失败：' + (error.message || '未知错误'));
    } else {
      state.message = (row.name || '服务器') + ' 已移到第 ' + (to + 1) + ' 位';
    }
    // Also after a failure: the server may have applied it, or may hold another list.
    await ctx.refresh();
    return !error;
  }

  function reset(state) {
    finish();
    if (state) { state.saving = false; state.message = ''; }
  }

  root.EIOAdminReorder = {
    newState: newState, targetIndex: targetIndex, moved: moved, hold: hold,
    start: start, key: key, move: move, cancel: cancel, reset: reset
  };
})(typeof window !== 'undefined' ? window : globalThis);
