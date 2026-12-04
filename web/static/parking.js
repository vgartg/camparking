(function () {
  'use strict';
  var boot = JSON.parse(document.getElementById('boot').textContent);
  var cams = (boot.cams || []).filter(function (c) { return c.camera || c.door; });
  var prefs = boot.prefs || {};
  var selected = (prefs.pc || []).slice();
  var VEHICLES = { car: 1, truck: 1, bus: 1 };
  var MIN_SCORE = 0.3, NEAR_H = 0.04, AUTO_MS = 120000;

  var $ = function (id) { return document.getElementById(id); };
  var statusEl = $('pk-status'), freeEl = $('pk-free'), freeLabel = $('pk-free-label'), grid = $('pk-grid');
  var toastEl = $('toast'), toastTimer;
  function toast(text, bad) {
    toastEl.textContent = text; toastEl.className = 'toast' + (bad ? ' bad' : ''); toastEl.hidden = false;
    clearTimeout(toastTimer); toastTimer = setTimeout(function () { toastEl.hidden = true; }, 4000);
  }
  function camByKey(k) { for (var i = 0; i < cams.length; i++) if (cams[i].key === k) return cams[i]; return null; }
  function hhmm(d) { return (d || new Date()).toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' }); }
  function plural(n, a, b, c) {
    var m10 = n % 10, m100 = n % 100;
    if (m10 === 1 && m100 !== 11) return a;
    if (m10 >= 2 && m10 <= 4 && (m100 < 10 || m100 >= 20)) return b;
    return c;
  }
  function sleep(ms) { return new Promise(function (r) { setTimeout(r, ms); }); }
  function snapURL(c) {
    var p = new URLSearchParams();
    if (c.place) p.set('place', c.place);
    if (c.door) p.set('door', c.door);
    if (c.camera) p.set('camera', c.camera);
    p.set('hd', '1'); p.set('t', Date.now());
    return '/api/snapshot?' + p.toString();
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
  // Ground footprint: the lower part of the car box, where it touches the asphalt.
  function foot(b) { return [b[0], b[1] + b[3] * 0.6, b[2], b[3] * 0.4]; }

  // ---------- detection ----------
  var modelPromise = null;
  function getModel() {
    if (!modelPromise) {
      statusEl.textContent = 'Загружаю нейросеть (≈18 МБ, только в первый раз)…';
      modelPromise = tf.ready().then(function () {
        return cocoSsd.load({ base: 'lite_mobilenet_v2', modelUrl: '/static/models/ssdlite/model.json' });
      }).catch(function (e) { modelPromise = null; throw e; });
    }
    return modelPromise;
  }

  // The frame is checked twice: as 2 large tiles (whole near cars) and 4x2 small
  // upscaled tiles (smaller cars further away). Results are merged afterwards.
  function detectFrame(model, img) {
    var W = img.naturalWidth, H = img.naturalHeight, top = H * 0.22;
    var tiles = [];
    [[2, 1], [4, 2]].forEach(function (g) {
      var cols = g[0], rows = g[1], tw = W / cols, th = (H - top) / rows;
      for (var r = 0; r < rows; r++) for (var k = 0; k < cols; k++) {
        var sx = Math.max(0, k * tw - tw * 0.18), sy = Math.max(top, top + r * th - th * 0.18);
        var ex = Math.min(W, (k + 1) * tw + tw * 0.18), ey = Math.min(H, top + (r + 1) * th + th * 0.18);
        tiles.push([sx, sy, ex - sx, ey - sy]);
      }
    });
    var canvas = document.createElement('canvas'), ctx = canvas.getContext('2d'), raw = [], people = [];
    return tiles.reduce(function (p, t) {
      return p.then(function () {
        var s = 640 / Math.max(t[2], t[3]);
        canvas.width = Math.round(t[2] * s); canvas.height = Math.round(t[3] * s);
        ctx.drawImage(img, t[0], t[1], t[2], t[3], 0, 0, canvas.width, canvas.height);
        return model.detect(canvas, 100, MIN_SCORE).then(function (preds) {
          preds.forEach(function (pr) {
            var b0 = [(t[0] + pr.bbox[0] / s) / W, (t[1] + pr.bbox[1] / s) / H, pr.bbox[2] / s / W, pr.bbox[3] / s / H];
            if (pr.class === 'person') { people.push(b0); return; }
            if (!VEHICLES[pr.class]) return;
            var b = [(t[0] + pr.bbox[0] / s) / W, (t[1] + pr.bbox[1] / s) / H, pr.bbox[2] / s / W, pr.bbox[3] / s / H];
            // drop boxes cut by an inner tile edge: the other pass sees that car whole
            var eps = 3 / s;
            var cutL = pr.bbox[0] < eps && t[0] > 0, cutR = pr.bbox[0] + pr.bbox[2] > canvas.width - eps && t[0] + t[2] < W - 1;
            var cutT = pr.bbox[1] < eps && t[1] > top, cutB = pr.bbox[1] + pr.bbox[3] > canvas.height - eps && t[1] + t[3] < H - 1;
            raw.push({ b: b, s: pr.score, cut: cutL || cutR || cutT || cutB });
          });
        });
      });
    }, Promise.resolve()).then(function () { var cars = mergeBoxes(raw, W / H); cars.people = people; return cars; });
  }

  function mergeBoxes(raw, aspect) {
    // real cars are at most ~3x wider than tall; wider boxes are several cars merged
    raw = raw.filter(function (r) { return r.b[2] < 0.5 && r.b[3] < 0.55 && (r.b[2] * aspect) / r.b[3] <= 3.3; });
    // a box swallowing two or more separate whole cars side by side is a false union
    raw = raw.filter(function (r) {
      var inner = raw.filter(function (o) {
        if (o === r || o.cut) return false;
        var ra = area(o.b) / area(r.b);
        return ra > 0.004 && ra < 0.6 && overlapMin(o.b, r.b) > 0.85;
      });
      for (var i = 0; i < inner.length; i++) for (var j = i + 1; j < inner.length; j++) {
        var a = inner[i].b, b = inner[j].b;
        if (iou(a, b) < 0.15 && Math.abs((a[0] + a[2] / 2) - (b[0] + b[2] / 2)) > r.b[2] * 0.35) return false;
      }
      return true;
    });
    // perspective check: a box much taller than other cars standing at the same
    // depth (same bottom line) is a merge of several distant cars
    var solid = raw.filter(function (r) { return !r.cut; });
    raw = raw.filter(function (r) {
      var bottom = r.b[1] + r.b[3], hs = [];
      solid.forEach(function (o) {
        if (o !== r && Math.abs(o.b[1] + o.b[3] - bottom) < 0.04 && overlapMin(o.b, r.b) < 0.5) hs.push(o.b[3]);
      });
      if (hs.length < 2) return true;
      hs.sort(function (a, b) { return a - b; });
      return r.b[3] <= hs[hs.length >> 1] * 2.2;
    });
    raw = raw.filter(function (r) { return r.b[3] >= NEAR_H; });
    raw.sort(function (a, b) { return (a.cut - b.cut) || (b.s - a.s); });
    var out = [];
    raw.forEach(function (r) {
      for (var i = 0; i < out.length; i++) {
        if (iou(out[i].b, r.b) > 0.4 || overlapMin(out[i].b, r.b) > 0.7) {
          if (!out[i].cut && area(r.b) > area(out[i].b) && r.s > out[i].s * 0.6 && !r.cut) out[i] = r;
          return;
        }
      }
      if (!r.cut) out.push(r);
    });
    return out.map(function (r) { return r.b; });
  }

  // ---------- free places ----------
  // Places learned from history: car footprints that repeat across observations
  // and stayed for at least two observations in a row (so passing cars don't count).
  function learnedSpots(obs) {
    var clusters = [];
    obs.forEach(function (o, oi) {
      (o.b || []).forEach(function (b) {
        var f = foot(b), best = null, bestI = 0.35;
        clusters.forEach(function (c) {
          var v = iou(c.f, f);
          if (v > bestI) { bestI = v; best = c; }
        });
        if (!best) { best = { sum: [0, 0, 0, 0], n: 0, obs: {}, f: f, b: b }; clusters.push(best); }
        for (var i = 0; i < 4; i++) best.sum[i] += b[i];
        best.n++; best.obs[oi] = 1;
        best.b = best.sum.map(function (v) { return v / best.n; });
        best.f = foot(best.b);
      });
    });
    var need = Math.max(2, Math.round(obs.length * 0.03));
    return clusters.filter(function (c) {
      var ids = Object.keys(c.obs).map(Number).sort(function (a, b) { return a - b; });
      if (ids.length < need) return false;
      for (var i = 1; i < ids.length; i++) {
        if (ids[i] === ids[i - 1] + 1 && obs[ids[i]].t - obs[ids[i - 1]].t < 15 * 60) return true;
      }
      return false;
    }).map(function (c) { return { b: c.b, weight: Object.keys(c.obs).length, src: 'learned' }; });
  }

  // Gaps inside rows of parked cars wide enough for another car.
  function gapSpots(cars) {
    var sorted = cars.slice().sort(function (a, b) { return a[0] - b[0]; });
    var spots = [];
    for (var i = 0; i < sorted.length; i++) {
      var a = sorted[i];
      // nearest neighbour to the right in the same row
      var best = null;
      for (var j = 0; j < sorted.length; j++) {
        var b = sorted[j];
        if (b === a || b[0] <= a[0] + a[2] * 0.5) continue;
        var ab = a[1] + a[3], bb = b[1] + b[3], ratio = b[3] / a[3];
        if (Math.abs(ab - bb) > 0.5 * Math.min(a[3], b[3]) || ratio < 0.6 || ratio > 1.67) continue;
        if (!best || b[0] < best[0]) best = b;
      }
      if (!best) continue;
      var gap = best[0] - (a[0] + a[2]), w = (a[2] + best[2]) / 2;
      if (gap > w * 3.5) continue;
      var n = Math.floor((gap + w * 0.1) / (w * 1.05));
      for (var k = 0; k < n; k++) {
        var t = (k + 0.5) / n, sw = Math.min(w, gap / n * 0.95);
        var cx = a[0] + a[2] + gap * t;
        var h = a[3] + (best[3] - a[3]) * t, bottom = (a[1] + a[3]) + ((best[1] + best[3]) - (a[1] + a[3])) * t;
        spots.push({ b: [cx - sw / 2, bottom - h, sw, h], weight: 0, src: 'gap' });
      }
    }
    return spots;
  }

  function freeSpots(cars, obs) {
    var feet = cars.map(foot), people = cars.people || [];
    // learned places must look like a car at that depth compared with today's cars
    var learned = learnedSpots(obs).filter(function (sp) {
      var bottom = sp.b[1] + sp.b[3], hs = [];
      cars.forEach(function (c) { if (Math.abs(c[1] + c[3] - bottom) < 0.06) hs.push(c[3]); });
      if (!hs.length) return true;
      hs.sort(function (a, b) { return a - b; });
      var m = hs[hs.length >> 1];
      return sp.b[3] <= m * 1.8 && sp.b[3] >= m * 0.45;
    });
    var cands = learned.sort(function (a, b) { return b.weight - a.weight; }).concat(gapSpots(cars));
    var out = [];
    cands.forEach(function (s) {
      var f = foot(s.b);
      for (var i = 0; i < feet.length; i++) if (overlapMin(feet[i], f) > 0.3) return;
      // someone standing in front of the camera hides the place: can't tell, skip
      for (var p = 0; p < people.length; p++) if (inter(people[p], s.b) > area(s.b) * 0.15) return;
      for (var j = 0; j < out.length; j++) if (overlapMin(foot(out[j].b), f) > 0.3) return;
      out.push(s);
    });
    return out;
  }

  // ---------- drawing ----------
  function draw(canvas, img, cars, spots) {
    var W = img.naturalWidth, H = img.naturalHeight, s = Math.min(1, 1280 / W);
    canvas.width = Math.round(W * s); canvas.height = Math.round(H * s);
    var ctx = canvas.getContext('2d'), cw = canvas.width, ch = canvas.height;
    ctx.drawImage(img, 0, 0, cw, ch);
    var lw = Math.max(1.5, cw / 640);
    ctx.lineWidth = lw; ctx.strokeStyle = 'rgba(255,255,255,.85)';
    cars.forEach(function (b) { ctx.strokeRect(b[0] * cw, b[1] * ch, b[2] * cw, b[3] * ch); });
    spots.forEach(function (sp, i) {
      var f = foot(sp.b), x = f[0] * cw, y = sp.b[1] * ch + sp.b[3] * ch * 0.35, w = f[2] * cw, h = (f[1] + f[3]) * ch - y;
      ctx.fillStyle = 'rgba(60,207,110,.42)'; ctx.fillRect(x, y, w, h);
      ctx.lineWidth = lw * 1.5; ctx.strokeStyle = '#3ccf6e'; ctx.strokeRect(x, y, w, h);
      var r = Math.max(9, Math.min(w, h) * 0.32);
      ctx.fillStyle = '#3ccf6e'; ctx.beginPath(); ctx.arc(x + w / 2, y + h / 2, r, 0, Math.PI * 2); ctx.fill();
      ctx.fillStyle = '#0b2a14'; ctx.font = 'bold ' + Math.round(r * 1.2) + 'px Roboto, sans-serif';
      ctx.textAlign = 'center'; ctx.textBaseline = 'middle'; ctx.fillText(String(i + 1), x + w / 2, y + h / 2 + 1);
    });
  }

  // ---------- analysis ----------
  var running = false, timer = null, cards = {};
  function cardFor(c) {
    if (cards[c.key]) return cards[c.key];
    var el = document.createElement('article');
    el.className = 'pk-card';
    el.innerHTML = '<div class="pk-frame"><canvas></canvas><span class="badge">ожидание</span></div>' +
      '<div class="pk-info"><h2></h2><div class="pk-count"><b>—</b><span></span></div><div class="pk-sub"></div></div>';
    el.querySelector('h2').textContent = c.name;
    grid.appendChild(el);
    cards[c.key] = el;
    return el;
  }

  function analyze() {
    if (running) return;
    clearTimeout(timer);
    var list = selected.map(camByKey).filter(Boolean);
    if (!list.length) {
      freeEl.textContent = '—'; freeLabel.textContent = 'камеры не выбраны';
      statusEl.textContent = 'Нажмите «Камеры» и отметьте уличные камеры, где видно парковку.';
      grid.innerHTML = ''; cards = {};
      return;
    }
    grid.innerHTML = ''; cards = {};
    list.forEach(cardFor);
    running = true;
    var total = 0, failed = 0, history = {};
    Promise.all([getModel(), fetch('/api/parking/history').then(function (r) { return r.ok ? r.json() : {}; }).catch(function () { return {}; })])
      .then(function (res) {
        var model = res[0]; history = res[1] || {};
        return list.reduce(function (p, c, idx) {
          return p.then(function () {
            var el = cardFor(c), badge = el.querySelector('.badge');
            statusEl.textContent = 'Ищу машины: камера ' + (idx + 1) + ' из ' + list.length + '…';
            badge.textContent = 'анализ…';
            return loadFrame(c).then(function (img) {
              return detectFrame(model, img).then(function (cars) {
                var obs = (history[c.key] || []).slice();
                obs.push({ t: Math.floor(Date.now() / 1000), b: cars });
                var spots = freeSpots(cars, obs);
                total += spots.length;
                draw(el.querySelector('canvas'), img, cars, spots);
                badge.textContent = hhmm();
                var b = el.querySelector('.pk-count b');
                b.textContent = spots.length; b.classList.toggle('zero', spots.length === 0);
                el.querySelector('.pk-count span').textContent = spots.length ? plural(spots.length, 'свободное место', 'свободных места', 'свободных мест') : 'мест не видно';
                el.querySelector('.pk-sub').textContent = 'машин рядом: ' + cars.length + ' · обучение: ' + obs.length + ' ' + plural(obs.length, 'снимок', 'снимка', 'снимков');
                return fetch('/api/parking/observe', {
                  method: 'POST', headers: { 'Content-Type': 'application/json' },
                  body: JSON.stringify({ c: c.key, b: cars.map(function (x) { return x.map(function (v) { return Math.round(v * 1000) / 1000; }); }) })
                }).catch(function () {});
              });
            }).catch(function (e) {
              failed++;
              badge.textContent = 'ошибка';
              el.querySelector('.pk-sub').textContent = 'Не удалось проверить: ' + e.message;
              console.warn('[parking]', c.key, e);
            });
          });
        }, Promise.resolve());
      }).then(function () {
        freeEl.textContent = String(total);
        freeLabel.textContent = plural(total, 'свободное место', 'свободных места', 'свободных мест');
        document.querySelector('.pk-big').classList.toggle('none', total === 0);
        statusEl.textContent = 'Обновлено в ' + hhmm() + (failed ? ' · не удалось проверить камер: ' + failed : '') +
          ' · обновится само через 2 мин. Оценка примерная, одно место может попасть на две камеры.';
      }).catch(function (e) {
        statusEl.textContent = 'Не удалось запустить распознавание: ' + e.message;
        console.error('[parking]', e);
      }).finally(function () {
        running = false;
        if (!document.hidden) timer = setTimeout(analyze, AUTO_MS);
      });
  }

  document.addEventListener('visibilitychange', function () {
    if (document.hidden) { clearTimeout(timer); timer = null; }
    else if (!running && !timer) analyze();
  });
  document.querySelector('.js-refresh').addEventListener('click', analyze);

  // ---------- camera picker ----------
  var settings = $('pk-settings'), box = $('pk-cams');
  function renderPicker() {
    box.innerHTML = '';
    cams.forEach(function (c) {
      var l = document.createElement('label');
      l.innerHTML = '<input type="checkbox"><span></span>';
      l.querySelector('input').value = c.key;
      l.querySelector('input').checked = selected.indexOf(c.key) >= 0;
      l.querySelector('span').textContent = c.name;
      box.appendChild(l);
    });
  }
  document.querySelector('.js-setup').addEventListener('click', function () {
    renderPicker(); settings.hidden = !settings.hidden;
  });
  document.querySelector('.js-close').addEventListener('click', function () { settings.hidden = true; });
  document.querySelector('.js-reset').addEventListener('click', function () {
    fetch('/api/parking/reset', { method: 'POST' }).then(function (r) {
      toast(r.ok ? 'Обучение сброшено' : 'Не получилось', !r.ok);
    });
  });
  document.querySelector('.js-save').addEventListener('click', function () {
    var pick = [].slice.call(box.querySelectorAll('input:checked')).map(function (i) { return i.value; });
    fetch('/api/prefs').then(function (r) { return r.json(); }).then(function (p) {
      p.pc = pick; delete p.p;
      return fetch('/api/prefs', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(p) });
    }).then(function (r) {
      if (!r.ok) return r.json().then(function (j) { throw new Error(j.error || 'ошибка'); });
      selected = pick; settings.hidden = true; toast('Сохранено'); analyze();
    }).catch(function (e) { toast('Не сохранилось: ' + e.message, true); });
  });

  if (!selected.length) { renderPicker(); settings.hidden = false; }
  analyze();
})();
