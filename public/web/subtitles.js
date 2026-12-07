/* Subtitle overlays shared by native video and libmedia. */
(function () {
  'use strict';
  const PGS = {
    PDS: 0x14, ODS: 0x15, PCS: 0x16, WDS: 0x17, END: 0x80,
  };

  const MAX_WORKING_BYTES = 160 * 1024 * 1024;
  const MAX_RENDER_WORK = 32 * 1024 * 1024;
  const LITTLE_ENDIAN = new Uint8Array(new Uint32Array([1]).buffer)[0] === 1;

  function clampByte(value) { return Math.max(0, Math.min(255, value)); }

  class PGSRenderer {
    constructor(canvas) {
      this.canvas = canvas;
      this.ctx = canvas.getContext('2d');
      this.displaySets = new Map();
      this.currentDS = null;
      this.palettes = new Map();
      this.objects = new Map();
      this.fragments = new Map();
      this.retainedBytes = 0;
    }

    async load(url, signal) {
      const res = await fetch(url, { signal });
      if (!res.ok) throw new Error('PGS fetch failed');
      // Enforce the shared streaming budget for unknown or missing lengths.
      if (typeof window.EIOReadLimited !== 'function') throw new Error('字幕加载器不可用');
      const limit = window.EIO_SUBTITLE_LIMITS?.pgs || 64 * 1024 * 1024;
      const data = await window.EIOReadLimited(res, limit, { mode: 'bytes', signal });
      try { await this._parse(data, signal); }
      catch (error) { this.destroy(); throw error; }
    }

    _reserve(bytes) {
      // Cumulative charge for the track, including abandoned fragments and
      // superseded display sets. Both the input and these allocations can
      // coexist during parsing.
      this.retainedBytes += bytes;
      if (this.retainedBytes + this.inputBytes > MAX_WORKING_BYTES) throw this._budgetError();
    }

    _budgetError() {
      return new Error('PGS 字幕超过工作集上限');
    }

    async _parse(data, signal) {
      this.inputBytes = data.byteLength;
      let off = 0;
      let ds = null;
      let blockEnd = 0;
      let segments = 0;
      const checkCancelled = () => {
        if (this.destroyed || signal?.aborted) throw new DOMException('Subtitle cancelled', 'AbortError');
      };
      checkCancelled();
      while (off <= data.length - 13) {
        if (off >= blockEnd || segments >= 512) {
          if (off) {
            await new Promise(resolve => setTimeout(resolve, 0));
            checkCancelled();
          }
          blockEnd = off + 256 * 1024;
          segments = 0;
        }
        if (data[off] !== 0x50 || data[off + 1] !== 0x47) { off++; continue; }
        segments++;
        const pts = ((data[off + 2] << 24) | (data[off + 3] << 16) | (data[off + 4] << 8) | data[off + 5]) >>> 0;
        const type = data[off + 10];
        const size = (data[off + 11] << 8) | data[off + 12];
        if (off + 13 + size > data.length) throw new Error('Truncated PGS segment');
        const body = data.subarray(off + 13, off + 13 + size);
        const ptsSec = pts / 90000;

        switch (type) {
          case PGS.PCS: {
            const pcs = this._parsePCS(body);
            if (pcs.state === 0x80) { this.palettes.clear(); this.objects.clear(); this.fragments.clear(); }
            this._reserve(160 + 128 * pcs.objects.length);
            ds = { pcs, palette: null, ods: null, end: false };
            this.displaySets.set(ptsSec, ds);
            break;
          }
          case PGS.WDS:
            if (ds && (!body.length || body.length < 1 + body[0] * 9)) throw new Error('Truncated PGS window');
            break;
          case PGS.PDS: this._parsePDS(body); break;
          case PGS.ODS: {
            const object = this._parseODS(body);
            if (object) this.objects.set(object.objId, object);
            break;
          }
          case PGS.END:
            if (ds) {
              ds.palette = this.palettes.get(ds.pcs.paletteId) || this.palettes.values().next().value;
              ds.ods = ds.pcs.objects.map(object => this.objects.get(object.objId));
              ds.end = true;
              ds = null;
            }
            break;
        }
        off += 13 + size;
      }
      this.sortedPts = [...this.displaySets.keys()].sort((a, b) => a - b);
      this.inputBytes = 0;
      this.fragments.clear();
      this.palettes.clear();
      this.objects.clear();
    }

    _parsePCS(d) {
      if (d.length < 11) throw new Error('Truncated PGS composition');
      let off = 0;
      const width = (d[off] << 8) | d[off + 1]; off += 2;
      const height = (d[off] << 8) | d[off + 1]; off += 2;
      off += 1; // frame rate
      off += 2; // composition number
      const state = d[off]; off += 1;
      const paletteUpdate = d[off] & 0x80; off += 1;
      const paletteId = d[off]; off += 1;
      const numObjects = d[off]; off += 1;
      const objects = [];
      if (!width || !height || width * height > 16777216) throw new Error('Invalid PGS composition size');
      for (let i = 0; i < numObjects; i++) {
        if (off + 8 > d.length) throw new Error('Truncated PGS composition object');
        const objId = (d[off] << 8) | d[off + 1]; off += 2;
        const winId = d[off]; off += 1;
        const cropped = d[off] & 0x80; off += 1;
        const x = (d[off] << 8) | d[off + 1]; off += 2;
        const y = (d[off] << 8) | d[off + 1]; off += 2;
        let crop = null;
        if (cropped) {
          if (off + 8 > d.length) throw new Error('Truncated PGS crop');
          crop = {
            x: (d[off] << 8) | d[off + 1],
            y: (d[off + 2] << 8) | d[off + 3],
            w: (d[off + 4] << 8) | d[off + 5],
            h: (d[off + 6] << 8) | d[off + 7],
          };
          off += 8;
        }
        objects.push({ objId, winId, x, y, crop });
      }
      return { width, height, state, paletteId, objects };
    }

    _parsePDS(d) {
      if (d.length < 2 || (d.length - 2) % 5) throw new Error('Truncated PGS palette');
      this._reserve(1152);
      const id = d[0];
      const palette = this.palettes.get(id)?.slice() || new Uint32Array(256);
      for (let off = 2; off < d.length; off += 5) {
        const c = d[off + 1] - 16, e = d[off + 2] - 128, b = d[off + 3] - 128;
        const red = clampByte((298 * c + 409 * e + 128) >> 8);
        const green = clampByte((298 * c - 100 * b - 208 * e + 128) >> 8);
        const blue = clampByte((298 * c + 516 * b + 128) >> 8);
        const alpha = d[off + 4];
        palette[d[off]] = LITTLE_ENDIAN
          ? red | green << 8 | blue << 16 | alpha << 24
          : red << 24 | green << 16 | blue << 8 | alpha;
      }
      this.palettes.set(id, palette);
    }

    _parseODS(d) {
      if (d.length < 4) throw new Error('Truncated PGS object');
      const objId = (d[0] << 8) | d[1];
      const flags = d[3];
      let offset = 4;
      if (flags & 0x80) {
        if (d.length < 11) throw new Error('Truncated PGS object header');
        const length = ((d[4] << 16) | (d[5] << 8) | d[6]) - 4;
        const width = (d[7] << 8) | d[8];
        const height = (d[9] << 8) | d[10];
        if (length < 0 || !width || !height || width * height > 16777216) throw new Error('Invalid PGS object size');
        this._reserve(length + 128);
        this.fragments.set(objId, { width, height, data: new Uint8Array(length), offset: 0 });
        offset = 11;
      }
      const fragment = this.fragments.get(objId);
      if (!fragment || fragment.offset + d.length - offset > fragment.data.length) throw new Error('Invalid PGS object fragment');
      fragment.data.set(d.subarray(offset), fragment.offset);
      fragment.offset += d.length - offset;
      if (!(flags & 0x40)) return null;
      if (fragment.offset !== fragment.data.length) throw new Error('Incomplete PGS object');
      this.fragments.delete(objId);
      return { objId, width: fragment.width, height: fragment.height, rle: fragment.data };
    }

    _decodeRLE(data, width, height) {
      const pixels = new Uint8Array(width * height);
      let x = 0, y = 0, off = 0;
      while (off < data.length && y < height) {
        const b = data[off];
        if (b === 0) {
          if (off + 2 > data.length) throw new Error('Truncated PGS run');
          const next = data[off + 1];
          const bytes = next < 0x40 ? 2 : next < 0xC0 ? 3 : 4;
          if (off + bytes > data.length) throw new Error('Truncated PGS run');
          if (next === 0) { x = 0; y++; off += 2; }
          else {
            const count = next & 0x40 ? ((next & 0x3f) << 8) | data[off + 2] : next & 0x3f;
            if (next & 0x80) {
              const end = Math.min(x + count, width);
              if (x < end) pixels.fill(data[off + bytes - 1], y * width + x, y * width + end);
              x = end;
            } else x += count;
            off += bytes;
          }
        } else {
          if (x < width) pixels[y * width + x++] = b;
          off++;
        }
      }
      return pixels;
    }

    _renderDS(ds) {
      if (!ds.pcs.objects.length || !ds.palette || !ds.ods.some(Boolean)) return null;
      const { pcs } = ds;
      const decoded = new Map();
      let decodedBytes = 0;
      let drawPixels = 0;
      let rleBytes = 0;
      for (const [index, obj] of pcs.objects.entries()) {
        const ods = ds.ods[index];
        if (!ods) continue;
        if (!decoded.has(ods)) {
          decodedBytes += ods.width * ods.height;
          rleBytes += ods.rle.length;
          decoded.set(ods, null);
        }
        drawPixels += Math.min(obj.crop?.w ?? ods.width, pcs.width) *
          Math.min(obj.crop?.h ?? ods.height, pcs.height);
      }
      const compositionBytes = pcs.width * pcs.height * 8; // Canvas and ImageData.
      const surfaceBytes = this.canvas.width * this.canvas.height * 4;
      if (this.retainedBytes + compositionBytes + surfaceBytes + decodedBytes > MAX_WORKING_BYTES ||
          rleBytes + decodedBytes > MAX_RENDER_WORK || drawPixels > MAX_RENDER_WORK) throw this._budgetError();

      if (!this._offscreen || this._offscreen.width !== pcs.width || this._offscreen.height !== pcs.height) {
        this._imgData = this._rgba = null;
        if (this._offscreen) this._offscreen.width = this._offscreen.height = 0;
        const offscreen = document.createElement('canvas');
        offscreen.width = 0;
        offscreen.height = pcs.height;
        offscreen.width = pcs.width;
        this._offscreen = offscreen;
      }
      const octx = this._offscreen.getContext('2d');
      if (!this._imgData) {
        this._imgData = octx.createImageData(pcs.width, pcs.height);
        const data = this._imgData.data;
        this._rgba = new Uint32Array(data.buffer, data.byteOffset, data.byteLength / 4);
      }
      this._rgba.fill(0);

      for (const [index, obj] of pcs.objects.entries()) {
        const ods = ds.ods[index];
        if (!ods) continue;
        let pixels = decoded.get(ods);
        if (!pixels) {
          pixels = this._decodeRLE(ods.rle, ods.width, ods.height);
          decoded.set(ods, pixels);
        }
        const sx = obj.crop?.x ?? 0;
        const sy = obj.crop?.y ?? 0;
        const width = Math.min(obj.crop?.w ?? ods.width, ods.width - sx, pcs.width - obj.x);
        const height = Math.min(obj.crop?.h ?? ods.height, ods.height - sy, pcs.height - obj.y);
        for (let row = 0; row < height; row++) {
          const source = (sy + row) * ods.width + sx;
          const target = (obj.y + row) * pcs.width + obj.x;
          for (let col = 0; col < width; col++) this._rgba[target + col] = ds.palette[pixels[source + col]];
        }
      }
      octx.putImageData(this._imgData, 0, 0);
      return this._offscreen;
    }

    invalidateSize() { this.dpr = null; }

    _resizeIfNeeded() {
      const dpr = window.devicePixelRatio || 1;
      if (this.dpr === dpr) return;
      const width = Math.round(this.canvas.clientWidth * dpr);
      const height = Math.round(this.canvas.clientHeight * dpr);
      if (this.canvas.width !== width || this.canvas.height !== height) {
        const compositionBytes = this._offscreen ? this._offscreen.width * this._offscreen.height * 8 : 0;
        if (this.retainedBytes + compositionBytes + width * height * 4 > MAX_WORKING_BYTES) throw this._budgetError();
        // Clear first so changing both dimensions cannot allocate a larger
        // intermediate canvas than the new dimensions require.
        this.canvas.width = 0;
        this.canvas.height = height;
        this.canvas.width = width;
        this.currentDS = null;
      }
      this.dpr = dpr;
    }

    render(time) {
      const points = this.sortedPts;
      if (!points?.length) return;
      this._resizeIfNeeded();
      let low = 0, high = points.length;
      while (low < high) {
        const mid = (low + high) >>> 1;
        if (points[mid] <= time) low = mid + 1;
        else high = mid;
      }
      const activePts = low ? points[low - 1] : null;
      if (this.currentDS === activePts) return;
      if (activePts === null) {
        this.ctx.clearRect(0, 0, this.canvas.width, this.canvas.height);
        this.currentDS = null;
        return;
      }
      const ds = this.displaySets.get(activePts);
      if (!ds || !ds.end) return;
      if (this.composedDS !== ds) {
        this.composed = this._renderDS(ds);
        this.composedDS = ds;
      }
      const rendered = this.composed;
      this.ctx.clearRect(0, 0, this.canvas.width, this.canvas.height);
      if (rendered) {
        // Scale to canvas size
        const scale = Math.min(this.canvas.width / rendered.width, this.canvas.height / rendered.height);
        const width = rendered.width * scale, height = rendered.height * scale;
        this.ctx.drawImage(rendered, (this.canvas.width - width) / 2, (this.canvas.height - height) / 2, width, height);
      }
      this.currentDS = activePts;
    }

    destroy() {
      this.destroyed = true;
      this.retainedBytes = this.inputBytes = 0;
      this.sortedPts = null;
      this.displaySets.clear();
      this.palettes.clear();
      this.objects.clear();
      this.fragments.clear();
      this.currentDS = null;
      if (this._offscreen) this._offscreen.width = this._offscreen.height = 0;
      this.composedDS = this.composed = this._offscreen = this._imgData = this._rgba = null;
      this.canvas.width = this.canvas.height = 0;
    }
  }


  window.EIOPGSRenderer = PGSRenderer;
})();

