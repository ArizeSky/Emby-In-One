"use strict";
(self.webpackChunkAVPlayer=self.webpackChunkAVPlayer||[]).push([[90216],{
90216:(module,exports,__webpack_require__)=>{
'use strict';

/*
 * H.264/HEVC Annex B support for the strict dual cache.
 *
 * MPEG-TS carries start-code delimited NAL units. The TS demuxer turns each
 * access unit into the length-prefixed form while it copies the payload into
 * native memory, so the admission asks for the exact converted size and no
 * second buffer exists. Everything downstream then sees MP4-shaped packets.
 */
const H264 = 27, HEVC = 173;
const MAX_SET_BYTES = 65535;
// Real records take well under 1 KiB. The cap bounds what a damaged stream can
// make the demuxer allocate for a record or hold back between two PES packets.
const MAX_CONFIG_BYTES = 16384, MAX_HELD_BYTES = 65536;
// profile_idc values whose SPS carries chroma format and bit depths.
const HIGH_PROFILES = [100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135, 144];

// Index just past the next 00 00 01 at or after `from`, or -1.
function nextUnit(bytes, from) {
  const last = bytes.length - 2;
  for (let i = from; i < last;) {
    const third = bytes[i + 2];
    if (third > 1) i += 3;
    else if (third === 1 && bytes[i] === 0 && bytes[i + 1] === 0) return i + 3;
    else i++;
  }
  return -1;
}

// Visits [start, end) of every non-empty NAL unit. A four-byte start code and
// trailing_zero_8bits both show up as zeros before the next start code; a NAL
// unit itself never ends in a zero byte.
function eachUnit(bytes, visit) {
  let start = nextUnit(bytes, 0);
  while (start >= 0) {
    const next = nextUnit(bytes, start);
    let end = next < 0 ? bytes.length : next - 3;
    while (end > start && bytes[end - 1] === 0) end--;
    if (end > start) visit(start, end);
    start = next;
  }
}

// Bit reader over the unescaped payload; reading past the end throws, so a
// truncated parameter set never yields a made-up configuration.
function bitReader(unit) {
  const bytes = new Uint8Array(unit.length);
  let length = 0, zeros = 0, position = 0;
  for (const value of unit) {
    if (zeros >= 2 && value === 3) { zeros = 0; continue; }
    zeros = value === 0 ? zeros + 1 : 0;
    bytes[length++] = value;
  }
  function bits(count) {
    if (position + count > length * 8) throw new RangeError('parameter set truncated');
    let value = 0;
    while (count--) { value = value * 2 + (bytes[position >> 3] >> (7 - (position & 7)) & 1); position++; }
    return value;
  }
  function golomb() {
    let zeroBits = 0;
    while (bits(1) === 0) if (++zeroBits > 31) throw new RangeError('parameter set invalid');
    return 2 ** zeroBits - 1 + bits(zeroBits);
  }
  return { bytes, bits, golomb };
}

function writeSets(target, offset, sets) {
  for (const set of sets) {
    target[offset++] = set.length >> 8;
    target[offset++] = set.length & 255;
    target.set(set, offset);
    offset += set.length;
  }
  return offset;
}
const setBytes = sets => sets.reduce((total, set) => total + 2 + set.length, 0);

function avcConfig(sets) {
  const sps = sets[7] || [], pps = sets[8] || [], extensions = sets[13] || [];
  if (!sps.length || !pps.length || sps.length > 31 || pps.length > 255 || extensions.length > 255) return null;
  const reader = bitReader(sps[0]);
  reader.bits(8);
  const profile = reader.bits(8), compatibility = reader.bits(8), level = reader.bits(8);
  const high = HIGH_PROFILES.includes(profile);
  // Without the high fields the record has no place for an SPS extension.
  if (!high && (extensions.length || ![66, 77, 88].includes(profile))) return null;
  const out = new Uint8Array(7 + setBytes(sps) + setBytes(pps) + (high ? 4 + setBytes(extensions) : 0));
  out.set([1, profile, compatibility, level, 255, 224 | sps.length]);
  let offset = writeSets(out, 6, sps);
  out[offset++] = pps.length;
  offset = writeSets(out, offset, pps);
  if (high) {
    reader.golomb();
    const chroma = reader.golomb();
    if (chroma === 3) reader.bits(1);
    const luma = reader.golomb(), chromaDepth = reader.golomb();
    if (chroma > 3 || luma > 6 || chromaDepth > 6) return null;
    out[offset++] = 252 | chroma;
    out[offset++] = 248 | luma;
    out[offset++] = 248 | chromaDepth;
    out[offset++] = extensions.length;
    writeSets(out, offset, extensions);
  }
  return out;
}

function hevcConfig(sets) {
  const vps = sets[32] || [], sps = sets[33] || [], pps = sets[34] || [];
  if (!vps.length || !sps.length || !pps.length) return null;
  const reader = bitReader(sps[0]);
  reader.bits(20);
  const subLayers = reader.bits(3), nested = reader.bits(1);
  if (subLayers > 6) return null;
  const general = reader.bytes.slice(3, 15);
  reader.bits(96);
  const present = [];
  for (let i = 0; i < subLayers; i++) present.push([reader.bits(1), reader.bits(1)]);
  if (subLayers > 0) reader.bits((8 - subLayers) * 2);
  for (const [profile, level] of present) reader.bits((profile ? 88 : 0) + (level ? 8 : 0));
  reader.golomb();
  const chroma = reader.golomb();
  if (chroma === 3) reader.bits(1);
  reader.golomb(); reader.golomb();
  if (reader.bits(1)) for (let i = 0; i < 4; i++) reader.golomb();
  const luma = reader.golomb(), chromaDepth = reader.golomb();
  // Depths up to 15 bits fit the three-bit fields of the record.
  if (chroma > 3 || luma > 7 || chromaDepth > 7) return null;
  const arrays = [[32, vps], [33, sps], [34, pps]];
  const out = new Uint8Array(23 + arrays.reduce((total, [, list]) => total + 3 + setBytes(list), 0));
  out[0] = 1;
  out.set(general, 1);
  out.set([240, 0, 252, 252 | chroma, 248 | luma, 248 | chromaDepth, 0, 0,
    subLayers + 1 << 3 | nested << 2 | 3, arrays.length], 13);
  let offset = 23;
  for (const [type, list] of arrays) {
    out.set([128 | type, list.length >> 8, list.length & 255], offset);
    offset = writeSets(out, offset + 3, list);
  }
  return out;
}

const sameBytes = (a, b) => a.length === b.length && a.every((value, index) => value === b[index]);

const FORMATS = {
  [H264]: {
    type: byte => byte & 31, delimiter: 9, sets: [7, 8, 13], config: avcConfig,
    picture: type => type >= 1 && type <= 5, key: type => type === 5
  },
  [HEVC]: {
    type: byte => byte >> 1 & 63, delimiter: 35, sets: [32, 33, 34], config: hevcConfig,
    picture: type => type < 32, key: type => type >= 16 && type <= 21
  }
};

/*
 * Measures one access unit. `current` is the installed avcC/hvcC, or null.
 * Returns null when the payload is not Annex B of a supported codec; otherwise
 *   size    exact length-prefixed byte count (0: nothing but delimiters)
 *   key     the access unit contains a random access picture
 *   config  avcC/hvcC to install or announce, only when it is new
 *   held    parameter sets without a picture: they belong to the next picture,
 *           so the caller prepends this payload to the next one
 * Access unit delimiters are dropped. Parameter sets are dropped only when the
 * configuration record carries them. A change on a non-key picture cannot be
 * announced downstream, so those sets stay in the sample.
 */
function measure(payload, codecId, current) {
  const format = FORMATS[codecId];
  if (!format) return null;
  const sets = {};
  let units = 0, size = 0, setSize = 0, key = false, picture = false, oversized = false;
  eachUnit(payload, (start, end) => {
    units++;
    const type = format.type(payload[start]);
    if (type === format.delimiter) return;
    size += 4 + end - start;
    key = key || format.key(type);
    picture = picture || format.picture(type);
    if (!format.sets.includes(type)) return;
    setSize += 4 + end - start;
    if (end - start > MAX_SET_BYTES) { oversized = true; return; }
    const list = sets[type] || (sets[type] = []), unit = payload.slice(start, end);
    if (!list.some(known => sameBytes(known, unit))) list.push(unit);
  });
  if (!units) return null;
  let config = null;
  if (setSize && !oversized) try { config = format.config(sets); } catch (error) { config = null; }
  if (config && config.length > MAX_CONFIG_BYTES) config = null;
  const same = !!(config && current && sameBytes(config, current));
  const strip = !!config && picture && (same || !current || key);
  return { codecId, strip, size: strip ? size - setSize : size, key, config: strip && !same ? config : null,
    held: setSize > 0 && !picture && payload.length <= MAX_HELD_BYTES };
}

// Emits the measured access unit as (offset, bytes) writes covering `size`.
function convert(payload, measured, write) {
  const format = FORMATS[measured.codecId], prefix = new Uint8Array(4);
  let offset = 0;
  eachUnit(payload, (start, end) => {
    const type = format.type(payload[start]), length = end - start;
    if (type === format.delimiter || measured.strip && format.sets.includes(type)) return;
    prefix[0] = length >>> 24; prefix[1] = length >>> 16; prefix[2] = length >>> 8; prefix[3] = length;
    write(offset, prefix);
    write(offset + 4, payload.subarray(start, end));
    offset += 4 + length;
  });
}

// PES timestamps are 33 bits wide. A stream that starts in the upper half can
// wrap during playback; continue past 2^33 instead of jumping back 26.5 hours.
function unwrapTimestamp(value, first) {
  return first > 4294967296n && value >= 0n && value < first - 5400000n ? value + 8589934592n : value;
}

// Native payload inspection for strict MSE planning. Views are borrowed only
// for the synchronous inspection, never retained across pulls or heap growth.
function native(a,s) {
function eioMsePacketPayload(t){
  if(!t||t<=0)return 0;
  const e=s.f[15](t+28);
  return Number.isSafeInteger(e)&&e>0?e:0
}
/* Header extradata kind from the real codecpar: H.264 AVCC is identified by the
   avcC first byte 1. HEVC is Annex B when it is missing or starts with a start
   code (old hvcC records may carry version 0). Annex B is refused by the planner. */
function eioMseExtradataKind(t){
  const e={};
  const i=t&&t.streams||[];
  for(let n=0;n<i.length;n++){
    const s=i[n],o=s&&s.codecpar||{};
    let c=null;
    try{c=o.extradata||null}catch(err){return null}
    const d=c&&(typeof c==="number"?o.extradataSize:c.length)>0?(typeof c==="number"?(0,a.s3)(c,o.extradataSize):c):[];
    const u=!d.length||0===d[0]&&0===d[1]&&(1===d[2]||0===d[2]&&1===d[3]);
    e[s.index]=27===o.codecId?(1===d[0]?"avcc":"annexb"):173===o.codecId&&u?"annexb":"copy"
  }
  return e
}
/* Actual known compressed extradata of the AnnexB->AVCC filter input codecpar
   (a byte copy of the stream codecpar). This is informational residentBefore
   only; it is never added as a workset charge. */
function eioMseBsfExtradataBytes(t,e){
  if(!e||!e.annexb2AvccFilter)return 0;
  let i=0;
  const n=t&&t.streams||[];
  for(let o=0;o<n.length;o++){
    const c=n[o]&&n[o].codecpar||{};
    let d=null;
    try{d=c.extradata||null}catch(err){return -1}
    const u=d&&"number"==typeof d.length?d.length:(Number.isSafeInteger(c.extradataSize)?c.extradataSize:0);
    if(!Number.isSafeInteger(u)||u<0)return -1;
    i+=u;
    if(!Number.isSafeInteger(i))return -1
  }
  return i
}
  return {eioMsePacketPayload,eioMseExtradataKind,eioMseBsfExtradataBytes};
}

module.exports={native,measure,convert,unwrapTimestamp};
}
}]);
