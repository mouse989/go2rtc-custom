// map3d-cars.js — simulated 3D vehicles on the live-traffic lines (🚗 button of the 🧊 3D mode).
//
// One-way / two-way: the best source is the base map's own road layer (OpenMapTiles `transportation`
// carries `oneway` = 1 | -1 | none): each live-traffic link is matched to the base road it lies on (≤ 14 m,
// same bearing) and takes its direction rule. When the base tiles carry no `oneway` at all, or a link
// matches no road, the heuristic below is used.
//
// Directions (heuristic): VietMap draws TWO parallel links (one per direction) only for big divided roads; any other
// two-way street is ONE link. A link with a parallel opposite-direction neighbour within 30 m is one
// carriageway (vehicles run one way along it); a link without one is a two-way street (both directions,
// each keeping to the right). A genuinely one-way street drawn as one link cannot be told apart from a
// two-way one with this data, so it also gets traffic both ways.
//
// IMPORTANT: this is an ILLUSTRATION driven by the jam level of each road piece (1 free … 5 standstill).
// The number, position and speed of the vehicles are invented from the level — they are NOT counted
// vehicles. map.html shows a permanent notice while it is on.
//
//   Map3DCars.attach(map, { getFeatures, getStyle })   once after the map exists
//        getFeatures() → GeoJSON line features of the live traffic tiles, properties {right,left}
//   Map3DCars.setEnabled(bool)        turn on/off (also re-adds the layer after a style reload)
//   Map3DCars.refresh()               traffic data changed (new tiles / 60 s refresh) or the view moved
//
// The same layer also draws the 3D TREES (🌳 button) — static boxes placed inside park / wood / grass
// polygons of the base map: Map3DCars.setTrees(on) with getGreen() → [{ rings: [[ [lng,lat],… ],…] }].
//
// One WebGL2 draw call (instanced boxes) in a MapLibre custom layer; ≤ 24 000 boxes.
(function (global) {
  'use strict';

  const LAYER = 'm3d-cars';
  const MAX_BOX = 24000;
  const FLOATS = 11;              // x y z yaw | sx sy sz emissive | r g b
  const MIN_ZOOM = 15;
  const MAX_FRAME_DT = 0.1;
  const RIGHT_BIAS = 1.5;         // m: keep to the right of the link line, so two parallel links (the two carriageways) never share a lane

  // Doc §4.2 levels. speed in m/s; per-lane/direction densities per 100 m.
  const SPEC = {
    1: { bikes: 1.5, cars: 0.8, buses: 0.15, speed: [10.5, 14.5], gap: 14.0, brake: 0.0, stopGo: 0.0, weave: 0.15 },
    2: { bikes: 3.2, cars: 1.8, buses: 0.25, speed: [7.8, 10.5], gap: 9.0, brake: 0.0, stopGo: 0.0, weave: 0.25 },
    3: { bikes: 6.0, cars: 3.6, buses: 0.35, speed: [4.4, 6.7], gap: 5.5, brake: 0.35, stopGo: 0.15, weave: 0.45 },
    4: { bikes: 10.5, cars: 6.5, buses: 0.45, speed: [1.7, 3.3], gap: 2.6, brake: 1.25, stopGo: 0.48, weave: 0.65 },
    5: { bikes: 16.0, cars: 10.0, buses: 0.55, speed: [0.2, 1.2], gap: 1.2, brake: 1.9, stopGo: 0.78, weave: 0.9 },
  };
  // VietMap live-traffic states 1/2/4/5 (3 is unused) → the 5 levels. 2 = yellow = "đông đúc".
  function levelOf(state) { return state === 1 ? 1 : state === 2 ? 3 : state === 4 ? 4 : state === 5 ? 5 : 1; }

  const CAR_COLORS = [[.93, .93, .95], [.15, .15, .17], [.7, .1, .1], [.15, .3, .6], [.55, .56, .6], [.85, .82, .7], [.1, .4, .25]];
  const BIKE_COLORS = [[.12, .12, .14], [.7, .1, .1], [.15, .3, .6], [.85, .85, .88], [.9, .55, .1]];
  const BUS_COLORS = [[.1, .45, .8], [.1, .6, .3], [.9, .55, .1]];

  const S = {
    map: null, opts: null, enabled: false, treesOn: false, layerAdded: false, treeBoxes: [],
    origin: null,           // {lng, lat, kx, ky, merc, scale}
    lanes: new Map(),       // key → lane
    gl: null, prog: null, vao: null, instBuf: null, cubeBuf: null, loc: {},
    inst: new Float32Array(MAX_BOX * FLOATS), count: 0,
    last: 0, simT: 0, rng: 1, density: 1, bikeShare: null, timer: null, stats: { lanes: 0, vehicles: 0, boxes: 0, cars: 0, bikes: 0, buses: 0 },
  };

  function mulberry32(a) { return function () { a |= 0; a = a + 0x6D2B79F5 | 0; let t = Math.imul(a ^ a >>> 15, 1 | a); t = t + Math.imul(t ^ t >>> 7, 61 | t) ^ t; return ((t ^ t >>> 14) >>> 0) / 4294967296; }; }
  function hash(str) { let h = 2166136261; for (let i = 0; i < str.length; i++) { h ^= str.charCodeAt(i); h = Math.imul(h, 16777619); } return h >>> 0; }

  // ── geometry helpers ────────────────────────────────────────────────

  function setOrigin() {
    const c = S.map.getCenter();
    const ml = global.maplibregl || global.vietmapgl;
    const merc = ml.MercatorCoordinate.fromLngLat([c.lng, c.lat], 0);
    S.origin = { lng: c.lng, lat: c.lat, kx: 111320 * Math.cos(c.lat * Math.PI / 180), ky: 110574, merc, scale: merc.meterInMercatorCoordinateUnits() };
  }
  // local metres: x east, y up, z south
  function toLocal(lng, lat) { const o = S.origin; return [(lng - o.lng) * o.kx, (o.lat - lat) * o.ky]; }

  // The local-metre frame is anchored at the view centre; far from it float32 would jitter, so when
  // the view moved > 2.5 km everything derived from the old frame is dropped and rebuilt.
  function reanchor() {
    const c = S.map.getCenter();
    if (!S.origin || Math.hypot(...toLocal(c.lng, c.lat)) > 2500) { S.lanes.clear(); setOrigin(); }
  }

  function focusRadiusM(zoom) { return Math.min(2600, Math.max(450, 650 * Math.pow(2, 16 - zoom))); }

  function pathOf(coords) {
    const pts = coords.map(c => toLocal(c[0], c[1]));
    const cum = [0];
    for (let i = 1; i < pts.length; i++) cum.push(cum[i - 1] + Math.hypot(pts[i][0] - pts[i - 1][0], pts[i][1] - pts[i - 1][1]));
    return { pts, cum, len: cum[cum.length - 1] };
  }

  // position + unit direction at distance s along the path
  function at(path, s, out) {
    const { pts, cum } = path;
    let lo = 0, hi = cum.length - 1;
    while (hi - lo > 1) { const m = (lo + hi) >> 1; if (cum[m] <= s) lo = m; else hi = m; }
    const seg = cum[hi] - cum[lo] || 1e-6, u = (s - cum[lo]) / seg;
    out.x = pts[lo][0] + (pts[hi][0] - pts[lo][0]) * u;
    out.z = pts[lo][1] + (pts[hi][1] - pts[lo][1]) * u;
    out.ux = (pts[hi][0] - pts[lo][0]) / seg;
    out.uz = (pts[hi][1] - pts[lo][1]) / seg;
  }

  // ── lanes (one per road piece × direction) ──────────────────────────

  function buildLane(path, dir, state, seed, mode) {
    const level = levelOf(state), sp = SPEC[level], rng = mulberry32(seed);
    const len = path.len;
    if (len < 6) return null;
    // divided road (a carriageway of its own): 2 lanes centred on the link; single link carrying both
    // directions (ordinary two-way street): 1 lane per direction, to the right of the centre line
    // mode: T/t = a two-way street on ONE link (1 lane per direction, right of the centre line);
    //       F/R = a one-way street from the base map (2 lanes centred on the link);
    //       d   = a guessed carriageway of a divided road (2 lanes, kept slightly right of its link)
    const twoWay = mode === 'T' || mode === 't';
    const lanesPerDir = twoWay ? 1 : 2;
    const bias = twoWay ? 1.7 : mode === 'd' ? RIGHT_BIAS : 0;
    const agents = [];
    const base = sp.speed[0] + rng() * (sp.speed[1] - sp.speed[0]);
    const dens = S.density;
    const addRing = (kind, count, length, laneOff, speedMul) => {
      const fit = Math.max(1, Math.floor(len / (length + sp.gap * (kind === 'bike' ? 0.55 : 1))));
      const n = Math.min(fit, Math.max(0, Math.floor(count * dens + rng())));   // random rounding keeps low densities honest
      if (!n) return;
      const step = len / n;
      const ring = [];
      for (let i = 0; i < n; i++) {
        ring.push({
          kind, d: (i + 0.25 + rng() * 0.4) * step, len: length, gap: sp.gap * (kind === 'bike' ? 0.55 : 1), lane: laneOff, v: base * speedMul * (0.92 + rng() * 0.16),
          off: laneOff + (rng() - 0.5) * sp.weave * (kind === 'bike' ? 1 : 0.3), color: pick(kind, rng),
        });
      }
      agents.push(ring);
    };
    const len100 = len / 100;
    // Motorbike share: the car + motorbike total stays what the level asks for; only the split changes.
    // bikeShare = null → the natural mix of the level table; 0…1 → that fraction of (cars + bikes) are bikes.
    const cars0 = len100 * sp.cars * lanesPerDir, bikes0 = len100 * sp.bikes, total0 = cars0 + bikes0;
    const bikesTotal = S.bikeShare == null ? bikes0 : total0 * S.bikeShare;
    const carsTotal = S.bikeShare == null ? cars0 : total0 * (1 - S.bikeShare);
    // the link is the centre line of ONE carriageway: car lanes spread around it, bikes keep to its right edge
    for (let l = 0; l < lanesPerDir; l++) addRing('car', carsTotal / lanesPerDir, 4.4, (l - (lanesPerDir - 1) / 2) * 2.8 + bias, 1);
    if (bikesTotal > 0) addRing('bike', bikesTotal, 1.9, (lanesPerDir - 1) / 2 * 2.8 + 2.0 + bias, 1.05);
    addRing('bus', Math.min(4, len100 * sp.buses), 10.5, (lanesPerDir - 1) / 2 * 2.8 + bias, 0.9);
    return { path, dir, level, sp, rings: agents, len, phase: rng() * 6, seed };
  }
  function pick(kind, rng) { const a = kind === 'car' ? CAR_COLORS : kind === 'bike' ? BIKE_COLORS : BUS_COLORS; return a[Math.floor(rng() * a.length)]; }

  // ── one-way / two-way from the base map's roads ─────────────────────
  // getRoads() → [{ coords: [[lng,lat],…], oneway: 1 | -1 | 0 }] (0 = two-way, ±1 = one-way along / against
  // the line's own direction). Returns null when the data carries no one-way information at all.
  const ROAD_MATCH_M = 14, ROAD_COS = 0.8;

  function buildRoadIndex() {
    const roads = (S.opts.getRoads && S.opts.getRoads()) || [];
    let withOneway = 0;
    const CELL = 30, grid = new Map();
    for (const r of roads) {
      if (r.oneway) withOneway++;
      const pts = r.coords.map(c => toLocal(c[0], c[1]));
      for (let i = 0; i + 1 < pts.length; i++) {
        const dx = pts[i + 1][0] - pts[i][0], dz = pts[i + 1][1] - pts[i][1], l = Math.hypot(dx, dz);
        if (l < 0.5) continue;
        const seg = { x0: pts[i][0], z0: pts[i][1], x1: pts[i + 1][0], z1: pts[i + 1][1], ux: dx / l, uz: dz / l, ow: r.oneway || 0 };
        const gx0 = Math.floor(Math.min(seg.x0, seg.x1) / CELL), gx1 = Math.floor(Math.max(seg.x0, seg.x1) / CELL);
        const gz0 = Math.floor(Math.min(seg.z0, seg.z1) / CELL), gz1 = Math.floor(Math.max(seg.z0, seg.z1) / CELL);
        for (let gx = gx0; gx <= gx1; gx++) for (let gz = gz0; gz <= gz1; gz++) {
          const k = gx + ':' + gz; let a = grid.get(k); if (!a) grid.set(k, a = []); a.push(seg);
        }
      }
    }
    // OpenMapTiles marks only the one-way roads; with (almost) none in view the attribute is simply absent
    const ok = withOneway >= 5;
    S.stats.roads = roads.length; S.stats.roadsOneway = withOneway; S.stats.roadInfo = ok;
    return ok ? { grid, CELL } : null;
  }

  // 'two' | 'fwd' (only along the link) | 'rev' (only against it) | null (no base road matched)
  function classifyByRoads(idx, path) {
    const votes = { two: 0, fwd: 0, rev: 0 }, o = {};
    for (const f of [0.1, 0.3, 0.5, 0.7, 0.9]) {
      at(path, path.len * f, o);
      const cx = Math.floor(o.x / idx.CELL), cz = Math.floor(o.z / idx.CELL);
      let best = null, bd = ROAD_MATCH_M + 1;
      for (let dx = -1; dx <= 1; dx++) for (let dz = -1; dz <= 1; dz++) {
        const a = idx.grid.get((cx + dx) + ':' + (cz + dz)); if (!a) continue;
        for (const g of a) {
          const cos = g.ux * o.ux + g.uz * o.uz;
          if (Math.abs(cos) < ROAD_COS) continue;
          const l2 = (g.x1 - g.x0) ** 2 + (g.z1 - g.z0) ** 2;
          let t = l2 ? ((o.x - g.x0) * (g.x1 - g.x0) + (o.z - g.z0) * (g.z1 - g.z0)) / l2 : 0;
          t = Math.max(0, Math.min(1, t));
          const d = Math.hypot(o.x - (g.x0 + t * (g.x1 - g.x0)), o.z - (g.z0 + t * (g.z1 - g.z0)));
          if (d < bd) { bd = d; best = { g, cos }; }
        }
      }
      if (!best) continue;
      if (!best.g.ow) votes.two++;
      else votes[(best.g.ow > 0) === (best.cos > 0) ? 'fwd' : 'rev']++;
    }
    const n = votes.two + votes.fwd + votes.rev;
    if (n < 2) return null;
    const top = Object.keys(votes).sort((a, b) => votes[b] - votes[a])[0];
    return votes[top] / n >= 0.6 ? top : null;
  }

  // ── divided roads ───────────────────────────────────────────────────
  // VietMap draws TWO parallel links (one per direction) only for big roads with a wide median; every
  // other two-way street is a SINGLE link. A link that has a parallel, opposite-direction neighbour
  // within PAIR_M metres is therefore one carriageway of a divided road (traffic one way only); a link
  // without such a partner is treated as a two-way street (traffic in both directions, keeping right).
  const PAIR_M = 30, PAIR_DOT = -0.6;

  function markDivided(recs) {
    const CELL = 40, grid = new Map();
    const cellKey = (x, z) => Math.floor(x / CELL) + ':' + Math.floor(z / CELL);
    recs.forEach((r, idx) => {
      const { pts } = r.path;
      for (let i = 0; i + 1 < pts.length; i++) {
        const dx = pts[i + 1][0] - pts[i][0], dz = pts[i + 1][1] - pts[i][1], l = Math.hypot(dx, dz);
        if (l < 0.5) continue;
        const n = Math.max(1, Math.ceil(l / 12));
        for (let k = 0; k <= n; k++) {
          const x = pts[i][0] + dx * k / n, z = pts[i][1] + dz * k / n, key = cellKey(x, z);
          let a = grid.get(key); if (!a) grid.set(key, a = []);
          a.push({ idx, x, z, ux: dx / l, uz: dz / l });
        }
      }
    });
    const o = {};
    recs.forEach((r, idx) => {
      let hits = 0, tests = 0;
      for (const f of [0.2, 0.4, 0.6, 0.8]) {
        at(r.path, r.path.len * f, o);
        tests++;
        const cx = Math.floor(o.x / CELL), cz = Math.floor(o.z / CELL);
        let found = false;
        for (let dx = -1; dx <= 1 && !found; dx++) for (let dz = -1; dz <= 1 && !found; dz++) {
          const a = grid.get((cx + dx) + ':' + (cz + dz)); if (!a) continue;
          for (const e of a) {
            if (e.idx === idx) continue;
            if (Math.hypot(e.x - o.x, e.z - o.z) <= PAIR_M && e.ux * o.ux + e.uz * o.uz < PAIR_DOT) { found = true; break; }
          }
        }
        if (found) hits++;
      }
      r.divided = hits >= 2 && r.path.len >= 15;
    });
  }

  // ── data → lanes (incremental: untouched pieces keep their vehicles) ─

  function rebuildLanes() {
    const map = S.map;
    if (!map || !S.enabled) return;
    if (map.getZoom() < MIN_ZOOM) { S.lanes.clear(); return; }
    reanchor();
    const R = focusRadiusM(map.getZoom());
    const feats = (S.opts.getFeatures && S.opts.getFeatures()) || [];
    const [cx, cz] = toLocal(map.getCenter().lng, map.getCenter().lat);
    const recs = [], seen = new Set();
    for (const f of feats) {
      const g = f.geometry; if (!g) continue;
      const lines = g.type === 'LineString' ? [g.coordinates] : g.type === 'MultiLineString' ? g.coordinates : [];
      const right = +f.properties.right || 0;
      const left = f.properties.left == null ? right : (+f.properties.left || 0);
      for (const ln of lines) {
        if (ln.length < 2) continue;
        const c0 = toLocal(ln[0][0], ln[0][1]);
        const mid = toLocal(ln[ln.length >> 1][0], ln[ln.length >> 1][1]);
        if (Math.hypot(mid[0] - cx, mid[1] - cz) > R && Math.hypot(c0[0] - cx, c0[1] - cz) > R) continue;
        const k0 = ln[0], k1 = ln[ln.length - 1];
        const base = `${k0[0].toFixed(5)},${k0[1].toFixed(5)}>${k1[0].toFixed(5)},${k1[1].toFixed(5)}:${ln.length}`;
        if (seen.has(base + '|' + right + '|' + left)) continue;      // same piece from two tiles
        seen.add(base + '|' + right + '|' + left);
        recs.push({ ln, base, right, left, path: pathOf(ln) });
      }
    }
    markDivided(recs);
    // the road index costs a full query of the base tiles — reuse it for a few seconds while the frame is unchanged
    const nowT = performance.now();
    if (!S.roadIdx || S.roadIdx.origin !== S.origin || nowT - S.roadIdx.t > 3000) S.roadIdx = { origin: S.origin, t: nowT, idx: buildRoadIndex() };
    const idx = S.roadIdx.idx;
    const cnt = { two: 0, fwd: 0, rev: 0, guess: 0 };
    const wanted = new Map();
    for (const r of recs) {
      // 1) the base map says: two-way / one-way along the link / one-way against it
      // 2) otherwise the heuristic: a link with a parallel opposite neighbour is one carriageway of a divided
      //    road (one way, along it); a lone link is a two-way street
      const cls = idx ? classifyByRoads(idx, r.path) : null;
      let dirs, mode;
      if (cls === 'fwd') { dirs = [[1, r.right]]; mode = 'F'; cnt.fwd++; }
      else if (cls === 'rev') { dirs = [[-1, r.left]]; mode = 'R'; cnt.rev++; }
      else if (cls === 'two') { dirs = [[1, r.right], [-1, r.left]]; mode = 'T'; cnt.two++; }
      else if (r.divided) { dirs = [[1, r.right]]; mode = 'd'; cnt.guess++; }
      else { dirs = [[1, r.right], [-1, r.left]]; mode = 't'; cnt.guess++; }
      for (const [dir, state] of dirs) {
        const key = `${r.base}|${dir}|${state}|${mode}|${S.density}|${S.bikeShare == null ? 'a' : S.bikeShare}`;
        if (!wanted.has(key)) wanted.set(key, { path: r.path, dir, state, mode });
      }
    }
    S.stats.linkTwo = cnt.two; S.stats.linkFwd = cnt.fwd; S.stats.linkRev = cnt.rev; S.stats.linkGuess = cnt.guess;
    for (const k of [...S.lanes.keys()]) if (!wanted.has(k)) S.lanes.delete(k);
    let budget = MAX_BOX;
    for (const l of S.lanes.values()) budget -= countBoxes(l);
    // heavier jam levels get vehicles first (doc §4.4)
    const todo = [...wanted.entries()].filter(([k]) => !S.lanes.has(k)).sort((a, b) => levelOf(b[1].state) - levelOf(a[1].state));
    for (const [k, w] of todo) {
      if (budget <= 0) break;
      const lane = buildLane(w.path, w.dir, w.state, hash(k), w.mode);
      if (!lane) continue;
      const nb = countBoxes(lane);
      if (nb > budget) continue;
      budget -= nb;
      S.lanes.set(k, lane);
    }
    S.stats.lanes = S.lanes.size;
  }
  function countBoxes(l) { let n = 0; for (const r of l.rings) for (const a of r) n += a.kind === 'car' ? 4 : 2; return n; }

  // ── simulation + instance packing ───────────────────────────────────

  const tmp = { x: 0, z: 0, ux: 0, uz: 0 };

  function step(dt) {
    S.simT += dt;
    const t = S.simT;
    // Seen (almost) straight from above — the 2D map — a true-size car is 1–3 px, so its footprint is enlarged
    // as the zoom drops (×1 from zoom 17, up to ×2.2 at zoom 15); tilted views keep the real size.
    const flat = S.map && S.map.getPitch() < 25;
    const fk = flat ? Math.max(1, Math.min(2.2, 1 + (17 - S.map.getZoom()) * 0.6)) : 1;
    S.stats.flat = !!flat; S.stats.footprint = fk;
    let n = 0, vehicles = 0, nCar = 0, nBike = 0, nBus = 0;
    const I = S.inst;
    const push = (x, y, z, yaw, sx, sy, sz, em, c) => {
      if (n >= MAX_BOX) return;
      if (fk !== 1 && c !== undefined) { sx *= fk; sz *= fk; }
      const o = n * FLOATS;
      I[o] = x; I[o + 1] = y; I[o + 2] = z; I[o + 3] = yaw; I[o + 4] = sx; I[o + 5] = sy; I[o + 6] = sz; I[o + 7] = em; I[o + 8] = c[0]; I[o + 9] = c[1]; I[o + 10] = c[2];
      n++;
    };
    const RED = [1, 0.12, 0.12], HEAD = [1, 0.96, 0.65], GLASS = [0.2, 0.28, 0.36], SKIN = [0.92, 0.75, 0.6];
    for (const lane of (S.enabled ? S.lanes.values() : [])) {
      const { path, dir, sp, len } = lane;
      for (const ring of lane.rings) {
        const m = ring.length;
        for (let i = 0; i < m; i++) {
          const a = ring[i];
          // stop-and-go wave travelling along the piece (doc §4.3)
          let mf = 1;
          if (sp.stopGo > 0) {
            const ph = (t * 0.55 + a.d * 0.025 + lane.phase) % 6;
            if (ph < 6 * sp.stopGo) mf = lane.level === 5 ? 0.06 : 0.18;
          }
          let nd = a.d + a.v * mf * dt;
          const lead = ring[(i + 1) % m];
          const leadD = i + 1 < m ? lead.d : lead.d + len;
          const minSp = (a.len + lead.len) / 2 + a.gap;
          if (m > 1 && leadD - nd < minSp) nd = Math.max(a.d, leadD - minSp);   // car following: never overlap, never reverse
          a.d = nd;
          a.mf = mf;
        }
        // keep the numbers small
        if (ring[0].d > len) for (const a of ring) a.d -= len;
        for (const a of ring) {
          let s = ((a.d % len) + len) % len;
          if (dir < 0) s = len - s;
          at(path, s, tmp);
          const ux = tmp.ux * dir, uz = tmp.uz * dir;
          const rx = -uz, rz = ux;                       // right-hand side of travel
          const px = tmp.x + rx * a.off, pz = tmp.z + rz * a.off;
          const yaw = Math.atan2(-uz, ux);
          const brake = a.mf < 0.35 ? Math.max(sp.brake, 1.4) : sp.brake;
          vehicles++;
          if (a.kind === 'car') nCar++; else if (a.kind === 'bike') nBike++; else nBus++;
          if (a.kind === 'car') {
            push(px, 0.25, pz, yaw, 4.4, 0.75, 1.8, 0, a.color);
            push(px - ux * 0.3 * fk, 1.0, pz - uz * 0.3 * fk, yaw, 2.3, 0.62, 1.6, 0, GLASS);
            push(px + ux * 2.2 * fk, 0.6, pz + uz * 2.2 * fk, yaw, 0.12, 0.2, 1.5, 0.14, HEAD);
            if (brake > 0.05) push(px - ux * 2.2 * fk, 0.62, pz - uz * 2.2 * fk, yaw, 0.12, 0.22, 1.5, brake, RED);
            else push(px - ux * 2.2 * fk, 0.62, pz - uz * 2.2 * fk, yaw, 0.12, 0.22, 1.5, 0, [0.35, 0.05, 0.05]);
          } else if (a.kind === 'bike') {
            push(px, 0.3, pz, yaw, 1.9, 0.7, 0.45, brake > 0.3 ? 0.3 : 0, a.color);
            push(px - ux * 0.1 * fk, 0.95, pz - uz * 0.1 * fk, yaw, 0.5, 0.75, 0.5, 0, SKIN);
          } else {
            push(px, 0.35, pz, yaw, 10.5, 2.6, 2.5, 0, a.color);
            push(px - ux * 1.5 * fk, 2.95, pz - uz * 1.5 * fk, yaw, 3.2, 0.4, 1.8, 0, [0.85, 0.87, 0.9]);
            if (brake > 0.05) push(px - ux * 5.3 * fk, 0.9, pz - uz * 5.3 * fk, yaw, 0.12, 0.3, 2.2, brake, RED);
          }
        }
      }
    }
    // trees: pre-built static boxes (already in local metres)
    const T = S.treeBoxes;
    for (let i = 0; i < T.length && n < MAX_BOX; i++) { I.set(T[i], n * FLOATS); n++; }
    S.count = n; S.stats.vehicles = vehicles; S.stats.boxes = n; S.stats.cars = nCar; S.stats.bikes = nBike; S.stats.buses = nBus;
  }

  // ── trees ───────────────────────────────────────────────────────────
  // Trees sit on a WORLD-FIXED jittered grid (8 m cells, ~55 % filled) and are generated only for the
  // part of each green polygon inside the view window — so a huge park or a tile-sized wood still gets
  // dense trees where you look, and they do not move or flicker while panning.

  function pointInRing(x, y, ring) {
    let inside = false;
    for (let i = 0, j = ring.length - 1; i < ring.length; j = i++) {
      const xi = ring[i][0], yi = ring[i][1], xj = ring[j][0], yj = ring[j][1];
      if ((yi > y) !== (yj > y) && x < (xj - xi) * (y - yi) / (yj - yi + 1e-12) + xi) inside = !inside;
    }
    return inside;
  }
  // inside the outer ring and outside every hole
  function pointInPolygon(x, y, rings) {
    if (!rings.length || !pointInRing(x, y, rings[0])) return false;
    for (let h = 1; h < rings.length; h++) if (pointInRing(x, y, rings[h])) return false;
    return true;
  }
  const TREE_CANOPY = [[.08, .5, .24], [.09, .64, .29], [.13, .77, .37], [.02, .47, .34], [.3, .49, .08]];
  const TREE_MAX = 1800, TREE_MIN_AREA_M2 = 350, TREE_CELL_M = 8, TREE_FILL = 0.55;
  function hash2(i, j) { let h = Math.imul(i, 374761393) ^ Math.imul(j, 668265263); h = Math.imul(h ^ (h >>> 13), 1274126177); return (h ^ (h >>> 16)) >>> 0; }

  function rebuildTrees() {
    const map = S.map;
    if (!map || !S.treesOn || map.getZoom() < 15.5) { S.treeBoxes = []; S.stats.trees = 0; S.stats.greenPolys = 0; return; }
    reanchor();
    const c = map.getCenter(), o = S.origin;
    const Rt = Math.min(focusRadiusM(map.getZoom()), 700);
    const west = c.lng - Rt / o.kx, east = c.lng + Rt / o.kx, south = c.lat - Rt / o.ky, north = c.lat + Rt / o.ky;
    const dLat = TREE_CELL_M / 110574, dLng = TREE_CELL_M / (111320 * Math.cos(10.8 * Math.PI / 180));
    const polys = (S.opts.getGreen && S.opts.getGreen()) || [];
    const seen = new Set(), cand = [];
    let used = 0;
    for (const g of polys) {
      const outer = g.rings && g.rings[0];
      if (!outer || outer.length < 4) continue;
      let x0 = 1e9, x1 = -1e9, y0 = 1e9, y1 = -1e9;
      for (const p of outer) { x0 = Math.min(x0, p[0]); x1 = Math.max(x1, p[0]); y0 = Math.min(y0, p[1]); y1 = Math.max(y1, p[1]); }
      if (x1 < west || x0 > east || y1 < south || y0 > north) continue;
      if ((x1 - x0) * o.kx * (y1 - y0) * o.ky < TREE_MIN_AREA_M2) continue;          // bbox smaller than the minimum → skip
      used++;
      const i0 = Math.floor(Math.max(x0, west) / dLng), i1 = Math.floor(Math.min(x1, east) / dLng);
      const j0 = Math.floor(Math.max(y0, south) / dLat), j1 = Math.floor(Math.min(y1, north) / dLat);
      for (let i = i0; i <= i1; i++) for (let j = j0; j <= j1; j++) {
        const key = i + ':' + j;
        if (seen.has(key)) continue;
        const r = mulberry32(hash2(i, j));
        if (r() > TREE_FILL) continue;
        const lng = (i + 0.15 + 0.7 * r()) * dLng, lat = (j + 0.15 + 0.7 * r()) * dLat;
        if (!pointInPolygon(lng, lat, g.rings)) continue;
        seen.add(key);
        cand.push({ lng, lat, r1: r(), r2: r(), r3: r() });
      }
    }
    // nearest to the view centre first when over budget
    if (cand.length > TREE_MAX) {
      for (const t of cand) t.d = Math.hypot((t.lng - c.lng) * o.kx, (t.lat - c.lat) * o.ky);
      cand.sort((a, b) => a.d - b.d); cand.length = TREE_MAX;
    }
    const boxes = [];
    for (const t of cand) {
      const [x, z] = toLocal(t.lng, t.lat);
      const h = 4 + t.r1 * 5, col = TREE_CANOPY[Math.floor(t.r2 * TREE_CANOPY.length)], k = 0.8 + t.r3 * 0.6;
      boxes.push(Float32Array.of(x, 0, z, t.r1 * 3, 0.45, h * 0.45, 0.45, 0, 0.47, 0.2, 0.07));                       // trunk
      boxes.push(Float32Array.of(x, h * 0.4, z, t.r2 * 3, 2.6 * k, h * 0.7, 2.6 * k, 0, col[0], col[1], col[2]));       // canopy
    }
    S.treeBoxes = boxes;
    S.stats.trees = cand.length; S.stats.greenPolys = used;
  }

  // ── WebGL ───────────────────────────────────────────────────────────

  const VS = `#version 300 es
precision highp float;
layout(location=0) in vec3 a_pos;
layout(location=1) in vec3 a_normal;
layout(location=2) in vec4 a_instPosYaw;
layout(location=3) in vec4 a_instScaleEm;
layout(location=4) in vec3 a_instColor;
uniform mat4 u_mvp;
out vec3 v_normal; out vec3 v_color; out float v_emissive;
void main() {
  float c = cos(a_instPosYaw.w), s = sin(a_instPosYaw.w);
  vec3 sc = a_pos * a_instScaleEm.xyz;
  vec3 rot = vec3(sc.x * c + sc.z * s, sc.y, -sc.x * s + sc.z * c);
  gl_Position = u_mvp * vec4(rot + a_instPosYaw.xyz, 1.0);
  v_normal = normalize(vec3(a_normal.x * c + a_normal.z * s, a_normal.y, -a_normal.x * s + a_normal.z * c));
  v_color = a_instColor; v_emissive = a_instScaleEm.w;
}`;
  const FS = `#version 300 es
precision mediump float;
in vec3 v_normal; in vec3 v_color; in float v_emissive;
uniform vec3 u_sunDir, u_sunColor, u_skyColor, u_groundColor;
uniform float u_ambient;
out vec4 fragColor;
void main() {
  vec3 n = normalize(v_normal);
  float ndotl = max(dot(n, normalize(u_sunDir)), 0.0);
  vec3 hemi = mix(u_groundColor, u_skyColor, n.y * 0.5 + 0.5);
  vec3 lit = v_color * (u_ambient + hemi * 0.48 + u_sunColor * ndotl * 0.92);
  fragColor = vec4(clamp(lit + v_color * v_emissive, 0.0, 1.0), 1.0);
}`;

  function unitCube() {
    // x,z in [-0.5,0.5], y in [0,1]; 36 vertices, pos+normal
    const f = [];
    const face = (n, a, b, c, d) => { for (const p of [a, b, c, a, c, d]) f.push(...p, ...n); };
    const x0 = -.5, x1 = .5, z0 = -.5, z1 = .5, y0 = 0, y1 = 1;
    face([0, 1, 0], [x0, y1, z0], [x0, y1, z1], [x1, y1, z1], [x1, y1, z0]);
    face([0, -1, 0], [x0, y0, z0], [x1, y0, z0], [x1, y0, z1], [x0, y0, z1]);
    face([1, 0, 0], [x1, y0, z0], [x1, y1, z0], [x1, y1, z1], [x1, y0, z1]);
    face([-1, 0, 0], [x0, y0, z0], [x0, y0, z1], [x0, y1, z1], [x0, y1, z0]);
    face([0, 0, 1], [x0, y0, z1], [x1, y0, z1], [x1, y1, z1], [x0, y1, z1]);
    face([0, 0, -1], [x0, y0, z0], [x0, y1, z0], [x1, y1, z0], [x1, y0, z0]);
    return new Float32Array(f);
  }

  function compile(gl, type, src) {
    const sh = gl.createShader(type); gl.shaderSource(sh, src); gl.compileShader(sh);
    if (!gl.getShaderParameter(sh, gl.COMPILE_STATUS)) throw new Error('shader: ' + gl.getShaderInfoLog(sh));
    return sh;
  }

  function mul(a, b, o) {   // column-major 4×4: o = a·b
    for (let c = 0; c < 4; c++) for (let r = 0; r < 4; r++) {
      o[c * 4 + r] = a[r] * b[c * 4] + a[4 + r] * b[c * 4 + 1] + a[8 + r] * b[c * 4 + 2] + a[12 + r] * b[c * 4 + 3];
    }
  }
  const mvp = new Float32Array(16);

  const layer = {
    id: LAYER, type: 'custom', renderingMode: '3d',
    onAdd(map, gl) {
      if (!(gl instanceof WebGL2RenderingContext)) { console.warn('[map3d-cars] WebGL2 required'); S.gl = null; return; }
      S.gl = gl;
      const p = gl.createProgram();
      gl.attachShader(p, compile(gl, gl.VERTEX_SHADER, VS)); gl.attachShader(p, compile(gl, gl.FRAGMENT_SHADER, FS));
      gl.linkProgram(p);
      if (!gl.getProgramParameter(p, gl.LINK_STATUS)) throw new Error('link: ' + gl.getProgramInfoLog(p));
      S.prog = p;
      for (const u of ['u_mvp', 'u_sunDir', 'u_sunColor', 'u_skyColor', 'u_groundColor', 'u_ambient']) S.loc[u] = gl.getUniformLocation(p, u);
      S.vao = gl.createVertexArray(); gl.bindVertexArray(S.vao);
      S.cubeBuf = gl.createBuffer(); gl.bindBuffer(gl.ARRAY_BUFFER, S.cubeBuf); gl.bufferData(gl.ARRAY_BUFFER, unitCube(), gl.STATIC_DRAW);
      gl.enableVertexAttribArray(0); gl.vertexAttribPointer(0, 3, gl.FLOAT, false, 24, 0);
      gl.enableVertexAttribArray(1); gl.vertexAttribPointer(1, 3, gl.FLOAT, false, 24, 12);
      S.instBuf = gl.createBuffer(); gl.bindBuffer(gl.ARRAY_BUFFER, S.instBuf); gl.bufferData(gl.ARRAY_BUFFER, S.inst.byteLength, gl.DYNAMIC_DRAW);
      const stride = FLOATS * 4;
      for (const [loc, size, off] of [[2, 4, 0], [3, 4, 16], [4, 3, 32]]) {
        gl.enableVertexAttribArray(loc); gl.vertexAttribPointer(loc, size, gl.FLOAT, false, stride, off); gl.vertexAttribDivisor(loc, 1);
      }
      gl.bindVertexArray(null); gl.bindBuffer(gl.ARRAY_BUFFER, null);
    },
    onRemove(map, gl) {
      if (!gl) return;
      if (S.vao) gl.deleteVertexArray(S.vao);
      if (S.cubeBuf) gl.deleteBuffer(S.cubeBuf);
      if (S.instBuf) gl.deleteBuffer(S.instBuf);
      if (S.prog) gl.deleteProgram(S.prog);
      S.vao = S.cubeBuf = S.instBuf = S.prog = null;
    },
    render(gl, matrixOrOpts) {
      if (!wantLayer() || !S.prog || !S.origin) return;
      const map = S.map;
      if (map.getZoom() < MIN_ZOOM) return;
      const raw = Array.isArray(matrixOrOpts) || ArrayBuffer.isView(matrixOrOpts) ? matrixOrOpts
        : (matrixOrOpts && matrixOrOpts.defaultProjectionData && matrixOrOpts.defaultProjectionData.mainMatrix) || (matrixOrOpts && matrixOrOpts.modelViewProjectionMatrix);
      if (!raw) return;
      const now = performance.now();
      const dt = S.last ? Math.min(MAX_FRAME_DT, (now - S.last) / 1000) : 0;
      S.last = now;
      step(dt);
      const s = S.origin.scale, m = S.origin.merc;
      const model = [s, 0, 0, 0, 0, 0, s, 0, 0, s, 0, 0, m.x, m.y, m.z, 1];
      mul(raw, model, mvp);
      gl.useProgram(S.prog);
      gl.uniformMatrix4fv(S.loc.u_mvp, false, mvp);
      const dm = S.opts.getStyle && S.opts.getStyle() === 'dm';
      gl.uniform3f(S.loc.u_sunDir, 0.45, 0.8, 0.35);
      gl.uniform3f(S.loc.u_sunColor, dm ? 0.55 : 1, dm ? 0.6 : 0.97, dm ? 0.75 : 0.9);
      gl.uniform3f(S.loc.u_skyColor, dm ? 0.45 : 0.75, dm ? 0.52 : 0.85, dm ? 0.7 : 1);
      gl.uniform3f(S.loc.u_groundColor, 0.35, 0.33, 0.3);
      gl.uniform1f(S.loc.u_ambient, dm ? 0.25 : 0.32);
      gl.enable(gl.DEPTH_TEST); gl.depthMask(true); gl.disable(gl.CULL_FACE);
      gl.bindVertexArray(S.vao);
      gl.bindBuffer(gl.ARRAY_BUFFER, S.instBuf);
      gl.bufferSubData(gl.ARRAY_BUFFER, 0, S.inst, 0, S.count * FLOATS);
      if (S.count > 0) gl.drawArraysInstanced(gl.TRIANGLES, 0, 36, S.count);
      gl.bindVertexArray(null); gl.bindBuffer(gl.ARRAY_BUFFER, null);
      if (!document.hidden && S.enabled) map.triggerRepaint();     // keep animating (paused while the tab is hidden; trees are static)
    },
  };

  function wantLayer() { return S.enabled || S.treesOn; }
  function ensureLayer() {
    const map = S.map;
    if (!map || map.getLayer(LAYER)) return;
    try { map.addLayer(layer); } catch (e) { console.warn('[map3d-cars] layer unavailable:', e); }
  }

  function syncLayer() {
    if (!S.map) return;
    if (wantLayer()) { ensureLayer(); return; }
    if (S.map.getLayer(LAYER)) S.map.removeLayer(LAYER);
  }

  function scheduleRefresh() { clearTimeout(S.timer); S.timer = setTimeout(() => { if (S.enabled) rebuildLanes(); if (S.treesOn) rebuildTrees(); if (S.map) S.map.triggerRepaint(); }, 200); }

  const Map3DCars = {
    attach(map, opts) {
      S.map = map; S.opts = opts || {};
      map.on('moveend', () => { if (S.enabled || S.treesOn) scheduleRefresh(); });
      document.addEventListener('visibilitychange', () => { if (!document.hidden && wantLayer()) { S.last = 0; map.triggerRepaint(); } });
    },
    setEnabled(on) {
      S.enabled = !!on;
      if (S.enabled) { ensureLayer(); setOrigin(); S.lanes.clear(); rebuildLanes(); if (S.treesOn) rebuildTrees(); S.last = 0; S.map.triggerRepaint(); }
      else syncLayer();
    },
    setTrees(on) {
      S.treesOn = !!on;
      if (S.treesOn) { ensureLayer(); if (!S.origin) setOrigin(); rebuildTrees(); S.map.triggerRepaint(); }
      else { S.treeBoxes = []; syncLayer(); }
    },
    // after setStyle() wiped the custom layer
    restore() { if (wantLayer() && S.map && !S.map.getLayer(LAYER)) { ensureLayer(); S.map.triggerRepaint(); } },
    refresh() { if (S.enabled || S.treesOn) scheduleRefresh(); },
    setDensity(v) { S.density = Math.max(0.05, Math.min(1.5, v)); S.lanes.clear(); if (S.enabled) rebuildLanes(); },
    // share of motorbikes among (cars + motorbikes): null = natural mix of the level table, else 0…1
    setBikeShare(v) { S.bikeShare = v == null ? null : Math.max(0, Math.min(1, v)); S.lanes.clear(); if (S.enabled) rebuildLanes(); },
    get stats() { return Object.assign({}, S.stats); },
    levelOf, _state: S, _step: step, _rebuild: rebuildLanes,
  };
  global.Map3DCars = Map3DCars;
})(window);
