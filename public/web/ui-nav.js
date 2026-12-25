/* Emby-in-One Web client — navigation extras (S5).
 *
 * View Transitions glue, the mobile bottom tab bar, and the poster context
 * menu. All state lives here; app.js only binds the existing actions.
 */
(function () {
  'use strict';

  const { reactive, nextTick } = window.Vue;
  const menuState = reactive({ open: false, x: 0, y: 0, item: null });
  let actions = null;
  let posterSource = null;

  function bindPosterMenu(next) {
    actions = next;
  }

  function openPosterMenu(payload) {
    menuState.item = payload.item;
    menuState.x = payload.x;
    menuState.y = payload.y;
    menuState.open = true;
  }

  function closePosterMenu() {
    menuState.open = false;
    menuState.item = null;
  }

  function markPosterSource(element) {
    posterSource = element || null;
  }

  function withTransition(update) {
    const supported = typeof document.startViewTransition === 'function'
      && !window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    if (!supported) {
      posterSource = null;
      update();
      return;
    }
    const source = posterSource;
    posterSource = null;
    if (source) source.style.viewTransitionName = 'eio-poster';
    document.body.classList.add('eio-vt');
    const transition = document.startViewTransition(async () => {
      update();
      await nextTick();
    });
    transition.finished.finally(() => {
      document.body.classList.remove('eio-vt');
      if (source) source.style.viewTransitionName = '';
    });
  }

  const EioContextMenu = {
    name: 'EioContextMenu',
    data() {
      return { menu: menuState, left: 0, top: 0 };
    },
    computed: {
      favoriteLabel() {
        const favorite = !!(menuState.item && menuState.item.UserData && menuState.item.UserData.IsFavorite);
        return favorite ? '取消收藏' : '加入收藏';
      },
    },
    watch: {
      'menu.open'(open) {
        if (!open) return;
        this.left = menuState.x;
        this.top = menuState.y;
        nextTick(() => {
          this.place();
          this.move(1);
        });
      },
    },
    mounted() {
      window.addEventListener('keydown', this.onKeydown);
      window.addEventListener('resize', this.place);
    },
    beforeUnmount() {
      window.removeEventListener('keydown', this.onKeydown);
      window.removeEventListener('resize', this.place);
    },
    methods: {
      place() {
        const element = this.$refs.menu;
        if (!element) return;
        const pad = 10;
        this.left = Math.max(pad, Math.min(menuState.x, window.innerWidth - element.offsetWidth - pad));
        this.top = Math.max(pad, Math.min(menuState.y, window.innerHeight - element.offsetHeight - pad));
      },
      move(step) {
        const items = this.$refs.menu ? Array.from(this.$refs.menu.querySelectorAll('[role="menuitem"]')) : [];
        if (!items.length) return;
        const index = items.indexOf(document.activeElement);
        items[(index + step + items.length) % items.length].focus();
      },
      onKeydown(event) {
        if (menuState.open && event.key === 'Escape') closePosterMenu();
      },
      close() {
        closePosterMenu();
      },
      run(kind) {
        const item = menuState.item;
        const remove = !!(item.UserData && item.UserData.IsFavorite);
        closePosterMenu();
        if (kind === 'favorite') actions.favorite(item, remove);
        else if (kind === 'detail') actions.open(item.Id);
        else actions.play(item);
      },
    },
    template: `
      <div v-if="menu.open" class="eio-menu-scrim" @pointerdown.self="close" @contextmenu.prevent>
        <div ref="menu" class="eio-context-menu" role="menu" aria-label="卡片菜单"
             :style="{ left: left + 'px', top: top + 'px' }"
             @keydown.down.prevent="move(1)" @keydown.up.prevent="move(-1)">
          <button type="button" role="menuitem" class="eio-context-menu-item" @click="run('play')">播放</button>
          <button type="button" role="menuitem" class="eio-context-menu-item" @click="run('detail')">查看详情</button>
          <button type="button" role="menuitem" class="eio-context-menu-item" @click="run('favorite')">{{ favoriteLabel }}</button>
        </div>
      </div>`,
  };

  const EioMobileTabbar = {
    name: 'EioMobileTabbar',
    props: {
      pages: { type: Array, default: () => [] },
      active: { type: String, default: '' },
    },
    emits: ['navigate'],
    computed: {
      items() { return this.pages.slice(0, 5); },
      hidden() { return this.active === 'player'; },
    },
    watch: {
      items() { this.refreshIcons(); },
    },
    mounted() {
      this.refreshIcons();
    },
    methods: {
      refreshIcons() {
        nextTick(() => { if (window.lucide) window.lucide.createIcons(); });
      },
    },
    template: `
      <nav v-if="!hidden && items.length" class="eio-mobile-tabbar" aria-label="底部导航">
        <button v-for="page in items" :key="page.id" type="button" class="eio-mobile-tab"
                :class="{ active: active === page.id }" :aria-current="active === page.id ? 'page' : null"
                @click="$emit('navigate', page.id)">
          <i :data-lucide="page.icon" class="eio-mobile-tab-icon"></i><span>{{ page.label }}</span>
        </button>
      </nav>`,
  };

  function register(app) {
    app.component('EioContextMenu', EioContextMenu);
    app.component('EioMobileTabbar', EioMobileTabbar);
  }

  window.EIONav = {
    bindPosterMenu,
    openPosterMenu,
    closePosterMenu,
    markPosterSource,
    withTransition,
    register,
  };
})();
