/* Emby-in-One Web client — reusable Vue components (V1.4.4-rc2).
 *
 * Registered on the app before mount. Components are presentation-only:
 * they never call api()/apiRaw() and never add identity headers. The caller
 * injects data and handles side effects through emitted events.
 */
(function () {
  'use strict';

  const STATE_TEXT = {
    loading: '正在加载…',
    slow: '加载较慢，请稍候…',
    empty: '暂无内容',
    error: '加载失败',
  };

  const EioPosterCard = {
    name: 'EioPosterCard',
    props: {
      item: { type: Object, required: true },
      title: { type: String, default: '' },
      imageSrc: { type: String, default: '' },
      detailHref: { type: String, default: '' },
      showProgress: { type: Boolean, default: false },
      sub: { type: String, default: '' },
      wide: { type: Boolean, default: false },
    },
    emits: ['play'],
    data() { return { failed: false, loaded: false, pressTimer: null, pressStart: null, suppressClick: false }; },
    watch: { imageSrc() { this.failed = false; this.loaded = false; } },
    beforeUnmount() {
      clearTimeout(this.pressTimer);
    },
    computed: {
      displayTitle() { return this.title || String(this.item.Name || ''); },
      initial() { return String(this.displayTitle || '?').trim().charAt(0) || '?'; },
      ratio() {
        const duration = this.item.RunTimeTicks || 0;
        if (!duration) return 0;
        const pos = this.item.UserData && this.item.UserData.PlaybackPositionTicks || 0;
        return Math.max(0, Math.min(1, pos / duration));
      },
      played() { return !!(this.item.UserData && this.item.UserData.Played); },
      showBar() { return this.showProgress && !this.played && this.ratio > 0 && this.ratio < 0.95; },
      placeholderStyle() {
        const id = String(this.item.Id || '');
        let hash = 0;
        for (let index = 0; index < id.length; index += 1) hash = (hash * 31 + id.charCodeAt(index)) >>> 0;
        const hue = hash % 360;
        return { background: `linear-gradient(145deg, hsl(${hue}, 36%, 34%), hsl(${(hue + 48) % 360}, 32%, 19%))` };
      },
    },
    methods: {
      openMenu(x, y) {
        window.EIONav.openPosterMenu({ item: this.item, x, y });
      },
      onPointerDown(event) {
        this.suppressClick = false;
        if (event.pointerType === 'mouse' && event.button !== 0) return;
        if (event.target.closest('.eio-card-play')) return;
        this.cancelPress();
        this.pressStart = { x: event.clientX, y: event.clientY };
        const x = event.clientX;
        const y = event.clientY;
        this.pressTimer = setTimeout(() => {
          this.suppressClick = true;
          this.openMenu(x, y);
        }, 500);
      },
      onPointerMove(event) {
        if (!this.pressStart) return;
        const distance = Math.hypot(event.clientX - this.pressStart.x, event.clientY - this.pressStart.y);
        if (distance > 10) this.cancelPress();
      },
      cancelPress() {
        clearTimeout(this.pressTimer);
        this.pressTimer = null;
        this.pressStart = null;
      },
      onContextMenu(event) {
        this.cancelPress();
        this.suppressClick = true;
        this.openMenu(event.clientX, event.clientY);
      },
      onCardClick() {
        window.EIONav.markPosterSource(this.$el.querySelector('.eio-card-media'));
      },
      onClickCapture(event) {
        if (!this.suppressClick) return;
        // Keyboard and assistive-technology activation (Enter/Space on the
        // focused link) reports detail === 0 and is never the synthetic click
        // that follows a long-press or context menu. Let it through and drop
        // the stale suppression instead of swallowing the keyboard action.
        if (event.detail === 0) {
          this.suppressClick = false;
          return;
        }
        event.preventDefault();
        event.stopPropagation();
        this.suppressClick = false;
      },
    },
    template: `
      <article class="eio-card" :class="{ 'is-wide': wide }"
               @pointerdown="onPointerDown" @pointermove="onPointerMove"
               @pointerup="cancelPress" @pointercancel="cancelPress" @pointerleave="cancelPress"
               @contextmenu.prevent.stop="onContextMenu" @click.capture="onClickCapture">
        <a class="eio-card-link" :href="detailHref" :aria-label="displayTitle" @click="onCardClick"></a>
        <div class="eio-card-media" :class="{ 'is-loading': imageSrc && !failed && !loaded }">
          <img v-if="imageSrc && !failed" :class="{ loaded }" :src="imageSrc" :alt="displayTitle" loading="lazy" decoding="async" @load="loaded = true" @error="failed = true">
          <div v-else class="eio-card-placeholder" :style="placeholderStyle">
            <span class="eio-card-placeholder-initial">{{ initial }}</span>
            <span class="eio-card-placeholder-title">{{ displayTitle }}</span>
          </div>
          <div v-if="showBar" class="eio-card-progress" aria-hidden="true"><i :style="{ width: (ratio * 100) + '%' }"></i></div>
          <span v-if="played" class="eio-card-played">&#10003;</span>
          <button class="eio-card-play" type="button" :aria-label="'播放 ' + displayTitle" @click="$emit('play', item)">
            <svg viewBox="0 0 24 24" width="18" height="18" fill="currentColor" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg>
          </button>
        </div>
        <div class="eio-card-body">
          <div class="eio-card-title" :title="displayTitle">{{ displayTitle }}</div>
          <div v-if="sub" class="eio-card-sub">{{ sub }}</div>
          <div v-else-if="item.ProductionYear" class="eio-card-sub">{{ item.ProductionYear }}</div>
        </div>
      </article>`,
  };

  const EioOverviewText = {
    name: 'EioOverviewText',
    props: { text: { type: String, default: '' } },
    data() { return { expanded: false, overflow: false }; },
    watch: {
      text() {
        this.expanded = false;
        this.$nextTick(this.measure);
      },
    },
    mounted() {
      this.$nextTick(this.measure);
      window.addEventListener('resize', this.measure);
    },
    beforeUnmount() {
      window.removeEventListener('resize', this.measure);
    },
    methods: {
      measure() {
        if (this.expanded || !this.$refs.text) return;
        this.overflow = this.$refs.text.scrollHeight > this.$refs.text.clientHeight + 1;
      },
    },
    template: `
      <div class="eio-overview">
        <p ref="text" class="eio-detail-overview" :class="{ clamped: !expanded }">{{ text }}</p>
        <button v-if="overflow" type="button" class="eio-link-more"
                :aria-expanded="expanded ? 'true' : 'false'" @click="expanded = !expanded">
          {{ expanded ? '收起' : '展开' }}
        </button>
      </div>`,
  };

  const EioStateBlock = {
    name: 'EioStateBlock',
    props: {
      state: { type: String, default: 'loading' },
      message: { type: String, default: '' },
      actionLabel: { type: String, default: '' },
    },
    emits: ['retry'],
    computed: {
      text() { return this.message || STATE_TEXT[this.state] || ''; },
      isError() { return this.state === 'error'; },
      isBusy() { return this.state === 'loading' || this.state === 'slow'; },
    },
    template: `
      <div class="eio-state" :class="{ error: isError }">
        <div v-if="isBusy" class="eio-spinner"></div>
        <div class="eio-state-msg">{{ text }}</div>
        <div v-if="isError" class="eio-state-error-actions">
          <button class="eio-btn eio-btn-primary" type="button" @click="$emit('retry')">{{ actionLabel || '重试' }}</button>
          <slot name="actions"></slot>
        </div>
        <button v-else-if="actionLabel" class="eio-btn eio-btn-sm" type="button" @click="$emit('retry')">{{ actionLabel }}</button>
      </div>`,
  };

  const EioToastStack = {
    name: 'EioToastStack',
    props: { items: { type: Array, default: () => [] } },
    emits: ['dismiss', 'hold', 'release'],
    template: `
      <div class="eio-toasts" role="region" aria-label="通知">
        <div v-for="item in items" :key="item.id" class="eio-toast" :class="item.kind"
             :role="item.kind === 'error' ? 'alert' : 'status'" aria-atomic="true"
             @mouseenter="$emit('hold', item.id)" @mouseleave="$emit('release', item.id)"
             @focusin="$emit('hold', item.id)" @focusout="$emit('release', item.id)">
          <span class="eio-toast-msg">{{ item.message }}</span>
          <button class="eio-toast-close" type="button" aria-label="关闭通知" @click="$emit('dismiss', item.id)">&#10005;</button>
        </div>
      </div>`,
  };

  const EioTrackMenu = {
    name: 'EioTrackMenu',
    props: {
      label: { type: String, default: '' },
      options: { type: Array, default: () => [] },
      value: { type: [String, Number], default: null },
      disabled: { type: Boolean, default: false },
      open: { type: Boolean, default: false },
      menuId: { type: String, default: '' },
    },
    emits: ['toggle', 'select', 'close'],
    template: `
      <div class="eio-menu-btn">
        <button type="button" class="eio-play-btn eio-play-text-btn" :aria-label="label"
                :aria-expanded="open ? 'true' : 'false'" :aria-controls="menuId"
                :disabled="disabled" @click="$emit('toggle')">
          <slot name="trigger">{{ label }}</slot>
        </button>
        <div v-if="open" class="eio-menu" :id="menuId" role="menu" @keydown.esc="$emit('close')">
          <button v-for="opt in options" :key="opt.value" type="button" role="menuitemradio"
                  :aria-checked="opt.value === value ? 'true' : 'false'"
                  class="eio-menu-item" :class="{ selected: opt.value === value }"
                  :title="opt.label" @click="$emit('select', opt.value)">
            <span class="eio-menu-check" aria-hidden="true">{{ opt.value === value ? '\\u2713' : '' }}</span>
            <span class="eio-menu-label">{{ opt.label }}</span>
            <span v-if="opt.meta" class="eio-muted">{{ opt.meta }}</span>
          </button>
        </div>
      </div>`,
  };

  const EioScrollRow = {
    name: 'EioScrollRow',
    props: {
      watchKey: { type: [Number, String], default: 0 },
      rowClass: { type: String, default: 'eio-grid eio-row-scroll' },
    },
    data() {
      return { canLeft: false, canRight: false, hasOverflow: false, rafId: 0 };
    },
    watch: {
      watchKey() { this.scheduleMeasure(); },
    },
    mounted() {
      this.scrollerEl = this.$refs.scroller || null;
      if (this.scrollerEl) this.scrollerEl.addEventListener('scroll', this.onScroll, { passive: true });
      if (typeof window !== 'undefined') window.addEventListener('resize', this.scheduleMeasure, { passive: true });
      if (typeof window !== 'undefined' && typeof window.ResizeObserver === 'function' && this.scrollerEl) {
        this.resizeObserver = new window.ResizeObserver(() => this.scheduleMeasure());
        this.resizeObserver.observe(this.scrollerEl);
      }
      this.$nextTick(() => this.measure());
    },
    beforeUnmount() {
      if (this.rafId && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(this.rafId);
      if (this.resizeObserver) { this.resizeObserver.disconnect(); this.resizeObserver = null; }
      if (this.scrollerEl) {
        this.scrollerEl.removeEventListener('scroll', this.onScroll);
        this.scrollerEl = null;
      }
      if (typeof window !== 'undefined') window.removeEventListener('resize', this.scheduleMeasure);
    },
    methods: {
      scheduleMeasure() {
        if (this.rafId) return;
        if (typeof requestAnimationFrame !== 'function') { this.measure(); return; }
        this.rafId = requestAnimationFrame(() => { this.rafId = 0; this.measure(); });
      },
      onScroll() { this.scheduleMeasure(); },
      measure() {
        const el = this.$refs.scroller;
        if (!el) { this.canLeft = false; this.canRight = false; this.hasOverflow = false; return; }
        const max = Math.max(0, (Number(el.scrollWidth) || 0) - (Number(el.clientWidth) || 0));
        const left = Math.max(0, Number(el.scrollLeft) || 0);
        this.hasOverflow = max > 4;
        this.canLeft = left > 4;
        this.canRight = max - left > 4;
      },
      pageBy(dir) {
        const el = this.$refs.scroller;
        if (!el) return;
        const amount = Math.max(200, Math.round((Number(el.clientWidth) || 0) * 0.9));
        const reduced = typeof window !== 'undefined' && typeof window.matchMedia === 'function'
          && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
        const delta = dir < 0 ? -amount : amount;
        if (typeof el.scrollBy === 'function') el.scrollBy({ left: delta, behavior: reduced ? 'auto' : 'smooth' });
        else el.scrollLeft = (Number(el.scrollLeft) || 0) + delta;
        this.scheduleMeasure();
      },
    },
    template: `
      <div class="eio-scroll-viewport">
        <button v-show="hasOverflow" type="button" class="eio-scroll-nav eio-scroll-nav-left"
                :disabled="!canLeft" aria-label="向左滚动" @click="pageBy(-1)">
          <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor"
               stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <polyline points="15 18 9 12 15 6"/>
          </svg>
        </button>
        <div ref="scroller" :class="rowClass"><slot></slot></div>
        <button v-show="hasOverflow" type="button" class="eio-scroll-nav eio-scroll-nav-right"
                :disabled="!canRight" aria-label="向右滚动" @click="pageBy(1)">
          <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor"
               stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <polyline points="9 18 15 12 9 6"/>
          </svg>
        </button>
      </div>`,
  };

  window.EIOComponents = {
    register(app) {
      if (!app || typeof app.component !== 'function') return;
      app.component('EioPosterCard', EioPosterCard);
      app.component('EioOverviewText', EioOverviewText);
      app.component('EioStateBlock', EioStateBlock);
      app.component('EioToastStack', EioToastStack);
      app.component('EioTrackMenu', EioTrackMenu);
      app.component('EioScrollRow', EioScrollRow);
    },
  };
})();
