(function () {
  'use strict';
  var boot = JSON.parse(document.getElementById('boot').textContent);
  // the user's own cameras; mk = the camera's parking markup (shared by everyone
  // who has the camera), edit = this user may change it
  var cams = (boot.cams || []).filter(function (c) { return c.camera; });
  var NOW0 = boot.now || Math.round(Date.now() / 1000), RECHECK = boot.recheck || 259200;
  var selected = [], lanes = [];
  cams.forEach(function (c) {
    if (!c.mk || !c.mk.parking) return;
    selected.push(c.key);
    (c.mk.lanes || []).forEach(function (l) { lanes.push(l); });
  });
  // a camera nobody has looked at yet (or one without cars, some days ago) is
  // tried: are there cars on it?
  function needsTry(c) { return c.edit && (!c.mk || (!c.mk.parking && !c.mk.locked && NOW0 - (c.mk.at || 0) > RECHECK)); }
  // COCO classes of YOLOX: 0 person, 2 car, 5 bus, 7 truck
  var PERSON = 0, VEHICLES = { 2: 1, 5: 1, 7: 1 };
  var MIN_SCORE = 0.35, LANE_SCORE = 0.25, WEAK_SCORE = 0.1, NEAR_H = 0.03, SAMPLES = 300;
  // a lane drawn up to this close to the frame edge is taken as going on to it
  var EDGE_SNAP = 0.06, EDGE_KEEP = 0.03, TIGHT = 0.85, TIGHT_EDGE = 0.45, TIGHT_HIDDEN = 0.5, HIDE_COVER = 0.55, BLOCK_H = 0.45;
  var ORT_DIR = '/static/vendor/ort-1.31.1/', MODEL_URL = '/static/models/yolox-tiny/yolox_tiny.onnx', NET = 416;
  var ADMIN = !!boot.admin;

  var $ = function (id) { return document.getElementById(id); };
  var statusEl = $('pk-status'), grid = $('pk-grid');
  var loadBox = $('pk-load'), loadText = $('pk-load-text'), loadBar = $('pk-load-bar'), loadEta = $('pk-load-eta');
  var toastEl = $('toast'), toastTimer;
  function toast(text, bad) {
    toastEl.textContent = text; toastEl.className = 'toast' + (bad ? ' bad' : ''); toastEl.hidden = false;
    clearTimeout(toastTimer); toastTimer = setTimeout(function () { toastEl.hidden = true; }, 4000);
  }
  function camByKey(k) { for (var i = 0; i < cams.length; i++) if (cams[i].key === k) return cams[i]; return null; }
  function hhmm() { return new Date().toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' }); }
  function plural(n, a, b, c) {
    var m10 = n % 10, m100 = n % 100;
    if (m10 === 1 && m100 !== 11) return a;
    if (m10 >= 2 && m10 <= 4 && (m100 < 10 || m100 >= 20)) return b;
    return c;
  }
  function sleep(ms) { return new Promise(function (r) { setTimeout(r, ms); }); }
  function median(a) { var s = a.slice().sort(function (x, y) { return x - y; }); return s[s.length >> 1]; }
  function snapURL(c) {
    return '/api/parking/frame/' + encodeURIComponent(c.key) + '?t=' + Date.now();
  }
  function saveMarkup(c, mk) {
    var body = { camera: c.camera, parking: !!mk.parking, auto: !!mk.auto, manual: !!mk.manual, lanes: (mk.lanes || []).map(function (l) {
      var o = { c: '', k: l.k, p: l.p, l0: l.l0, l1: l.l1 }; if (l.o && l.o.length) o.o = l.o; if (l.y) o.y = true; return o;
    }), seen: mk.seen || [], checks: mk.checks || 0 };
    c.mk = Object.assign({}, mk, { at: Math.round(Date.now() / 1000) });
    return fetch('/api/parking/markup', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
      .then(function (r) { if (!r.ok) return r.json().then(function (j) { throw new Error(j.error || 'ошибка'); }); });
  }
  function loadImageOnce(url) {
    return new Promise(function (resolve, reject) {
      var img = new Image();
      img.onload = function () { img.naturalWidth ? resolve(img) : reject(new Error('пустой кадр')); };
      img.onerror = function () { reject(new Error('кадр не загрузился')); };
      img.src = url;
    });
  }
  function loadFrame(c, tries) {
    return loadImageOnce(snapURL(c)).catch(function (e) {
      if ((tries || 0) >= 2) throw e;
      return sleep(1500).then(function () { return loadFrame(c, (tries || 0) + 1); });
    });
  }

  // ---------- geometry (boxes are [x, y, w, h] in 0..1 frame units) ----------
  function inter(a, b) {
    var w = Math.min(a[0] + a[2], b[0] + b[2]) - Math.max(a[0], b[0]);
    var h = Math.min(a[1] + a[3], b[1] + b[3]) - Math.max(a[1], b[1]);
    return w > 0 && h > 0 ? w * h : 0;
  }
  function area(a) { return a[2] * a[3]; }
  function iou(a, b) { var i = inter(a, b); return i / (area(a) + area(b) - i); }
  function overlapMin(a, b) { return inter(a, b) / Math.min(area(a), area(b)); }

  // ---------- lanes ----------
  function laneX0(l) { return l.p[0][0]; }
  function laneX1(l) { return l.p[l.p.length - 1][0]; }
  function laneY(l, x) {
    var p = l.p;
    if (x <= p[0][0]) return p[0][1];
    for (var i = 1; i < p.length; i++) {
      if (x <= p[i][0]) { var t = (x - p[i - 1][0]) / (p[i][0] - p[i - 1][0]); return p[i - 1][1] + (p[i][1] - p[i - 1][1]) * t; }
    }
    return p[p.length - 1][1];
  }
  function laneLen(l, x, scale) {
    var p = l.p, L = l.L, v;
    if (L) {  // a joined lane: a car length at every point
      v = L[L.length - 1];
      if (x <= p[0][0]) v = L[0];
      else for (var i = 1; i < p.length; i++) {
        if (x <= p[i][0]) { v = L[i - 1] + (L[i] - L[i - 1]) * (x - p[i - 1][0]) / (p[i][0] - p[i - 1][0]); break; }
      }
      return v * (scale || 1);
    }
    var t = (x - laneX0(l)) / (laneX1(l) - laneX0(l));
    return (l.l0 + (l.l1 - l.l0) * Math.min(1, Math.max(0, t))) * (scale || 1);
  }
  // The owner may draw one kerb as several pieces (to set the car size along
  // it). Pieces of the same kind that meet are analysed as one lane, so a free
  // place across a joint is not cut in two.
  function joinLanes(list) {
    var out = [];
    list.slice().sort(function (a, b) { return laneX0(a) - laneX0(b); }).forEach(function (l) {
      var pts = l.p, lens = l.L || pts.map(function (pt) { return laneLen(l, pt[0]); });
      for (var i = 0; i < out.length; i++) {
        var m = out[i], end = m.p[m.p.length - 1], dx = pts[0][0] - end[0];
        if (m.k !== l.k || !m.y !== !l.y || dx < -0.02 || dx > 0.015 || Math.abs(pts[0][1] - end[1]) > 0.015) continue;
        pts.forEach(function (pt, j) {
          var last = m.p[m.p.length - 1];
          if (pt[0] <= last[0] + 0.002) { m.L[m.L.length - 1] = Math.min(m.L[m.L.length - 1], lens[j]); return; }
          m.p.push(pt); m.L.push(lens[j]);
        });
        if (l.o) m.o = (m.o || []).concat(l.o);
        return;
      }
      out.push({ c: l.c, k: l.k, y: l.y ? true : undefined, p: pts.slice(), L: lens.slice(), o: l.o ? l.o.slice() : undefined });
    });
    return out;
  }
  // visible height of a car standing on the lane, from its length along the lane
  function carH(l, len, aspect) { return l.k === 'p' ? len * aspect / 2.3 : len * aspect * 0.8; }

  // ---------- automatic markup ----------
  // A camera nobody has marked up is marked from the cars seen on it. Every
  // check adds the cars it saw to "seen" ([x, y, w, h, times seen]); parked
  // cars come back to the same place, passing ones don't. Rows of such places
  // become lanes, and the gaps between them are the places to find free.
  var AUTO_MIN_CARS = 3, SEEN_MAX = 160;
  function mergeSeen(seen, cars) {
    var out = (seen || []).map(function (s) { return s.slice(); }), hit = {};
    cars.forEach(function (c) {
      if (c[3] < NEAR_H || c[1] + c[3] < 0.2) return;
      for (var i = 0; i < out.length; i++) {
        if (!hit[i] && iou(out[i], c) > 0.4) {
          var n = out[i][4] || 1, k = 1 / (n + 1);
          for (var j = 0; j < 4; j++) out[i][j] = out[i][j] * (1 - k) + c[j] * k;
          out[i][4] = Math.min(99, n + 1); hit[i] = 1;
          return;
        }
      }
      out.push([c[0], c[1], c[2], c[3], 1]); hit[out.length - 1] = 1;
    });
    // the list is bounded: places seen once and long ago go first
    if (out.length > SEEN_MAX) {
      var idx = out.map(function (s, i) { return i; }).sort(function (a, b) { return (out[b][4] || 1) - (out[a][4] || 1) || b - a; });
      out = idx.slice(0, SEEN_MAX).sort(function (a, b) { return a - b; }).map(function (i) { return out[i]; });
    }
    return out.map(function (s) { return s.slice(0, 4).map(function (v) { return Math.round(v * 1000) / 1000; }).concat([s[4] || 1]); });
  }
  // checks: how many checks fed "seen". After a few, only places seen at least
  // twice count, so a car driving past does not draw a lane across the road.
  function autoLanes(seen, aspect, checks) {
    var minN = (checks || 1) >= 3 ? 2 : 1;
    var boxes = (seen || []).filter(function (s) { return (s[4] || 1) >= minN && s[3] >= NEAR_H && s[2] < 0.5; });
    boxes.sort(function (a, b) { return (a[0] + a[2] / 2) - (b[0] + b[2] / 2); });
    var rows = [];
    boxes.forEach(function (b) {
      var cx = b[0] + b[2] / 2, yb = b[1] + b[3], best = null, bd = 1e9;
      rows.forEach(function (r) {
        var e = r[r.length - 1], ex = e[0] + e[2] / 2, ey = e[1] + e[3];
        var dx = cx - ex, dy = Math.abs(yb - ey), size = Math.max(e[2], b[2]), hh = Math.max(e[3], b[3]);
        // the same row: next along, about the same depth and size
        if (dx < size * 0.2 || dx > size * 2.6 || dy > hh * 0.45) return;
        if (b[3] > e[3] * 1.8 || e[3] > b[3] * 1.8) return;
        var d = dy / hh + dx / size * 0.3;
        if (d < bd) { bd = d; best = r; }
      });
      if (best) best.push(b); else rows.push([b]);
    });
    var out = [];
    rows.forEach(function (r) {
      if (r.length < 2) return;
      var ratios = r.map(function (b) { return b[2] * aspect / b[3]; });
      var k = median(ratios) >= 1.9 ? 'p' : 'f';
      var pts = [[r[0][0], r[0][1] + r[0][3]]];
      r.forEach(function (b) { pts.push([b[0] + b[2] / 2, b[1] + b[3]]); });
      var e = r[r.length - 1];
      pts.push([e[0] + e[2], e[1] + e[3]]);
      // fewer points: average neighbours so the line is smooth
      while (pts.length > 8) {
        var m = [];
        for (var i = 0; i < pts.length; i += 2) {
          if (i === 0 || i + 1 >= pts.length) { m.push(pts[i]); if (i + 1 === pts.length - 1) m.push(pts[i + 1]); continue; }
          m.push([(pts[i][0] + pts[i + 1][0]) / 2, (pts[i][1] + pts[i + 1][1]) / 2]);
        }
        pts = m;
      }
      var clean = [];
      pts.forEach(function (pt) {
        var q = [Math.round(Math.min(1, Math.max(0, pt[0])) * 1000) / 1000, Math.round(Math.min(1, Math.max(0, pt[1])) * 1000) / 1000];
        if (!clean.length || q[0] > clean[clean.length - 1][0] + 0.004) clean.push(q);
      });
      if (clean.length < 2) return;
      // car length along the lane at both ends: a straight fit of the box
      // widths over x, kept near the typical size of this row
      var ws = r.map(function (b) { return b[2]; }), mw = median(ws);
      var n = r.length, sx = 0, sy = 0, sxx = 0, sxy = 0;
      r.forEach(function (b) { var x = b[0] + b[2] / 2; sx += x; sy += b[2]; sxx += x * x; sxy += x * b[2]; });
      var den = n * sxx - sx * sx, slope = Math.abs(den) > 1e-9 ? (n * sxy - sx * sy) / den : 0, icpt = (sy - slope * sx) / n;
      var lenAt = function (x) { return Math.round(Math.min(mw * 1.5, Math.max(mw * 0.67, (icpt + slope * x) * 0.95)) * 1000) / 1000; };
      var lane = { k: k, p: clean, l0: lenAt(clean[0][0]), l1: lenAt(clean[clean.length - 1][0]) };
      // a short row is a weak guess: its places are "probably free"
      if (r.length < 4) lane.y = true;
      out.push(lane);
    });
    return out;
  }

  // ---------- progress bar ----------
  function progress(text, frac, etaSec) {
    loadBox.hidden = false;
    loadText.textContent = text;
    loadBar.style.width = Math.round(Math.max(0, Math.min(1, frac)) * 100) + '%';
    loadEta.textContent = etaSec == null ? '' : etaSec < 1.5 ? 'почти готово' : 'осталось ≈ ' + Math.ceil(etaSec) + ' с';
  }
  function progressDone() { loadBox.hidden = true; }

  // ---------- the neural network (YOLOX-tiny, Apache-2.0) ----------
  // Downloads the model and the runtime with a progress bar. The browser keeps
  // both in its cache, so this happens once per browser, not on every visit.
  function fetchBytes(url, onBytes) {
    return fetch(url).then(function (r) {
      if (!r.ok) throw new Error('не загрузилось: ' + url.split('/').pop());
      var size = +(r.headers.get('X-Size') || 0);
      if (!r.body || !r.body.getReader) return r.arrayBuffer().then(function (b) { onBytes(b.byteLength, size || b.byteLength); return b; });
      var reader = r.body.getReader(), chunks = [], got = 0;
      return (function pump() {
        return reader.read().then(function (x) {
          if (x.done) {
            var out = new Uint8Array(got), off = 0;
            chunks.forEach(function (c) { out.set(c, off); off += c.length; });
            return out.buffer;
          }
          chunks.push(x.value); got += x.value.length; onBytes(got, size);
          return pump();
        });
      })();
    });
  }
  var modelPromise = null;
  function getModel() {
    if (modelPromise) return modelPromise;
    var t0 = Date.now(), got = { w: 0, m: 0 }, size = { w: 15e6, m: 20.2e6 }, shown = false;
    var tick = function () {
      var all = got.w + got.m, total = size.w + size.m, el = (Date.now() - t0) / 1000;
      if (!shown && el < 0.4) return; // from the cache: no bar at all
      shown = true;
      var speed = all / Math.max(el, 0.2);
      progress('Загружаю нейросеть для анализа парковки — только в первый раз', all / total, speed > 0 ? (total - all) / speed : null);
    };
    var timer = setInterval(tick, 250);
    var on = function (k) { return function (n, s) { got[k] = n; if (s) size[k] = s; }; };
    modelPromise = Promise.all([fetchBytes(ORT_DIR + 'ort-wasm-simd-threaded.wasm', on('w')), fetchBytes(MODEL_URL, on('m'))])
      .then(function (bin) {
        progress('Запускаю нейросеть…', 1, null);
        ort.env.wasm.wasmPaths = ORT_DIR;
        ort.env.wasm.wasmBinary = bin[0];
        ort.env.wasm.numThreads = self.crossOriginIsolated ? Math.max(1, Math.min(4, (navigator.hardwareConcurrency || 2) - 1)) : 1;
        return ort.InferenceSession.create(new Uint8Array(bin[1]), { executionProviders: ['wasm'], graphOptimizationLevel: 'all' });
      })
      .finally(function () { clearInterval(timer); })
      .catch(function (e) { modelPromise = null; progressDone(); throw e; });
    return modelPromise;
  }

  // One tile through the network: letterbox to 416x416 (grey padding, BGR,
  // 0..255 as YOLOX expects), then decode boxes from the three grids.
  var netCanvas = document.createElement('canvas');
  netCanvas.width = netCanvas.height = NET;
  var netCtx = netCanvas.getContext('2d', { willReadFrequently: true });
  function runTile(session, img, t, minScore) {
    var r = NET / Math.max(t[2], t[3]);
    netCtx.fillStyle = 'rgb(114,114,114)'; netCtx.fillRect(0, 0, NET, NET);
    netCtx.drawImage(img, t[0], t[1], t[2], t[3], 0, 0, t[2] * r, t[3] * r);
    var px = netCtx.getImageData(0, 0, NET, NET).data, n = NET * NET, data = new Float32Array(3 * n);
    for (var i = 0; i < n; i++) { data[i] = px[i * 4 + 2]; data[n + i] = px[i * 4 + 1]; data[2 * n + i] = px[i * 4]; }
    var feeds = {}; feeds[session.inputNames[0]] = new ort.Tensor('float32', data, [1, 3, NET, NET]);
    return session.run(feeds).then(function (res) {
      var o = res[session.outputNames[0]].data, stride = 85, out = [], row = 0;
      [8, 16, 32].forEach(function (st) {
        var g = NET / st;
        for (var gy = 0; gy < g; gy++) for (var gx = 0; gx < g; gx++, row++) {
          var k = row * stride, obj = o[k + 4];
          if (obj < minScore) continue;
          var best = -1, bs = 0;
          for (var c = 0; c < 80; c++) { var v = o[k + 5 + c]; if (v > bs) { bs = v; best = c; } }
          var score = obj * bs;
          if (score < minScore || (best !== PERSON && !VEHICLES[best])) continue;
          var cx = (o[k] + gx) * st, cy = (o[k + 1] + gy) * st, w = Math.exp(o[k + 2]) * st, h = Math.exp(o[k + 3]) * st;
          out.push({ cls: best === PERSON ? 'person' : 'car', score: score, bbox: [(cx - w / 2) / r, (cy - h / 2) / r, w / r, h / r] });
        }
      });
      return nms(out, 0.5);
    });
  }
  function nms(list, thr) {
    list.sort(function (a, b) { return b.score - a.score; });
    var keep = [];
    list.forEach(function (d) {
      for (var i = 0; i < keep.length; i++) if (keep[i].cls === d.cls && iou(keep[i].bbox, d.bbox) > thr) return;
      keep.push(d);
    });
    return keep;
  }

  // Tiles: the whole lower frame (large and small) plus close-up strips along
  // every lane, so cars on the lanes are seen big enough not to be missed.
  function tilesFor(W, H, camLanes) {
    var tiles = [], top = H * 0.22;
    [[2, 1], [4, 2]].forEach(function (g) {  // the 4x2 tiles are about native size for a 416 input
      var cols = g[0], rows = g[1], tw = W / cols, th = (H - top) / rows;
      for (var r = 0; r < rows; r++) for (var k = 0; k < cols; k++) {
        var sx = Math.max(0, k * tw - tw * 0.18), sy = Math.max(top, top + r * th - th * 0.18);
        var ex = Math.min(W, (k + 1) * tw + tw * 0.18), ey = Math.min(H, top + (r + 1) * th + th * 0.18);
        tiles.push({ r: [sx, sy, ex - sx, ey - sy], score: MIN_SCORE });
      }
    });
    var A = W / H;
    camLanes.forEach(function (l) {
      var x0 = laneX0(l), x1 = laneX1(l), yTop = 1, yBot = 0, maxLen = 0;
      for (var i = 0; i <= 20; i++) {
        var x = x0 + (x1 - x0) * i / 20, y = laneY(l, x), len = laneLen(l, x);
        yTop = Math.min(yTop, y - carH(l, len, A) * 1.5); yBot = Math.max(yBot, y + 0.04); maxLen = Math.max(maxLen, len);
      }
      yTop = Math.max(0, yTop); yBot = Math.min(1, yBot);
      var bh = (yBot - yTop) * H, tw = Math.min(W, Math.max(bh * 1.5, maxLen * W * 1.5, 320));
      var sx0 = Math.max(0, (x0 - maxLen * 0.6) * W), sx1 = Math.min(W, (x1 + maxLen * 0.6) * W);
      var step = tw * 0.7;
      for (var sx = sx0; ; sx += step) {
        var ex = Math.min(sx1, sx + tw), s0 = Math.max(sx0, ex - tw);
        tiles.push({ r: [s0, yTop * H, ex - s0, bh], score: LANE_SCORE });
        if (ex >= sx1) break;
      }
    });
    return tiles;
  }

  function detectFrame(session, img, camLanes, onTile) {
    var W = img.naturalWidth, H = img.naturalHeight;
    var tiles = tilesFor(W, H, camLanes), raw = [], people = [], weak = [], all = [], done = 0;
    return tiles.reduce(function (p, tile) {
      return p.then(function () {
        var t = tile.r;
        return runTile(session, img, t, WEAK_SCORE).then(function (preds) {
          preds.forEach(function (pr) {
            var bb = pr.bbox, b = [(t[0] + bb[0]) / W, (t[1] + bb[1]) / H, bb[2] / W, bb[3] / H];
            // unsure "maybe a car" (rain, glare, darkness): never drawn, but no
            // free place may be shown on top of it
            if (pr.cls === 'car') all.push(b);
            if (pr.score < tile.score) { if (pr.cls === 'car') weak.push(b); return; }
            if (pr.cls === 'person') { people.push(b); return; }
            // a box touching an inner tile edge is a cut-off car: another tile sees it whole
            var eps = 3 * Math.max(t[2], t[3]) / NET;
            var cut = (bb[0] < eps && t[0] > 1) || (bb[0] + bb[2] > t[2] - eps && t[0] + t[2] < W - 1) ||
              (bb[1] < eps && t[1] > 1) || (bb[1] + bb[3] > t[3] - eps && t[1] + t[3] < H - 1);
            raw.push({ b: b, s: pr.score, cut: cut });
          });
          if (onTile) onTile(++done, tiles.length);
        });
      });
    }, Promise.resolve()).then(function () { return { cars: mergeBoxes(raw, W / H), people: people, weak: weak, all: all }; });
  }

  function mergeBoxes(raw, aspect) {
    // real cars are at most ~3x wider than tall; wider boxes are several cars merged
    raw = raw.filter(function (r) { return r.b[2] < 0.5 && r.b[3] < 0.55 && (r.b[2] * aspect) / r.b[3] <= 3.3; });
    // a box swallowing two or more separate whole cars side by side is a false union
    raw = raw.filter(function (r) {
      var inner = raw.filter(function (o) {
        if (o === r || o.cut) return false;
        var ra = area(o.b) / area(r.b);
        // cars further back show through a big near car's box: only cars
        // standing at the same depth (bottoms close) make a false union
        var sameDepth = Math.abs((o.b[1] + o.b[3]) - (r.b[1] + r.b[3])) < r.b[3] * 0.25;
        return ra > 0.004 && ra < 0.6 && sameDepth && overlapMin(o.b, r.b) > 0.85;
      });
      for (var i = 0; i < inner.length; i++) for (var j = i + 1; j < inner.length; j++) {
        var a = inner[i].b, b = inner[j].b;
        if (iou(a, b) < 0.15 && Math.abs((a[0] + a[2] / 2) - (b[0] + b[2] / 2)) > r.b[2] * 0.35) return false;
      }
      return true;
    });
    // perspective check: much taller than cars at the same depth = several distant cars
    var solid = raw.filter(function (r) { return !r.cut; });
    raw = raw.filter(function (r) {
      var bottom = r.b[1] + r.b[3], hs = [];
      solid.forEach(function (o) {
        if (o !== r && Math.abs(o.b[1] + o.b[3] - bottom) < 0.04 && overlapMin(o.b, r.b) < 0.5) hs.push(o.b[3]);
      });
      return hs.length < 2 || r.b[3] <= median(hs) * 2.2;
    });
    raw = raw.filter(function (r) { return r.b[3] >= NEAR_H; });
    raw.sort(function (a, b) { return (a.cut - b.cut) || (b.s - a.s); });
    var out = [];
    raw.forEach(function (r) {
      for (var i = 0; i < out.length; i++) {
        if (iou(out[i].b, r.b) > 0.4 || overlapMin(out[i].b, r.b) > 0.7) {
          if (!r.cut && area(r.b) > area(out[i].b) && r.s > out[i].s * 0.6) out[i] = r;
          return;
        }
      }
      if (!r.cut) out.push(r);
    });
    return out.map(function (r) { return r.b; });
  }

  // ---------- free places along a lane ----------
  // Every point of the lane is: taken (a car stands there), hidden (something
  // closer to the camera covers it, so we can't know) or free. A free stretch
  // counts only for as many whole cars as really fit into it.
  function analyzeLane(l, cars, people, aspect, weak, all) {
    var x0 = laneX0(l) < EDGE_SNAP ? 0 : laneX0(l), x1 = laneX1(l) > 1 - EDGE_SNAP ? 1 : laneX1(l);
    var clampX = function (x) { return Math.min(x1, Math.max(x0, x)); };
    var onLane = function (b) {
      var xc = clampX(b[0] + b[2] / 2);
      return Math.abs(b[1] + b[3] - laneY(l, xc)) < Math.max(carH(l, laneLen(l, xc), aspect) * 0.6, 0.03);
    };
    var attached = [], others = [];
    cars.forEach(function (c) {
      var xc = c[0] + c[2] / 2, yb = c[1] + c[3];
      if (c[0] + c[2] < x0 || c[0] > x1) { others.push(c); return; }
      var xcl = Math.min(x1, Math.max(x0, xc));
      var eh = carH(l, laneLen(l, xcl), aspect), d = yb - laneY(l, xcl);
      if (Math.abs(d) < Math.max(eh * 0.5, 0.025) && c[3] > eh * 0.4 && c[3] < eh * 2.5) attached.push(c);
      else others.push(c);
    });
    // Along the kerb neighbours barely overlap. A box mostly covering another
    // one is the same car seen twice or a car further back: keep the box whose
    // bottom edge sits closer to the lane.
    if (l.k === 'p') {
      var off = function (c) { var xc = Math.min(x1, Math.max(x0, c[0] + c[2] / 2)); return Math.abs(c[1] + c[3] - laneY(l, xc)); };
      attached = attached.filter(function (c) {
        return !attached.some(function (o) { return o !== c && overlapMin(o, c) > 0.45 && iou(o, c) > 0.2 && off(o) < off(c); });
      });
    }
    // calibrate the car size of this lane from cars standing on it right now
    var scale = 1;
    // Calibration may only shrink the marked car size: detected boxes are often
    // wider than the car (shadows, angle), and growing spots hides real places.
    if (l.k === 'p') {
      var ratios = attached.map(function (c) { return c[2] / laneLen(l, clampX(c[0] + c[2] / 2)); });
      if (ratios.length >= 2) scale = Math.min(1.0, Math.max(0.7, median(ratios)));
    }
    // What part of the lane each car takes. Along the kerb: its whole box.
    // Nose or tail to the camera: the box also holds the body going away from
    // the camera, and off the middle of the picture that body leans over the
    // neighbour place. On the lane such a car takes only its own width, at the
    // side of the box facing the frame edge (depth runs to the middle).
    var foot = function (b) {
      var w = laneLen(l, clampX(b[0] + b[2] / 2));
      if (l.k === 'p' || b[2] <= w) return [b[0], b[0] + b[2]];
      var t = Math.min(1, Math.max(-1, (b[0] + b[2] / 2 - 0.5) / 0.35));
      var mid = b[0] + b[2] / 2 + t * (b[2] - w) / 2;
      return [mid - w / 2, mid + w / 2];
    };
    var spans = attached.map(function (c) {
      var f = foot(c), box = [c[0], c[0] + c[2]];
      if (f[0] === box[0] && f[1] === box[1]) return box;
      // another "maybe a car" (even a weak or merged one) standing in the part
      // freed from the box: keep the whole box taken
      var freed = f[0] > box[0] ? [box[0], f[0]] : [f[1], box[1]];
      var other = (all || []).some(function (o) {
        if (!onLane(o)) return false;
        var of = foot(o), oc = (of[0] + of[1]) / 2;
        return oc > freed[0] && oc < freed[1];
      });
      return other ? box : f;
    });
    // a person is narrow: only the middle of the box can hide a car behind
    var occluders = others.concat(people.map(function (b) { return [b[0] + b[2] * 0.25, b[1], b[2] * 0.5, b[3]]; }));
    // A car seen only up to a pillar most likely goes on behind it: count the
    // rest of a whole car on the other side as taken too.
    var through = [];
    (l.o || []).forEach(function (oc) {
      var s0 = oc[0], s1 = oc[1];
      cars.forEach(function (c) {
        var edgeR = c[0] + c[2], edgeL = c[0], yb = c[1] + c[3];
        var near = function (x) { var xc = Math.min(x1, Math.max(x0, x)); return Math.abs(yb - laneY(l, xc)) < Math.max(carH(l, laneLen(l, xc), aspect) * 0.6, 0.03); };
        // a car already seen whole does not go on behind the pillar
        var whole = function (x) { return c[2] >= laneLen(l, Math.min(x1, Math.max(x0, x)), scale) * 0.8; };
        if (Math.abs(edgeR - s0) < 0.035 && near(s0) && !whole(s0)) {
          // at least half a car: the visible part may be the car's narrow end
          var Lr = laneLen(l, Math.min(x1, Math.max(x0, s1))), rest = Math.max(Lr - c[2] - (s1 - s0), Lr * 0.5);
          through.push([s1, s1 + rest]);
        }
        if (Math.abs(edgeL - s1) < 0.035 && near(s1) && !whole(s1)) {
          var Ll = laneLen(l, Math.min(x1, Math.max(x0, s0))), restL = Math.max(Ll - c[2] - (s1 - s0), Ll * 0.5);
          through.push([s0 - restL, s0]);
        }
      });
    });
    var state = new Array(SAMPLES + 1);
    for (var i = 0; i <= SAMPLES; i++) {
      var x = x0 + (x1 - x0) * i / SAMPLES, y = laneY(l, x), h = carH(l, laneLen(l, x, scale), aspect), st = 0;
      for (var a = 0; a < spans.length && !st; a++) if (x >= spans[a][0] && x <= spans[a][1]) st = 1;
      for (var t = 0; t < through.length && !st; t++) if (x >= through[t][0] && x <= through[t][1]) st = 1;
      for (var m = 0; l.o && m < l.o.length && !st; m++) if (x >= l.o[m][0] && x <= l.o[m][1]) st = 2;
      for (var o = 0; o < occluders.length && !st; o++) {
        var b = occluders[o];
        // closer to the camera (lower bottom edge) and covering the car body here
        // (a car here would still show its upper part above a lower one in front)
        if (x >= b[0] && x <= b[0] + b[2] && b[1] + b[3] > y + 0.01 && b[1] < y - h * HIDE_COVER) st = 2;
      }
      state[i] = st;
    }
    var spots = [], hidden = [];
    // a margin on top of the car size: when in doubt, rather one place less
    // (cars nose to the camera stand about 1.35 of their width apart: the gap
    // between two neighbours is ~0.35, one empty place between them ~1.7)
    var need = l.k === 'p' ? 1.12 : 1.15;
    var run = -1;
    for (var j = 0; j <= SAMPLES + 1; j++) {
      var free = j <= SAMPLES && state[j] === 0;
      if (free && run < 0) run = j;
      if (!free && run >= 0) {
        var a0 = x0 + (x1 - x0) * run / SAMPLES, a1 = x0 + (x1 - x0) * (j - 1) / SAMPLES;
        // only what is seen counts. Next to a hidden stretch (a pillar, a car in
        // front) a car may stand partly behind it: places there are only
        // "probably free", like at the frame edge.
        var hidL = run > 0 && state[run - 1] === 2, hidR = j <= SAMPLES && state[j] === 2;
        // A lane running out of the frame: the free stretch goes on behind the
        // edge. A car standing mostly outside may be missed by the network, so
        // keep a little off the edge, and off any "maybe a car" touching it.
        var atL = run === 0 && x0 === 0, atR = j > SAMPLES && x1 === 1;
        if (atL || atR) {
          (all || []).forEach(function (o) {
            if (!onLane(o)) return;
            if (atL && o[0] < 0.02) a0 = Math.max(a0, o[0] + o[2]);
            if (atR && o[0] + o[2] > 0.98) a1 = Math.min(a1, o[0]);
          });
          if (atL) a0 += laneLen(l, a0, scale) * EDGE_KEEP;
          if (atR) a1 -= laneLen(l, a1, scale) * EDGE_KEEP;
        }
        // the kerb goes on behind the edge: there is room to park even if a
        // twentieth of the car would stand outside the picture
        var nd = atL || atR ? 0.95 : need, nearHidden = hidL || hidR;
        // pack whole cars one by one (they get smaller further away), then spread the slack
        var slots = [], steps = [], loose = [], x = a0;
        while (true) {
          var sl = laneLen(l, clampX(x + laneLen(l, clampX(x), scale) / 2), scale);
          if (x + sl * nd > a1 + 1e-9) break;
          slots.push(sl); steps.push(sl * nd); x += sl * nd;
        }
        // Whole places with the margin are packed; the rest of the stretch may
        // still hold one more car without it: that one is "probably free".
        if (slots.length) {
          var sr = laneLen(l, clampX(x + (a1 - x) / 2), scale), endT = atR ? TIGHT_EDGE : hidR ? TIGHT_HIDDEN : TIGHT;
          if (a1 - x >= Math.max(sr, laneLen(l, clampX(x + (a1 - x) / 2))) * endT) {
            loose[slots.length] = true; slots.push(Math.min(sr, a1 - x)); steps.push(a1 - x); x = a1;
          }
        }
        // Not quite the margin, but a car fits: "probably free" (yellow).
        var tight = false;
        if (!slots.length) {
          var ml = laneLen(l, clampX((a0 + a1) / 2), scale);
          // the owner's car size is the floor here: on a wide-angle camera the
          // cars seen nearby can make the calibrated size too small
          var mo = atL || atR ? ml : Math.max(ml, laneLen(l, clampX((a0 + a1) / 2)));
          if (a1 - a0 >= mo * (atL || atR ? TIGHT_EDGE : nearHidden ? TIGHT_HIDDEN : TIGHT)) { slots.push(Math.min(ml, a1 - a0)); steps.push(a1 - a0); x = a1; tight = true; }
        }
        var gap = slots.length ? (a1 - x) / (slots.length + 1) : 0, pos = a0 + gap;
        slots.forEach(function (sl, si) {
          var cx = Math.min(1, Math.max(0, pos + steps[si] / 2)), sh = carH(l, sl, aspect), cy = laneY(l, clampX(cx));
          var sx0 = cx - sl / 2, sx1 = cx + sl / 2;
          if ((atL && si === 0) || (atR && si === slots.length - 1)) { sx0 = Math.max(0.005, sx0); sx1 = Math.min(0.995, sx1); }
          var spot = [sx0, cy - sh, sx1 - sx0, sh];
          // only the place at the frame edge is cut by it; the rest of the
          // stretch is seen whole
          var byEdge = (atL && si === 0) || (atR && si === slots.length - 1);
          if (byEdge) spot.edge = true;
          // yellow: tight, cut by the frame edge, or on a stretch the owner
          // marked as one where a car may get in the way of others
          var byHidden = (hidL && si === 0) || (hidR && si === slots.length - 1);
          if (tight || loose[si] || byEdge || byHidden || l.y) spot.maybe = true;
          spots.push(spot);
          pos += steps[si] + gap;
        });
        run = -1;
      }
      if (j <= SAMPLES && state[j] === 2) hidden.push(x0 + (x1 - x0) * j / SAMPLES);
    }
    // drop places that touch the frame edge or sit on an unsure "maybe a car";
    // a place found only by narrowing cars standing nose to the camera must
    // still be at least partly clear of their whole boxes
    spots = spots.filter(function (b) {
      if (!b.edge && (b[0] < 0.01 || b[0] + b[2] > 0.99)) return false;
      if (l.k !== 'p') {
        var clear = 0;
        for (var k = 0; k <= 20; k++) {
          var sx = b[0] + b[2] * k / 20;
          if (!attached.some(function (c) { return sx >= c[0] && sx <= c[0] + c[2]; })) clear++;
        }
        if (clear < 9) return false;
      }
      // an unsure "maybe a car" (branches, glare) over the place: covering most
      // of it, the place is dropped; covering a part, it is only "probably free"
      var worst = 0;
      (weak || []).forEach(function (w) {
        if (w[2] > 0.5 || w[3] > 0.55) return;
        var ix = Math.max(0, Math.min(b[0] + b[2], w[0] + w[2]) - Math.max(b[0], w[0]));
        var iy = Math.max(0, Math.min(b[1] + b[3], w[1] + w[3]) - Math.max(b[1], w[1]));
        var wb = w[1] + w[3];
        if (wb > b[1] + b[3] * 0.4 && wb < b[1] + b[3] * 1.8) worst = Math.max(worst, ix * iy / (b[2] * b[3]));
      });
      if (worst > 0.6) return false;
      if (worst > 0.3) b.maybe = true;
      return true;
    });
    return { spots: spots, attached: attached, hidden: hidden, scale: scale };
  }

  // ---------- drawing ----------
  function draw(canvas, img, cars, results, camLanes) {
    var W = img.naturalWidth, H = img.naturalHeight, s = Math.min(1, 1280 / W);
    canvas.width = Math.round(W * s); canvas.height = Math.round(H * s);
    var ctx = canvas.getContext('2d'), cw = canvas.width, ch = canvas.height, lw = Math.max(1.5, cw / 640);
    ctx.drawImage(img, 0, 0, cw, ch);
    camLanes.forEach(function (l) { strokeLane(ctx, l, cw, ch, lw, 'rgba(255,216,74,.9)'); });
    ctx.lineWidth = lw; ctx.strokeStyle = 'rgba(255,255,255,.85)';
    // only cars that stand on the marked lanes; the rest of the frame is ignored
    results.forEach(function (r) { r.attached.forEach(function (b) { ctx.strokeRect(b[0] * cw, b[1] * ch, b[2] * cw, b[3] * ch); }); });
    var n = 0;
    results.forEach(function (r) {
      r.spots.forEach(function (b) {
        n++;
        var x = b[0] * cw, y = b[1] * ch, w = b[2] * cw, h = b[3] * ch, col = b.maybe ? '#f2c230' : '#3ccf6e';
        ctx.fillStyle = b.maybe ? 'rgba(242,194,48,.38)' : 'rgba(60,207,110,.40)'; ctx.fillRect(x, y, w, h);
        ctx.lineWidth = lw * 1.5; ctx.strokeStyle = col; ctx.strokeRect(x, y, w, h);
        var rad = Math.max(9, Math.min(w, h) * 0.3);
        ctx.fillStyle = col; ctx.beginPath(); ctx.arc(x + w / 2, y + h / 2, rad, 0, Math.PI * 2); ctx.fill();
        ctx.fillStyle = b.maybe ? '#2e2400' : '#0b2a14'; ctx.font = 'bold ' + Math.round(rad * 1.2) + 'px Roboto, sans-serif';
        ctx.textAlign = 'center'; ctx.textBaseline = 'middle'; ctx.fillText(String(n), x + w / 2, y + h / 2 + 1);
      });
    });
  }
  function strokeLane(ctx, l, cw, ch, lw, color) {
    ctx.save(); ctx.setLineDash([lw * 5, lw * 4]); ctx.lineWidth = lw * 1.4; ctx.strokeStyle = color;
    ctx.beginPath();
    l.p.forEach(function (pt, i) { if (i) ctx.lineTo(pt[0] * cw, pt[1] * ch); else ctx.moveTo(pt[0] * cw, pt[1] * ch); });
    ctx.stroke(); ctx.restore();
  }

  // ---------- analysis ----------
  var running = false, timer = null, lastCars = {};
  function lanesOf(key, list) { return (list || lanes).filter(function (l) { return l.c === key; }); }
  function analysisLanes(key) { return joinLanes(lanesOf(key)); }

  function ago(sec) {
    if (sec < 60) return 'только что';
    var m = Math.round(sec / 60);
    if (m < 60) return m + ' ' + plural(m, 'минуту', 'минуты', 'минут') + ' назад';
    var h = Math.floor(m / 60);
    return h + ' ' + plural(h, 'час', 'часа', 'часов') + ' назад';
  }
  // No grand total: cameras overlap, so one place may be counted twice.
  function setStatus(_, text) { statusEl.textContent = text.charAt(0).toUpperCase() + text.slice(1); }
  // per camera: green "free" and, if any, yellow "probably free"
  function setCount(el, free, maybe) {
    // "3 свободных места | 1 вероятно свободно", "1 вероятно свободное" or "0 мест нет"
    var b = el.querySelector('.pk-count b'), sp = el.querySelector('.pk-count span');
    var onlyMaybe = !free && maybe;
    b.textContent = onlyMaybe ? maybe : free;
    b.classList.toggle('zero', !free && !maybe);
    b.classList.toggle('maybe', !!onlyMaybe);
    sp.textContent = onlyMaybe ? plural(maybe, 'вероятно свободное', 'вероятно свободных', 'вероятно свободных')
      : free ? plural(free, 'свободное место', 'свободных места', 'свободных мест') : 'мест нет';
    var m = el.querySelector('.pk-maybe');
    if (!(free && maybe)) { if (m) m.remove(); return; }
    if (!m) { m = document.createElement('span'); m.className = 'pk-maybe'; el.querySelector('.pk-count').appendChild(m); }
    m.textContent = '| ' + maybe + ' вероятно свободно';
  }

  function atTime(unix) { return new Date(unix * 1000).toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' }); }
  var refreshBtn = document.querySelector('.js-refresh');

  function cardHTML(inner) {
    return '<div class="pk-frame">' + inner + '<span class="badge"></span></div>' +
      '<div class="pk-info"><div class="pk-head"><h2></h2>' + '<button type="button" class="pk-report-btn js-report"><svg><use href="#i-flag"/></svg><span>Здесь ошибка</span></button>' + '</div><div class="pk-count"><b></b><span></span></div><div class="pk-sub"></div></div>';
  }
  function anyEditable() { return cams.some(function (c) { return c.edit; }); }
  function emptyText() {
    if (cams.some(needsTry)) return 'Нажмите «Обновить» — сайт сам найдёт среди ваших камер уличные, где видно машины, и разметит парковку.';
    if (!cams.length) return 'В вашем договоре Дом.ру нет камер.';
    return 'Среди ваших камер нет уличных, где видно машины.' + (anyEditable() ? ' Если парковка всё же видна, отметьте её вручную кнопкой «Разметка».' : '');
  }

  // Shows the shared results of the last checks (made by anyone who has the
  // camera) without new requests to the cameras.
  var lastState = null;
  function showShared(st) {
    lastState = st;
    var by = st.cams || {}, now = Date.now() / 1000, newest = 0, next = 0, running = false, canCheck = ADMIN;
    grid.innerHTML = '';
    selected.map(camByKey).filter(Boolean).forEach(function (c) {
      var s = by[c.camera] || {}, res = s.result;
      var el = document.createElement('article');
      el.className = 'pk-card';
      el.innerHTML = cardHTML('<img alt="">');
      el.dataset.key = c.key;
      el.querySelector('h2').textContent = c.name;
      if (res) {
        el.dataset.at = res.at;
        if (res.img) el.querySelector('img').src = res.img;
        el.querySelector('.badge').textContent = atTime(res.at);
        setCount(el, res.free, res.maybe || 0);
        newest = Math.max(newest, res.at);
      } else {
        el.querySelector('.badge').textContent = 'нет данных';
        el.querySelector('.pk-count b').textContent = '—';
        el.querySelector('.pk-count span').textContent = 'ещё не проверялась';
      }
      if (s.running_by) running = true;
      if (s.next_allowed) next = next ? Math.min(next, s.next_allowed) : s.next_allowed;
      else if (!s.running_by) canCheck = true;
      grid.appendChild(el);
    });
    if (cams.some(needsTry)) canCheck = true;
    var msg = '';
    if (newest) msg = 'проверка ' + ago(now - newest) + ' (в ' + atTime(newest) + ').';
    if (running) msg += ' Сейчас идёт новая проверка — обновите страницу через минуту.';
    else if (!canCheck && next) msg += ' Следующую проверку можно запустить в ' + atTime(next) + '.';
    if (!selected.length) statusEl.textContent = emptyText();
    else if (msg) setStatus(null, msg);
    else statusEl.textContent = 'Нажмите «Обновить», чтобы проверить парковку.';
    refreshBtn.disabled = !canCheck;
  }

  function loadState() {
    return fetch('/api/parking/state').then(function (r) { return r.json(); });
  }

  // Page entry: just the last shared results. A new check runs only by the button.
  function showLast() {
    loadState().then(showShared).catch(function (e) { statusEl.textContent = 'Не удалось получить данные: ' + e.message; });
  }
  function start() {
    if (running) return;
    var ids = cams.filter(function (c) { return selected.indexOf(c.key) >= 0 || needsTry(c); }).map(function (c) { return c.camera; });
    if (!ids.length) { statusEl.textContent = emptyText(); return; }
    fetch('/api/parking/claim', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ cams: ids }) })
      .then(function (r) { return r.json().then(function (j) { if (!r.ok) throw new Error(j.error || 'ошибка'); return j; }); })
      .then(function (j) {
        if (!j.cams || !j.cams.length) { return loadState().then(showShared); }
        analyze(j.token, j.cams);
      }).catch(function (e) { statusEl.textContent = 'Не удалось получить данные: ' + e.message; });
  }

  function frameJPEG(canvas) {
    var w = Math.min(1280, canvas.width), h = Math.round(canvas.height * w / canvas.width);
    var c = document.createElement('canvas'); c.width = w; c.height = h;
    c.getContext('2d').drawImage(canvas, 0, 0, w, h);
    var q = 0.78, url = c.toDataURL('image/jpeg', q);
    while (url.length > 690000 && q > 0.3) { q -= 0.1; url = c.toDataURL('image/jpeg', q); }
    return url.length > 690000 ? '' : url;
  }

  function setLanes(key, list) {
    lanes = lanes.filter(function (l) { return l.c !== key; }).concat(list.map(function (l) { return Object.assign({}, l, { c: key }); }));
  }

  function analyze(token, allowedIds) {
    if (running) return;
    var shared = [];
    var list = cams.filter(function (c) { return allowedIds.indexOf(c.camera) >= 0; });
    // cards: the street cameras now; a camera being tried gets one if cars are found
    var cards = {};
    grid.innerHTML = '';
    function addCard(c) {
      var el = document.createElement('article');
      el.className = 'pk-card';
      el.innerHTML = cardHTML('<canvas></canvas>');
      el.querySelector('.badge').textContent = 'ожидание';
      el.querySelector('.pk-count b').textContent = '—';
      el.dataset.key = c.key; el.dataset.at = Math.round(Date.now() / 1000);
      el.querySelector('h2').textContent = c.name;
      grid.appendChild(el);
      cards[c.key] = el;
      return el;
    }
    // cameras not in this check (checked by someone a moment ago) keep their shared result
    selected.forEach(function (k) {
      var c = camByKey(k);
      if (c && allowedIds.indexOf(c.camera) < 0) {
        var s = (lastState && lastState.cams && lastState.cams[c.camera]) || {}, res = s.result, el = addCard(c);
        el.querySelector('.pk-frame').innerHTML = '<img alt=""><span class="badge"></span>';
        if (res) { el.dataset.at = res.at; if (res.img) el.querySelector('img').src = res.img; el.querySelector('.badge').textContent = atTime(res.at); setCount(el, res.free, res.maybe || 0); }
      }
    });
    list.forEach(function (c) { if (selected.indexOf(c.key) >= 0) addCard(c); });
    running = true;
    statusEl.textContent = '';
    var total = 0, failed = 0, noLanes = 0, found = 0, tried = 0, t0 = 0;
    getModel().then(function (model) {
      t0 = Date.now();
      return list.reduce(function (p, c, idx) {
        return p.then(function () {
          var trying = selected.indexOf(c.key) < 0, el = cards[c.key];
          var step = function (d, n) {
            var frac = (idx + d / n) / list.length, sec = (Date.now() - t0) / 1000;
            progress((trying ? 'Ищу уличные камеры: ' : 'Ищу машины: ') + 'камера ' + (idx + 1) + ' из ' + list.length, frac, frac > 0.03 ? sec / frac - sec : null);
          };
          step(0, 1);
          if (el) el.querySelector('.badge').textContent = 'анализ…';
          return loadFrame(c).then(function (img) {
            return detectFrame(model, img, analysisLanes(c.key), step).then(function (det) {
              var aspect = img.naturalWidth / img.naturalHeight, mk = c.mk || {};
              lastCars[c.key] = det.cars;
              if (trying) {
                tried++;
                if (det.cars.length < AUTO_MIN_CARS) { return saveMarkup(c, { parking: false }).catch(function () {}); }
                // a street camera: mark it up from the cars standing there now
                found++;
                var seen0 = mergeSeen([], det.cars);
                mk = { parking: true, auto: true, seen: seen0, checks: 1, lanes: autoLanes(seen0, aspect, 1) };
                selected.push(c.key); setLanes(c.key, mk.lanes);
                saveMarkup(c, mk).catch(function (e) { console.warn('[parking] markup', e); });
                el = addCard(c);
              } else if (mk.auto && c.edit) {
                // automatic markup learns from every check
                var seen = mergeSeen(mk.seen, det.cars), checks = (mk.checks || 0) + 1, auto = autoLanes(seen, aspect, checks);
                setLanes(c.key, auto);
                saveMarkup(c, { parking: true, auto: true, seen: seen, checks: checks, lanes: auto }).catch(function (e) { console.warn('[parking] markup', e); });
              }
              var camLanes = analysisLanes(c.key), badge = el.querySelector('.badge');
              var results = camLanes.map(function (l) { return analyzeLane(l, det.cars, det.people, aspect, det.weak, det.all); });
              // someone right in front of the camera (at the intercom) covers the view
              var blocked = det.people.some(function (b) { return b[3] > BLOCK_H; });
              if (blocked) results.forEach(function (r) { r.spots = []; });
              el.querySelector('.pk-sub').textContent = blocked ? 'Камеру загородил человек — свободные места не считаю. Проверьте чуть позже.' : '';
              var free = 0, maybe = 0;
              results.forEach(function (r) { r.spots.forEach(function (b) { if (b.maybe) maybe++; else free++; }); });
              total += free;
              draw(el.querySelector('canvas'), img, det.cars, results, camLanes);
              badge.textContent = hhmm();
              if (!camLanes.length) {
                noLanes++;
                el.querySelector('.pk-count b').textContent = '—'; el.querySelector('.pk-count span').textContent = 'нет разметки';
              } else {
                setCount(el, free, maybe);
              }
              var carsN = results.reduce(function (s, r) { return s + r.attached.length; }, 0);
              if (camLanes.length) shared.push({ camera: c.camera, free: free, maybe: maybe, cars: carsN, img: frameJPEG(el.querySelector('canvas')) });
            });
          }).catch(function (e) {
            failed++;
            if (el) {
              el.querySelector('.badge').textContent = 'ошибка';
              el.querySelector('.pk-sub').textContent = 'Не удалось проверить: ' + e.message;
            }
            console.warn('[parking]', c.key, e);
          });
        });
      }, Promise.resolve());
    }).then(function () {
      progressDone();
      var parts = ['обновлено в ' + hhmm()];
      if (found) parts.push('найдено уличных камер: ' + found);
      if (failed) parts.push('не удалось проверить камер: ' + failed);
      if (noLanes) parts.push('без разметки камер: ' + noLanes);
      if (!selected.length) statusEl.textContent = emptyText();
      else setStatus(null, parts.join(' · ') + '.');
      if (token && shared.length) {
        return fetch('/api/parking/result', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ token: token, cams: shared }) })
          .then(function () { return loadState(); })
          .then(function (st) {
            lastState = st;
            var next = 0, can = ADMIN;
            selected.forEach(function (k) { var c = camByKey(k), s = c && st.cams && st.cams[c.camera]; if (!s) return; if (s.next_allowed) next = next ? Math.min(next, s.next_allowed) : s.next_allowed; else can = true; });
            if (!can && next) statusEl.appendChild(document.createTextNode(' Следующую проверку можно запустить в ' + atTime(next) + '.'));
            refreshBtn.disabled = !can;
          });
      }
    }).catch(function (e) {
      progressDone();
      statusEl.textContent = 'Не удалось запустить распознавание: ' + e.message;
      console.error('[parking]', e);
    }).finally(function () {
      running = false;
    });
  }

  refreshBtn.addEventListener('click', start);

  // ---------- full screen view of a picture ----------
  var viewer = $('pk-viewer'), viewerImg = $('pk-viewer-img');
  function openViewer(src, title) {
    viewerImg.src = src; viewerImg.alt = title || '';
    $('pk-viewer-title').textContent = title || '';
    viewer.hidden = false; document.body.classList.add('no-scroll');
  }
  function closeViewer() { viewer.hidden = true; viewerImg.src = ''; viewerImg.classList.remove('zoomed'); document.body.classList.remove('no-scroll'); }
  grid.addEventListener('click', function (e) {
    var rb = e.target.closest('.js-report');
    if (rb) { openReport(rb.closest('.pk-card')); return; }
    var frame = e.target.closest('.pk-frame');
    if (!frame) return;
    var card = frame.closest('.pk-card'), title = card.querySelector('h2').textContent;
    var img = frame.querySelector('img'), cv = frame.querySelector('canvas');
    if (img && img.src) openViewer(img.src, title);
    else if (cv && cv.width > 1) openViewer(cv.toDataURL('image/jpeg', 0.9), title);
  });
  viewerImg.addEventListener('click', function (e) { e.stopPropagation(); viewerImg.classList.toggle('zoomed'); });
  viewer.addEventListener('click', closeViewer);
  document.addEventListener('keydown', function (e) { if (e.key === 'Escape' && !viewer.hidden) closeViewer(); });

  // ---------- "here is a mistake": a point on the picture + what is wrong ----------
  var rep = $('pk-report'), repCanvas = $('pk-report-canvas'), repCard = null, repImg = null, repPts = [], REP_MAX = 5;
  function frameSource(card) {
    var img = card.querySelector('.pk-frame img'), cv = card.querySelector('.pk-frame canvas');
    if (img && img.src && img.naturalWidth) return img;
    if (cv && cv.width > 1) return cv;
    return null;
  }
  function drawReport() {
    var ctx = repCanvas.getContext('2d'), w = repCanvas.width, h = repCanvas.height;
    ctx.drawImage(repImg, 0, 0, w, h);
    var r = Math.max(14, w / 30);
    repPts.forEach(function (pt, i) {
      var x = pt[0] * w, y = pt[1] * h;
      ctx.lineWidth = Math.max(3, w / 220); ctx.strokeStyle = '#ff4646';
      ctx.beginPath(); ctx.arc(x, y, r, 0, Math.PI * 2); ctx.stroke();
      ctx.beginPath(); ctx.moveTo(x - r * 1.6, y); ctx.lineTo(x - r * 0.6, y); ctx.moveTo(x + r * 0.6, y); ctx.lineTo(x + r * 1.6, y);
      ctx.moveTo(x, y - r * 1.6); ctx.lineTo(x, y - r * 0.6); ctx.moveTo(x, y + r * 0.6); ctx.lineTo(x, y + r * 1.6); ctx.stroke();
      if (repPts.length > 1) {
        ctx.fillStyle = '#ff4646'; ctx.beginPath(); ctx.arc(x + r, y - r, r * 0.55, 0, Math.PI * 2); ctx.fill();
        ctx.fillStyle = '#fff'; ctx.font = 'bold ' + Math.round(r * 0.7) + 'px Roboto, sans-serif'; ctx.textAlign = 'center'; ctx.textBaseline = 'middle';
        ctx.fillText(String(i + 1), x + r, y - r); ctx.textAlign = 'start'; ctx.textBaseline = 'alphabetic';
      }
    });
    $('pk-report-count').textContent = repPts.length ? 'Отмечено мест: ' + repPts.length + (repPts.length >= REP_MAX ? ' (больше нельзя)' : '') : '';
  }
  function openReport(card) {
    var src = frameSource(card);
    if (!src) { toast('Дождитесь, пока камера проверится', true); return; }
    repCard = card; repImg = src; repPts = [];
    var W = src.naturalWidth || src.width, H = src.naturalHeight || src.height, s = Math.min(1, 960 / W);
    repCanvas.width = Math.round(W * s); repCanvas.height = Math.round(H * s);
    $('pk-report-title').textContent = card.querySelector('h2').textContent;
    $('pk-report-text').value = '';
    rep.querySelectorAll('#pk-reasons .chip').forEach(function (c) { c.classList.remove('on'); });
    rep.querySelectorAll('input[name=kind]').forEach(function (r, i) { r.checked = i === 0; });
    $('pk-report-err').textContent = '';
    drawReport();
    rep.hidden = false; document.body.classList.add('no-scroll');
  }
  function closeReport() { rep.hidden = true; repImg = null; document.body.classList.remove('no-scroll'); }
  repCanvas.addEventListener('click', function (e) {
    var r = repCanvas.getBoundingClientRect();
    var pt = [Math.min(1, Math.max(0, (e.clientX - r.left) / r.width)), Math.min(1, Math.max(0, (e.clientY - r.top) / r.height))];
    // tap on an existing mark removes it, elsewhere adds a new one
    var rad = Math.max(14, repCanvas.width / 30) / repCanvas.width * 1.3, hit = -1;
    repPts.forEach(function (q, i) { if (Math.hypot(q[0] - pt[0], (q[1] - pt[1]) * r.height / r.width) < rad) hit = i; });
    if (hit >= 0) repPts.splice(hit, 1);
    else if (repPts.length < REP_MAX) repPts.push(pt);
    else { $('pk-report-err').textContent = 'Можно отметить не больше ' + REP_MAX + ' мест'; return; }
    $('pk-report-err').textContent = '';
    drawReport();
  });
  rep.querySelectorAll('.js-report-close').forEach(function (b) { b.addEventListener('click', closeReport); });
  rep.addEventListener('click', function (e) { if (e.target === rep) closeReport(); });
  document.addEventListener('keydown', function (e) { if (e.key === 'Escape' && !rep.hidden) closeReport(); });
  $('pk-report-send').addEventListener('click', function () {
    var kind = rep.querySelector('input[name=kind]:checked').value, text = $('pk-report-text').value.trim();
    if (kind !== 'other' && !repPts.length) { $('pk-report-err').textContent = 'Нажмите на снимке, где именно ошибка'; return; }
    if (kind === 'other' && !repPts.length && !text) { $('pk-report-err').textContent = 'Отметьте место на снимке или напишите, что не так'; return; }
    var q = 0.75, url = repCanvas.toDataURL('image/jpeg', q);
    while (url.length > 290000 && q > 0.3) { q -= 0.1; url = repCanvas.toDataURL('image/jpeg', q); }
    var btn = this; btn.disabled = true;
    fetch('/api/parking/report', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({
      cam: repCard.dataset.key, kind: kind, points: repPts.map(function (q) { return [Math.round(q[0] * 1000) / 1000, Math.round(q[1] * 1000) / 1000]; }),
      comment: text, result_at: +repCard.dataset.at || 0, img: url
    }) }).then(function (r) {
      return r.json().then(function (j) { if (!r.ok) throw new Error(j.error || 'ошибка'); });
    }).then(function () { closeReport(); toast('Спасибо! Сообщение отправлено, разметку поправим'); })
      .catch(function (e) { $('pk-report-err').textContent = 'Не отправилось: ' + e.message; })
      .then(function () { btn.disabled = false; });
  });

  // ---------- lane editor (the owner only) ----------
  if ($('pk-settings') && anyEditable()) setupEditor();
  else if (document.querySelector('.js-setup')) document.querySelector('.js-setup').hidden = true;
  function setupEditor() {
  var settings = $('pk-settings'), camSel = $('pk-cam'), camOn = $('pk-cam-on'), kindSel = $('pk-kind');
  var drawCanvas = $('pk-draw'), hint = $('pk-hint'), laneList = $('pk-lanes');
  var draftLanes = [], draftSel = [], frameImg = null, drawing = null, drawMode = 'lane';

  cams.filter(function (c) { return c.edit; }).forEach(function (c) {
    var o = document.createElement('option');
    o.value = c.key; o.textContent = c.name;
    camSel.appendChild(o);
  });

  function redraw() {
    if (!frameImg) return;
    var ctx = drawCanvas.getContext('2d'), cw = drawCanvas.width, ch = drawCanvas.height, lw = Math.max(1.5, cw / 640);
    ctx.drawImage(frameImg, 0, 0, cw, ch);
    lanesOf(camSel.value, draftLanes).forEach(function (l, i) {
      strokeLane(ctx, l, cw, ch, lw, l.y ? '#ff8a3d' : '#ffd84a');
      ctx.fillStyle = '#ffd84a'; ctx.font = 'bold ' + Math.round(14 * cw / 800) + 'px Roboto, sans-serif';
      ctx.fillText(String(i + 1), l.p[0][0] * cw + 4, l.p[0][1] * ch - 6);
      // pillars and other fixed obstacles: thick red along the lane
      (l.o || []).forEach(function (oc) {
        ctx.strokeStyle = '#ff4a4a'; ctx.lineWidth = lw * 4; ctx.beginPath();
        for (var k = 0; k <= 12; k++) {
          var xx = Math.min(laneX1(l), Math.max(laneX0(l), oc[0] + (oc[1] - oc[0]) * k / 12)), yy = laneY(l, xx);
          if (k) ctx.lineTo(xx * cw, yy * ch); else ctx.moveTo(xx * cw, yy * ch);
        }
        ctx.stroke();
      });
    });
    if (drawing && drawing.length) {
      var tmp = { p: drawing.slice().sort(function (a, b) { return a[0] - b[0]; }) }, col = drawMode === 'occl' ? '#ff4a4a' : '#3ccf6e';
      strokeLane(ctx, tmp, cw, ch, lw, col);
      ctx.fillStyle = col;
      drawing.forEach(function (pt) { ctx.beginPath(); ctx.arc(pt[0] * cw, pt[1] * ch, lw * 3, 0, Math.PI * 2); ctx.fill(); });
    }
  }
  function renderLaneList() {
    laneList.innerHTML = '';
    var mine = lanesOf(camSel.value, draftLanes);
    mine.forEach(function (l, i) {
      var li = document.createElement('li');
      li.innerHTML = '<span></span><button class="icon" title="Удалить"><svg><use href="#i-trash"/></svg></button>';
      var no = (l.o || []).length;
      li.querySelector('span').textContent = 'Полоса ' + (i + 1) + ' — машины стоят ' + (l.k === 'p' ? 'вдоль' : 'передом') + (no ? ', помех: ' + no : '') + (l.y ? ', места жёлтые' : '');
      var yb = document.createElement('button');
      yb.className = 'btn small flat'; yb.textContent = l.y ? 'Места обычные' : 'Может мешать проезду';
      yb.title = 'Места на этой полосе будут показываться жёлтыми — «вероятно свободно»';
      yb.addEventListener('click', function () {
        var cp = Object.assign({}, l); if (cp.y) delete cp.y; else cp.y = true;
        draftLanes[draftLanes.indexOf(l)] = cp; renderLaneList(); redraw();
      });
      li.insertBefore(yb, li.lastChild);
      li.querySelector('button').addEventListener('click', function () {
        draftLanes.splice(draftLanes.indexOf(l), 1); renderLaneList(); redraw();
      });
      if (no) {
        var clr = document.createElement('button');
        clr.className = 'btn small flat'; clr.textContent = 'Убрать помехи';
        clr.addEventListener('click', function () {
          var cp = Object.assign({}, l); delete cp.o;
          draftLanes[draftLanes.indexOf(l)] = cp; renderLaneList(); redraw();
        });
        li.insertBefore(clr, li.lastChild);
      }
      laneList.appendChild(li);
    });
    if (!mine.length) laneList.innerHTML = '<li class="muted">На этой камере полос нет</li>';
  }
  function loadEditorFrame() {
    var c = camByKey(camSel.value);
    camOn.checked = draftSel.indexOf(camSel.value) >= 0;
    drawing = null; setDrawing(false);
    renderLaneList();
    if (!c) return;
    hint.textContent = 'Загружаю кадр…'; hint.hidden = false;
    loadFrame(c).then(function (img) {
      frameImg = img;
      drawCanvas.width = Math.min(1280, img.naturalWidth);
      drawCanvas.height = Math.round(drawCanvas.width * img.naturalHeight / img.naturalWidth);
      redraw();
      hint.textContent = 'Нажмите «Новая полоса» и отметьте точки вдоль колёс машин слева направо';
    }).catch(function () { hint.textContent = 'Кадр не загрузился'; });
  }
  function setDrawing(on) {
    document.querySelector('.js-new-lane').hidden = on;
    document.querySelector('.js-new-occl').hidden = on;
    document.querySelector('.js-finish-lane').hidden = !on;
    document.querySelector('.js-undo-pt').hidden = !on;
  }
  // Default car length for a new lane: from cars seen on this camera at the same depth.
  function guessLen(key, x, y, kind, aspect) {
    var cars = lastCars[key] || [], hs = [];
    cars.forEach(function (c) { if (Math.abs(c[1] + c[3] - y) < 0.06) hs.push(c[3]); });
    var h = hs.length ? median(hs) : Math.max(0.04, (y - 0.3) * 0.5);
    var len = kind === 'p' ? h * 2.3 / aspect : h / (0.8 * aspect);
    return Math.round(Math.min(0.5, Math.max(0.02, len)) * 1000) / 1000;
  }

  drawCanvas.addEventListener('click', function (e) {
    if (!drawing || !frameImg) return;
    var r = drawCanvas.getBoundingClientRect();
    var x = Math.min(1, Math.max(0, (e.clientX - r.left) / r.width)), y = Math.min(1, Math.max(0, (e.clientY - r.top) / r.height));
    if (drawing.some(function (p) { return Math.abs(p[0] - x) < 0.005; })) return;
    drawing.push([Math.round(x * 1000) / 1000, Math.round(y * 1000) / 1000]);
    hint.hidden = true; redraw();
  });
  document.querySelector('.js-new-occl').addEventListener('click', function () {
    if (!frameImg) return;
    if (!lanesOf(camSel.value, draftLanes).length) { toast('Сначала нарисуйте полосу', true); return; }
    drawing = []; drawMode = 'occl'; setDrawing(true);
    hint.textContent = 'Отметьте левый и правый край столба или другой помехи на полосе, затем «Готово». Там места никогда не будут свободными'; hint.hidden = false;
  });
  document.querySelector('.js-new-lane').addEventListener('click', function () {
    if (!frameImg) return;
    drawing = []; drawMode = 'lane'; setDrawing(true);
    hint.textContent = 'Отмечайте точки там, где колёса касаются асфальта, затем «Готово»'; hint.hidden = false;
  });
  document.querySelector('.js-undo-pt').addEventListener('click', function () { if (drawing) { drawing.pop(); redraw(); } });
  document.querySelector('.js-finish-lane').addEventListener('click', function () {
    if (!drawing || drawing.length < 2) { toast('Нужно минимум 2 точки', true); return; }
    var pts = drawing.slice().sort(function (a, b) { return a[0] - b[0]; });
    if (drawMode === 'occl') {
      var oa = pts[0][0], ob = pts[pts.length - 1][0], mid = (oa + ob) / 2;
      var my = pts.reduce(function (acc, q) { return acc + q[1]; }, 0) / pts.length, best = null, bd = 1e9;
      lanesOf(camSel.value, draftLanes).forEach(function (l) {
        if (mid < laneX0(l) - 0.05 || mid > laneX1(l) + 0.05) return;
        var d = Math.abs(laneY(l, Math.min(laneX1(l), Math.max(laneX0(l), mid))) - my);
        if (d < bd) { bd = d; best = l; }
      });
      if (!best) { toast('Помеха должна быть на одной из полос', true); return; }
      var cp = Object.assign({}, best); cp.o = (best.o || []).concat([[oa, ob]]);
      draftLanes[draftLanes.indexOf(best)] = cp;
      drawing = null; drawMode = 'lane'; setDrawing(false); renderLaneList(); redraw();
      return;
    }
    var aspect = frameImg.naturalWidth / frameImg.naturalHeight, kind = kindSel.value;
    var first = pts[0], last = pts[pts.length - 1];
    draftLanes.push({ c: camSel.value, k: kind, p: pts,
      l0: guessLen(camSel.value, first[0], first[1], kind, aspect), l1: guessLen(camSel.value, last[0], last[1], kind, aspect) });
    if (draftSel.indexOf(camSel.value) < 0) { draftSel.push(camSel.value); camOn.checked = true; }
    drawing = null; setDrawing(false); renderLaneList(); redraw();
  });
  camSel.addEventListener('change', loadEditorFrame);
  camOn.addEventListener('change', function () {
    var i = draftSel.indexOf(camSel.value);
    if (camOn.checked && i < 0) draftSel.push(camSel.value);
    if (!camOn.checked && i >= 0) draftSel.splice(i, 1);
  });
  document.querySelector('.js-setup').addEventListener('click', function () {
    if (!settings.hidden) { settings.hidden = true; return; }
    draftLanes = lanes.slice(); draftSel = selected.slice();
    var firstSel = selected.filter(function (k) { var c = camByKey(k); return c && c.edit; })[0];
    if (firstSel) camSel.value = firstSel;
    settings.hidden = false; loadEditorFrame();
    settings.scrollIntoView({ behavior: 'smooth' });
  });
  document.querySelector('.js-close').addEventListener('click', function () { settings.hidden = true; });
  document.querySelector('.js-auto').addEventListener('click', function () {
    var c = camByKey(camSel.value);
    if (!c) return;
    fetch('/api/parking/markup', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ camera: c.camera, reset: true }) })
      .then(function (r) { if (!r.ok) return r.json().then(function (j) { throw new Error(j.error || 'ошибка'); }); })
      .then(function () {
        c.mk = null;
        selected = selected.filter(function (k) { return k !== c.key; });
        lanes = lanes.filter(function (l) { return l.c !== c.key; });
        draftSel = draftSel.filter(function (k) { return k !== c.key; });
        draftLanes = draftLanes.filter(function (l) { return l.c !== c.key; });
        settings.hidden = true;
        if (lastState) showShared(lastState);
        toast('Разметка сброшена. Нажмите «Обновить» — сайт разметит камеру сам');
      }).catch(function (e) { toast('Не получилось: ' + e.message, true); });
  });
  document.querySelector('.js-save').addEventListener('click', function () {
    // only cameras whose markup really changed; a hand-drawn markup stops the automatic one
    var jobs = [];
    cams.filter(function (c) { return c.edit; }).forEach(function (c) {
      var was = JSON.stringify([selected.indexOf(c.key) >= 0, lanesOf(c.key)]), now = JSON.stringify([draftSel.indexOf(c.key) >= 0, lanesOf(c.key, draftLanes)]);
      if (was === now) return;
      var mk = c.mk || {};
      jobs.push(function () { return saveMarkup(c, { parking: draftSel.indexOf(c.key) >= 0, auto: false, manual: true, lanes: lanesOf(c.key, draftLanes), seen: mk.seen, checks: mk.checks }); });
    });
    jobs.reduce(function (p, job) { return p.then(job); }, Promise.resolve()).then(function () {
      selected = draftSel.slice(); lanes = draftLanes.slice(); settings.hidden = true;
      toast(jobs.length ? 'Сохранено. Нажмите «Обновить», чтобы проверить с новой разметкой' : 'Изменений нет');
      if (lastState) showShared(lastState);
    }).catch(function (e) { toast('Не сохранилось: ' + e.message, true); });
  });
  }

  showLast();
  // quick reasons: one tap adds or removes a ready phrase in the comment
  var reasons = $('pk-reasons');
  if (reasons) reasons.addEventListener('click', function (e) {
    var c = e.target.closest('.chip'); if (!c) return;
    var ta = $('pk-report-text'), parts = ta.value.split(/\.\s*/).map(function (x) { return x.trim(); }).filter(Boolean);
    var k = parts.indexOf(c.textContent);
    if (k >= 0) parts.splice(k, 1); else parts.push(c.textContent);
    ta.value = parts.length ? parts.join('. ') + '.' : '';
    c.classList.toggle('on', k < 0);
  });
})();
