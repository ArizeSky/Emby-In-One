/* Emby-in-One Web client — artwork helpers (S3).
 *
 * Pure helpers: a Logo URL fallback chain and a small ambient-colour sampler
 * for image-backed surfaces. No Vue, no network state, no DOM at load time.
 */
(function () {
  'use strict';

  const SAMPLE_SIZE = 32;
  const CACHE_LIMIT = 64;
  const cache = new Map();

  function logoUrl(item, apiKey, width = 600) {
    let id = item.Id;
    let tag = item.ImageTags && item.ImageTags.Logo;
    if (!tag && item.ParentLogoItemId && item.ParentLogoImageTag) {
      id = item.ParentLogoItemId;
      tag = item.ParentLogoImageTag;
    }
    if (!tag) return '';
    return `/Items/${encodeURIComponent(id)}/Images/Logo?tag=${encodeURIComponent(tag)}&maxWidth=${encodeURIComponent(width)}&quality=90&api_key=${apiKey}`;
  }

  // Landscape (16:9) art for Continue-Watching cards: an episode's series parent
  // art wins, then the item's own thumb/backdrop, then its primary still.
  function landscapeUrl(item, apiKey, width = 480) {
    let id = item.Id;
    let path = 'Primary';
    let tag = item.ImageTags?.Primary || item.PrimaryImageTag;
    if (item.ParentThumbItemId && item.ParentThumbImageTag) {
      id = item.ParentThumbItemId;
      path = 'Thumb';
      tag = item.ParentThumbImageTag;
    } else if (item.ParentBackdropItemId && item.ParentBackdropImageTags?.length) {
      id = item.ParentBackdropItemId;
      path = 'Backdrop/0';
      tag = item.ParentBackdropImageTags[0];
    } else if (item.ImageTags?.Thumb) {
      path = 'Thumb';
      tag = item.ImageTags.Thumb;
    } else if (item.BackdropImageTags?.length) {
      path = 'Backdrop/0';
      tag = item.BackdropImageTags[0];
    }
    if (!tag) return '';
    return `/Items/${encodeURIComponent(id)}/Images/${path}?tag=${encodeURIComponent(tag)}&maxWidth=${encodeURIComponent(width)}&quality=85&api_key=${apiKey}`;
  }

  function linear(channel) {
    const value = channel / 255;
    return value <= 0.04045 ? value / 12.92 : Math.pow((value + 0.055) / 1.055, 2.4);
  }

  // sRGB -> OKLab -> OKLCH (Björn Ottosson's matrices).
  function toOklch(red, green, blue) {
    const r = linear(red);
    const g = linear(green);
    const b = linear(blue);
    const l = 0.4122214708 * r + 0.5363325363 * g + 0.0514459929 * b;
    const m = 0.2119034982 * r + 0.6806995451 * g + 0.1073969566 * b;
    const s = 0.0883024619 * r + 0.2817188376 * g + 0.6299787005 * b;
    const lRoot = Math.cbrt(l);
    const mRoot = Math.cbrt(m);
    const sRoot = Math.cbrt(s);
    const lightness = 0.2104542553 * lRoot + 0.793617785 * mRoot - 0.0040720468 * sRoot;
    const a = 1.9779984951 * lRoot - 2.428592205 * mRoot + 0.4505937099 * sRoot;
    const bAxis = 0.0259040371 * lRoot + 0.7827717662 * mRoot - 0.808675766 * sRoot;
    const chroma = Math.hypot(a, bAxis);
    let hue = Math.atan2(bAxis, a) * 180 / Math.PI;
    if (hue < 0) hue += 360;
    return { lightness, chroma, hue };
  }

  function ambientFromImage(img) {
    const key = img.currentSrc || img.src;
    if (cache.has(key)) return cache.get(key);

    let data;
    try {
      const canvas = document.createElement('canvas');
      canvas.width = SAMPLE_SIZE;
      canvas.height = SAMPLE_SIZE;
      const context = canvas.getContext('2d');
      context.drawImage(img, 0, 0, SAMPLE_SIZE, SAMPLE_SIZE);
      data = context.getImageData(0, 0, SAMPLE_SIZE, SAMPLE_SIZE).data;
    } catch (error) {
      cache.set(key, '');
      return '';
    }

    let red = 0;
    let green = 0;
    let blue = 0;
    let weight = 0;
    for (let index = 0; index < data.length; index += 4) {
      if (data[index + 3] < 128) continue;
      const r = data[index];
      const g = data[index + 1];
      const b = data[index + 2];
      const luma = (0.2126 * r + 0.7152 * g + 0.0722 * b) / 255;
      if (luma < 0.12 || luma > 0.92) continue;
      const max = Math.max(r, g, b);
      const min = Math.min(r, g, b);
      const saturation = max === 0 ? 0 : (max - min) / max;
      if (saturation <= 0) continue;
      red += r * saturation;
      green += g * saturation;
      blue += b * saturation;
      weight += saturation;
    }

    if (!weight) {
      cache.set(key, '');
      return '';
    }

    const sampled = toOklch(red / weight, green / weight, blue / weight);
    const lightness = Math.min(0.65, Math.max(0.45, sampled.lightness));
    const chroma = Math.min(0.14, sampled.chroma);
    const hue = Number.isFinite(sampled.hue) ? sampled.hue : 0;
    const color = `oklch(${lightness.toFixed(3)} ${chroma.toFixed(3)} ${hue.toFixed(1)})`;

    if (cache.size >= CACHE_LIMIT) cache.delete(cache.keys().next().value);
    cache.set(key, color);
    return color;
  }

  window.EIOArtwork = { logoUrl, landscapeUrl, ambientFromImage };
})();
