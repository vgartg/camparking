(function () {
  'use strict';
  var boot = JSON.parse(document.getElementById('boot').textContent);
  var cams = boot.cams || [];
  var prefs = boot.prefs || {};
  var zones = (prefs.p || []).slice();
  var VEHICLES = { car: 1, truck: 1, bus: 1, motorcycle: 1 };
  var MIN_SCORE = 0.3;

  var $ = function (id) { return document.getElementById(id); };
  var statusEl = $('pk-status'), freeEl = $('pk-free'), freeLabel = $('pk-free-label');
  var zonesEl = $('pk-zones');

  var toastEl = $('toast'), toastTimer;
  function toast(text, bad) {
    toastEl.textContent = text; toastEl.className = 'toast' + (bad ? ' bad' : ''); toastEl.hidden = false;
    clearTimeout(toastTimer); toastTimer = setTimeout(function () { toastEl.hidden = true; }, 4000);
  }
  function camByKey(k) { for (var i = 0; i < cams.length; i++) if (cams[i].key === k) return cams[i]; return null; }
  function snapURL(c, hd) {
    var p = new URLSearchParams();
    if (c.place) p.set('place', c.place);
    if (c.door) p.set('door', c.door);
    if (c.camera) p.set('camera', c.camera);
    if (hd) p.set('hd', '1');
    p.set('t', Date.now());
    return '/api/snapshot?' + p.toString();
  }
  function loadImage(url) {
    return new Promise(function (resolve, reject) {
      var img = new Image();
      img.onload = function () { resolve(img); };
      img.onerror = function () { reject(new Error('кадр не загрузился')); };
      img.src = url;
    });
  }
  function plural(n, a, b, c) {
    var m10 = n % 10, m100 = n % 100;
    if (m10 === 1 && m100 !== 11) return a;
    if (m10 >= 2 && m10 <= 4 && (m100 < 10 || m100 >= 20)) return b;
    return c;
  }

  // ---------- model ----------
  var modelPromise = null;
  function getModel() {
    if (!modelPromise) {
      statusEl.textContent = 'Загружаю модель распознавания (≈18 МБ, только в первый раз)…';
      modelPromise = tf.ready().then(function () {
        return cocoSsd.load({ base: 'lite_mobilenet_v2', modelUrl: '/static/models/ssdlite/model.json' });
      }).catch(function (e) { modelPromise = null; throw e; });
    }
    return modelPromise;
  }

  function iou(a, b) {
    var x1 = Math.max(a[0], b[0]), y1 = Math.max(a[1], b[1]);
    var x2 = Math.min(a[0] + a[2], b[0] + b[2]), y2 = Math.min(a[1] + a[3], b[1] + b[3]);
    var inter = Math.max(0, x2 - x1) * Math.max(0, y2 - y1);
    return inter / (a[2] * a[3] + b[2] * b[3] - inter);
  }

  // Detect vehicles inside a zone: crop it from the HD frame, split long strips
  // into tiles and upscale each, so small distant cars are big enough for the model.
  function detectZone(model, img, z) {
    var W = img.naturalWidth, H = img.naturalHeight;
    var zx = z.x * W, zy = z.y * H, zw = z.w * W, zh = z.h * H;
    var tilesX = Math.max(1, Math.round((zw / zh) / 1.5));
    var tilesY = Math.max(1, Math.round((zh / zw) / 1.5));
    var tw = zw / tilesX, th = zh / tilesY, ov = 0.2;
    var jobs = [];
    for (var ty = 0; ty < tilesY; ty++) {
      for (var tx = 0; tx < tilesX; tx++) {
        var sx = Math.max(zx, zx + tx * tw - tw * ov), sy = Math.max(zy, zy + ty * th - th * ov);
        var ex = Math.min(zx + zw, zx + (tx + 1) * tw + tw * ov), ey = Math.min(zy + zh, zy + (ty + 1) * th + th * ov);
        jobs.push([sx, sy, ex - sx, ey - sy]);
      }
    }
    var canvas = document.createElement('canvas');
    var ctx = canvas.getContext('2d');
    var boxes = [];
    return jobs.reduce(function (p, t) {
      return p.then(function () {
        var scale = 640 / Math.max(t[2], t[3]);
        canvas.width = Math.round(t[2] * scale); canvas.height = Math.round(t[3] * scale);
        ctx.drawImage(img, t[0], t[1], t[2], t[3], 0, 0, canvas.width, canvas.height);
        return model.detect(canvas, 60, MIN_SCORE).then(function (preds) {
          preds.forEach(function (pr) {
            if (!VEHICLES[pr.class]) return;
            var b = [t[0] + pr.bbox[0] / scale, t[1] + pr.bbox[1] / scale, pr.bbox[2] / scale, pr.bbox[3] / scale];
            var cx = b[0] + b[2] / 2, cy = b[1] + b[3] / 2;
            if (cx < zx || cx > zx + zw || cy < zy || cy > zy + zh) return;
            for (var i = 0; i < boxes.length; i++) {
              if (iou(boxes[i].b, b) > 0.35) { if (pr.score > boxes[i].s) boxes[i] = { b: b, s: pr.score }; return; }
            }
            boxes.push({ b: b, s: pr.score });
          });
        });
      });
    }, Promise.resolve()).then(function () { return boxes; });
  }

  function drawResult(canvas, img, items) {
    var W = img.naturalWidth, H = img.naturalHeight;
    var maxW = 1280, s = Math.min(1, maxW / W);
    canvas.width = Math.round(W * s); canvas.height = Math.round(H * s);
    var ctx = canvas.getContext('2d');
    ctx.drawImage(img, 0, 0, canvas.width, canvas.height);
    var lw = Math.max(2, canvas.width / 400);
    items.forEach(function (it) {
      var z = it.zone;
      ctx.fillStyle = 'rgba(255,70,70,0.10)';
      ctx.fillRect(z.x * canvas.width, z.y * canvas.height, z.w * canvas.width, z.h * canvas.height);
      ctx.setLineDash([lw * 4, lw * 3]); ctx.lineWidth = lw; ctx.strokeStyle = '#ff4646';
      ctx.strokeRect(z.x * canvas.width, z.y * canvas.height, z.w * canvas.width, z.h * canvas.height);
      ctx.setLineDash([]);
      ctx.strokeStyle = '#ffffff';
      (it.boxes || []).forEach(function (bx) {
        ctx.strokeRect(bx.b[0] * s, bx.b[1] * s, bx.b[2] * s, bx.b[3] * s);
      });
    });
  }

  // ---------- analysis ----------
  var running = false;
  function analyze() {
    if (running) return;
    if (!zones.length) {
      freeEl.textContent = '—'; freeLabel.textContent = 'зоны не настроены';
      statusEl.textContent = 'Нажмите «Зоны», чтобы отметить парковку на камерах.';
      zonesEl.innerHTML = '';
      return;
    }
    running = true;
    var byCam = {};
    zones.forEach(function (z, i) { (byCam[z.c] = byCam[z.c] || []).push({ zone: z, idx: i }); });
    var keys = Object.keys(byCam);
    zonesEl.innerHTML = '';
    var cardsByKey = {};
    keys.forEach(function (k) {
      var c = camByKey(k);
      var el = document.createElement('article');
      el.className = 'pk-card';
      el.innerHTML = '<div class="pk-frame"><canvas></canvas><span class="badge">анализ…</span></div><div class="pk-info"><h2></h2><ul></ul></div>';
      el.querySelector('h2').textContent = c ? c.name : 'Камера удалена';
      zonesEl.appendChild(el);
      cardsByKey[k] = el;
    });
    var totalFree = 0, totalCap = 0, failedZones = 0;
    getModel().then(function (model) {
      statusEl.textContent = 'Распознаю машины…';
      return keys.reduce(function (p, k) {
        return p.then(function () {
          var c = camByKey(k), el = cardsByKey[k];
          if (!c) { failedZones += byCam[k].length; el.querySelector('.badge').textContent = 'нет камеры'; return; }
          return loadImage(snapURL(c, true)).then(function (img) {
            var items = byCam[k];
            return items.reduce(function (pp, it) {
              return pp.then(function () { return detectZone(model, img, it.zone).then(function (b) { it.boxes = b; }); });
            }, Promise.resolve()).then(function () {
              drawResult(el.querySelector('canvas'), img, items);
              el.querySelector('.badge').textContent = new Date().toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' });
              var ul = el.querySelector('ul');
              items.forEach(function (it) {
                var cars = it.boxes.length, cap = it.zone.k, free = Math.max(0, cap - cars);
                totalFree += free; totalCap += cap;
                var li = document.createElement('li');
                li.className = free > 0 ? 'free' : 'full';
                li.innerHTML = '<b></b><span></span>';
                li.querySelector('b').textContent = free > 0 ? 'Свободно ' + free : 'Мест нет';
                li.querySelector('span').textContent = (it.zone.n || 'Зона') + ' · машин ' + cars + ' из ' + cap;
                ul.appendChild(li);
              });
            });
          }).catch(function (e) {
            failedZones += byCam[k].length;
            el.querySelector('.badge').textContent = 'ошибка';
            console.warn('[parking]', e);
          });
        });
      }, Promise.resolve());
    }).then(function () {
      freeEl.textContent = totalCap ? String(totalFree) : '—';
      freeLabel.textContent = totalCap ? plural(totalFree, 'свободное место', 'свободных места', 'свободных мест') + ' из ' + totalCap : 'нет данных';
      document.querySelector('.pk-big').classList.toggle('none', totalCap > 0 && totalFree === 0);
      statusEl.textContent = 'Обновлено в ' + new Date().toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' }) +
        (failedZones ? ' · не удалось проверить зон: ' + failedZones : '') + ' · оценка примерная';
    }).catch(function (e) {
      statusEl.textContent = 'Не удалось запустить распознавание: ' + e.message;
      console.error('[parking]', e);
    }).finally(function () { running = false; });
  }

  document.querySelector('.js-refresh').addEventListener('click', analyze);

  // ---------- zone editor ----------
  var editor = $('pk-editor'), camSel = $('pk-cam'), drawCanvas = $('pk-draw'), hint = $('pk-draw-hint');
  var draft = zones.slice(), frameImg = null, drag = null, current = null;

  cams.forEach(function (c) {
    if (!c.camera && !c.door) return;
    var o = document.createElement('option');
    o.value = c.key; o.textContent = c.name + (c.hidden ? ' (скрыта)' : '');
    camSel.appendChild(o);
  });

  function renderList() {
    var ul = $('pk-list'); ul.innerHTML = '';
    draft.forEach(function (z, i) {
      var c = camByKey(z.c);
      var li = document.createElement('li');
      li.innerHTML = '<span></span><button class="icon" title="Удалить"><svg><use href="#i-trash"/></svg></button>';
      li.querySelector('span').textContent = (c ? c.name : '?') + ' — ' + (z.n || 'Зона') + ', мест: ' + z.k;
      li.querySelector('button').addEventListener('click', function () { draft.splice(i, 1); renderList(); redraw(); });
      ul.appendChild(li);
    });
    if (!draft.length) ul.innerHTML = '<li class="muted">Зон пока нет</li>';
  }
  function redraw() {
    if (!frameImg) return;
    var ctx = drawCanvas.getContext('2d');
    ctx.drawImage(frameImg, 0, 0, drawCanvas.width, drawCanvas.height);
    var lw = Math.max(2, drawCanvas.width / 400);
    ctx.lineWidth = lw;
    draft.forEach(function (z) {
      if (z.c !== camSel.value) return;
      ctx.fillStyle = 'rgba(255,70,70,0.15)'; ctx.strokeStyle = '#ff4646';
      ctx.fillRect(z.x * drawCanvas.width, z.y * drawCanvas.height, z.w * drawCanvas.width, z.h * drawCanvas.height);
      ctx.strokeRect(z.x * drawCanvas.width, z.y * drawCanvas.height, z.w * drawCanvas.width, z.h * drawCanvas.height);
      ctx.fillStyle = '#fff'; ctx.font = (14 * drawCanvas.width / 800) + 'px Roboto, sans-serif';
      ctx.fillText((z.n || 'Зона') + ' · ' + z.k, z.x * drawCanvas.width + 6, z.y * drawCanvas.height + 18 * drawCanvas.width / 800);
    });
    if (current) {
      ctx.setLineDash([lw * 3, lw * 2]); ctx.strokeStyle = '#fff';
      ctx.strokeRect(current.x * drawCanvas.width, current.y * drawCanvas.height, current.w * drawCanvas.width, current.h * drawCanvas.height);
      ctx.setLineDash([]);
    }
  }
  function loadFrame() {
    var c = camByKey(camSel.value);
    if (!c) return;
    hint.textContent = 'Загружаю кадр…'; hint.hidden = false;
    loadImage(snapURL(c, true)).then(function (img) {
      frameImg = img;
      drawCanvas.width = Math.min(1280, img.naturalWidth);
      drawCanvas.height = Math.round(drawCanvas.width * img.naturalHeight / img.naturalWidth);
      current = null; redraw();
      hint.textContent = 'Проведите пальцем или мышью, чтобы выделить зону';
    }).catch(function () { hint.textContent = 'Кадр не загрузился'; });
  }
  function pos(e) {
    var r = drawCanvas.getBoundingClientRect();
    return { x: Math.min(1, Math.max(0, (e.clientX - r.left) / r.width)), y: Math.min(1, Math.max(0, (e.clientY - r.top) / r.height)) };
  }
  drawCanvas.addEventListener('pointerdown', function (e) {
    if (!frameImg) return;
    e.preventDefault(); drawCanvas.setPointerCapture(e.pointerId);
    drag = pos(e); current = { x: drag.x, y: drag.y, w: 0, h: 0 }; hint.hidden = true;
  });
  drawCanvas.addEventListener('pointermove', function (e) {
    if (!drag) return;
    var p = pos(e);
    current = { x: Math.min(drag.x, p.x), y: Math.min(drag.y, p.y), w: Math.abs(p.x - drag.x), h: Math.abs(p.y - drag.y) };
    redraw();
  });
  drawCanvas.addEventListener('pointerup', function () {
    drag = null;
    if (current && (current.w < 0.02 || current.h < 0.02)) current = null;
    redraw();
    if (current) $('pk-cap').focus();
  });
  camSel.addEventListener('change', loadFrame);
  document.querySelector('.js-reload-frame').addEventListener('click', loadFrame);
  document.querySelector('.js-add-zone').addEventListener('click', function () {
    var cap = parseInt($('pk-cap').value, 10);
    if (!current) { toast('Сначала выделите зону на кадре', true); return; }
    if (!(cap >= 1 && cap <= 200)) { toast('Укажите, сколько машин помещается (1–200)', true); return; }
    var r = function (v) { return Math.round(v * 10000) / 10000; };
    draft.push({ c: camSel.value, n: $('pk-name').value.trim(), x: r(current.x), y: r(current.y), w: r(current.w), h: r(current.h), k: cap });
    current = null; $('pk-name').value = ''; $('pk-cap').value = '';
    renderList(); redraw();
  });
  document.querySelector('.js-setup').addEventListener('click', function () {
    draft = zones.slice(); editor.hidden = false; renderList();
    if (draft.length) camSel.value = draft[0].c;
    loadFrame();
    editor.scrollIntoView({ behavior: 'smooth' });
  });
  document.querySelector('.js-close-editor').addEventListener('click', function () { editor.hidden = true; });
  document.querySelector('.js-save-zones').addEventListener('click', function () {
    fetch('/api/prefs').then(function (r) { return r.json(); }).then(function (p) {
      p.p = draft;
      return fetch('/api/prefs', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(p) });
    }).then(function (r) {
      if (!r.ok) return r.json().then(function (j) { throw new Error(j.error || 'ошибка'); });
      zones = draft.slice(); editor.hidden = true; toast('Зоны сохранены'); analyze();
    }).catch(function (e) { toast('Не сохранилось: ' + e.message, true); });
  });

  analyze();
})();
