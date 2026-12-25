// map3d.js — the "🧊 3D" mode of map.html: real-height buildings (from /api/buildings3d),
// plus (later) trees and simulated traffic. Works on the VietMap GL map (MapLibre 4.x fork).
//
//   Map3D.attach(map, { getStyle: () => 'lm'|'dm' })   once, right after the map is created
//   Map3D.setEnabled(true|false)                       the 🧊 button
//   (map.html calls setEnabled again after every style.load — setStyle wipes custom layers)
//
// When no dataset is installed the module reports available=false and map.html keeps its old
// (VietMap tile) extrusion layer, so 3D never disappears.
(function (global) {
  'use strict';

  const SRC = 'm3d-buildings';
  const LAYER = 'm3d-buildings-ext';
  const TILE_Z = 15;
  const MIN_ZOOM = 14.5;
  const MAX_TILES = 30;       // tiles fetched for one view (nearest to the centre first)
  const KEEP_RING = 1;        // tiles around the view kept in memory
  const CONCURRENCY = 4;

  const COLORS = {
    lm: ['interpolate', ['linear'], ['get', 'h'],
      3, '#f1f5f9', 8, '#e2e8f0', 16, '#cbd5e1', 28, '#bae6fd', 50, '#7dd3fc', 95, '#38bdf8', 180, '#0284c7'],
    dm: ['interpolate', ['linear'], ['get', 'h'],
      3, '#3b4252', 8, '#434c5e', 16, '#4c566a', 28, '#4f6a8a', 50, '#4a7fb0', 95, '#3b94d9', 180, '#2b7bc4'],
  };

  const S = {
    map: null, opts: null, enabled: false,
    info: null, infoTried: false,
    tiles: new Map(),         // "z/x/y/minArea" → { feats: [[id,h,ring],...] }
    inflight: new Set(),
    abort: null,
    timer: null, drawTimer: null, generation: 0,
  };

  function api() { return global.apiFetch; }

  function styleKind() { return (S.opts && S.opts.getStyle && S.opts.getStyle()) === 'dm' ? 'dm' : 'lm'; }

  function minAreaFor(zoom) { return zoom < 15.4 ? 120 : zoom < 16.2 ? 40 : 0; }

  function lngLatToTile(lng, lat, z) {
    const n = Math.pow(2, z);
    const x = Math.floor((lng + 180) / 360 * n);
    const r = lat * Math.PI / 180;
    const y = Math.floor((1 - Math.log(Math.tan(r) + 1 / Math.cos(r)) / Math.PI) / 2 * n);
    return [x, y];
  }

  function viewTiles() {
    const map = S.map, b = map.getBounds();
    const [x0, y1] = lngLatToTile(b.getWest(), b.getSouth(), TILE_Z);
    const [x1, y0] = lngLatToTile(b.getEast(), b.getNorth(), TILE_Z);
    const c = map.getCenter();
    const [cx, cy] = lngLatToTile(c.lng, c.lat, TILE_Z);
    const out = [];
    for (let x = x0; x <= x1; x++) for (let y = y0; y <= y1; y++) out.push([x, y]);
    out.sort((a, b) => Math.hypot(a[0] - cx, a[1] - cy) - Math.hypot(b[0] - cx, b[1] - cy));
    return { tiles: out.slice(0, MAX_TILES), x0, x1, y0, y1 };
  }

  function lightFor(kind) {
    return kind === 'dm'
      ? { anchor: 'viewport', position: [1.15, 140, 48], color: '#dbeafe', intensity: 0.34 }
      : { anchor: 'viewport', position: [1.15, 140, 48], color: '#ffffff', intensity: 0.42 };
  }
  const DEFAULT_LIGHT = { anchor: 'viewport', position: [1.15, 210, 30], color: '#ffffff', intensity: 0.5 };

  function firstSymbolId() {
    try {
      const l = S.map.getStyle().layers.find(x => x.type === 'symbol');
      return l ? l.id : undefined;
    } catch (_) { return undefined; }
  }

  function ensureLayers() {
    const map = S.map;
    if (!map || !S.info || !S.info.available) return;
    try {
      if (!map.getSource(SRC)) {
        map.addSource(SRC, {
          type: 'geojson', data: { type: 'FeatureCollection', features: [] },
          attribution: '© TUM GlobalBuildingAtlas',
        });
      }
      if (!map.getLayer(LAYER)) {
        map.addLayer({
          id: LAYER, type: 'fill-extrusion', source: SRC, minzoom: MIN_ZOOM - 0.5,
          layout: { visibility: S.enabled ? 'visible' : 'none' },
          paint: {
            'fill-extrusion-color': COLORS[styleKind()],
            'fill-extrusion-height': ['get', 'h'],
            'fill-extrusion-base': 0,
            'fill-extrusion-opacity': 0.9,
            'fill-extrusion-vertical-gradient': true,
          },
        }, firstSymbolId());
      }
    } catch (e) { console.warn('[map3d] buildings layer unavailable:', e); }
  }

  function applyVisibility() {
    const map = S.map;
    if (!map) return;
    if (map.getLayer(LAYER)) map.setLayoutProperty(LAYER, 'visibility', S.enabled ? 'visible' : 'none');
    try { map.setLight(S.enabled ? lightFor(styleKind()) : DEFAULT_LIGHT); } catch (_) { /* ignore */ }
  }

  // ── tile loading ──────────────────────────────────────────────────

  function scheduleRefresh() {
    if (!S.enabled || !S.info || !S.info.available) return;
    clearTimeout(S.timer);
    S.timer = setTimeout(refresh, 150);
  }

  function scheduleDraw() {
    clearTimeout(S.drawTimer);
    S.drawTimer = setTimeout(draw, 60);
  }

  function key(x, y, ma) { return `${TILE_Z}/${x}/${y}/${ma}`; }

  async function fetchTile(x, y, ma, gen) {
    const k = key(x, y, ma);
    if (S.tiles.has(k) || S.inflight.has(k)) return;
    S.inflight.add(k);
    try {
      const d = await api()(`/api/buildings3d/tile?z=${TILE_Z}&x=${x}&y=${y}&minArea=${ma}&v=${encodeURIComponent(S.info.version || '')}`);
      if (d && Array.isArray(d.b)) S.tiles.set(k, { x, y, ma, feats: d.b, truncated: !!d.truncated });
    } catch (e) {
      // a 404 means the dataset was removed meanwhile → fall back to the old layer on next status check
      if (String(e && e.message || e).indexOf('404') >= 0) S.info = null;
    } finally {
      S.inflight.delete(k);
    }
    if (gen === S.generation) scheduleDraw();
  }

  async function refresh() {
    const map = S.map;
    if (!map || !S.enabled || !S.info || !S.info.available) return;
    const zoom = map.getZoom();
    if (zoom < MIN_ZOOM) { clearData(); return; }
    const ma = minAreaFor(zoom);
    const gen = ++S.generation;
    const v = viewTiles();
    // evict tiles far outside the view (or fetched at another detail level)
    for (const [k, t] of S.tiles) {
      const far = t.x < v.x0 - KEEP_RING || t.x > v.x1 + KEEP_RING || t.y < v.y0 - KEEP_RING || t.y > v.y1 + KEEP_RING;
      if (far || t.ma !== ma) S.tiles.delete(k);
    }
    const todo = v.tiles.filter(([x, y]) => !S.tiles.has(key(x, y, ma)));
    scheduleDraw();
    let i = 0;
    const worker = async () => { while (i < todo.length && gen === S.generation) { const [x, y] = todo[i++]; await fetchTile(x, y, ma, gen); } };
    await Promise.all(Array.from({ length: Math.min(CONCURRENCY, todo.length) }, worker));
  }

  function clearData() {
    const src = S.map && S.map.getSource(SRC);
    if (src) src.setData({ type: 'FeatureCollection', features: [] });
  }

  function draw() {
    const map = S.map, src = map && map.getSource(SRC);
    if (!src || !S.enabled) return;
    const seen = new Set();
    const features = [];
    for (const t of S.tiles.values()) {
      for (const b of t.feats) {
        if (seen.has(b[0])) continue;       // buildings crossing a tile border come with every tile
        seen.add(b[0]);
        const r = b[2], ring = [];
        for (let i = 0; i + 1 < r.length; i += 2) ring.push([r[i], r[i + 1]]);
        ring.push(ring[0]);
        features.push({ type: 'Feature', properties: { h: b[1] }, geometry: { type: 'Polygon', coordinates: [ring] } });
      }
    }
    src.setData({ type: 'FeatureCollection', features });
  }

  async function loadInfo() {
    S.infoTried = true;
    try {
      const d = await api()('/api/buildings3d/status');
      S.info = d && d.info && d.info.available ? d.info : null;
    } catch (_) { S.info = null; }
    return S.info;
  }

  const Map3D = {
    // True when the real-height dataset is installed and in use (map.html then hides its fallback layer).
    get usingDataset() { return !!(S.info && S.info.available); },

    attach(map, opts) {
      S.map = map; S.opts = opts || {};
      const on = () => scheduleRefresh();
      map.on('moveend', on);
      map.on('zoomend', on);
    },

    // Turn the mode on/off. Also the single "rebuild" entry point: map.html calls it after every
    // style.load (setStyle wipes custom sources/layers), so it always re-adds and redraws.
    async setEnabled(on) {
      S.enabled = !!on;
      if (S.enabled && !S.infoTried) await loadInfo();
      if (S.info) ensureLayers();
      applyVisibility();
      if (S.enabled && S.info) { S.generation++; scheduleDraw(); scheduleRefresh(); }
      else { clearTimeout(S.timer); S.generation++; }
      return Map3D.usingDataset;
    },

    // for tests / diagnostics
    _state: S,
  };

  global.Map3D = Map3D;
})(window);
