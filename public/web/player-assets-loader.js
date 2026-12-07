/* Classic scripts: ownership chunks must register before AVPlayer starts. */
(function (root) {
  'use strict';

  const base = '/web/vendor/web/';
  const chunks = [
    'shared-media-ownership.js?v=eio-structure-2',
    'shared-media-domain.js?v=eio-native-clock-2',
    'owned-media-resources.js?v=eio-structure-2',
    'shared-media-release-registry.js?v=eio-structure-2',
    'media-resource-handles.js?v=eio-handles-1',
    'codecpar-leases.js?v=eio-pull-lifetime-1',
    'mse-packet-ownership.js?v=eio-pull-lifetime-1',
    'native-playback-clock.js?v=eio-native-clock-1',
    'native-playback-clock-source.js?v=eio-native-clock-1',
    'payload-transfer.js?v=eio-payload-transfer-1',
    'mux-producers.js?v=eio-mux-producers-1',
    'mux-producer-lifecycle.js?v=eio-plan-reason-1',
    'mse-pull-lifetime.js?v=eio-pull-lifetime-1',
    'hls-http-retry.js?v=eio-hls-retry-1',
  ];
  const scripts = new Map();
  let libmedia;

  function loadScript(path, ready) {
    if (scripts.has(path)) return scripts.get(path);
    const script = document.createElement('script');
    script.src = base + path;
    script.async = false; // Fetch together, execute in insertion order.
    const pending = new Promise((resolve, reject) => {
      const fail = () => {
        scripts.delete(path);
        script.remove();
        reject(new Error('播放资源加载失败：' + path));
      };
      script.onload = () => { if (!ready || ready()) resolve(); else fail(); };
      script.onerror = fail;
    });
    scripts.set(path, pending);
    document.head.append(script);
    return pending;
  }

  root.EIOPlayerAssets = {
    libmedia() {
      if (typeof root.AVPlayer === 'function') return Promise.resolve();
      return libmedia ||= Promise.all(chunks.map(path => loadScript('libmedia/' + path)))
        .then(() => loadScript('libmedia/avplayer.js?v=eio-hls-retry-1', () => typeof root.AVPlayer === 'function'))
        .catch(error => { libmedia = null; throw error; });
    },
    ass() {
      if (typeof root.JASSUB === 'function') return Promise.resolve();
      return loadScript('jassub.umd.js?v=v1.4.4-rc7', () => typeof root.JASSUB === 'function');
    },
  };
})(window);
