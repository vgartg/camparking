// Camera archive viewer (owner only for now): pick a day, drag the time line,
// tap an event. Dom.ru streams the recording from the chosen moment.
(function () {
  'use strict';
  var box = document.getElementById('ar');
  if (!box || !window.mpegts) return;
  var $ = function (s) { return box.querySelector(s); };
  var video = $('.ar-video'), msg = $('.ar-msg'), timeEl = $('.ar-time'), daySel = $('.ar-day');
  var tl = $('.ar-tl'), tlc = tl.getContext('2d'), evList = $('.ar-events'), playBtn = $('.js-ar-play');
  var soundBtn = $('.js-ar-sound'), zoomEl = $('.ar-zoom'), atInput = $('.ar-at');
  var DAYS = 14, SPANS = [1800, 7200, 6 * 3600, 24 * 3600], spanIdx = 1;
  var cam = '', player = null, ts0 = 0, base = null, pos = 0, events = [], dayStart = 0;
  var dragging = false, follow = true, seekTimer = null, raf = 0, paused = false;

  function pad(n) { return (n < 10 ? '0' : '') + n; }
  // the house is on Moscow time whatever the viewer's clock says
  function msk(t) { return new Date((t + 3 * 3600) * 1000); }
  function hms(t) { var d = msk(t); return pad(d.getUTCHours()) + ':' + pad(d.getUTCMinutes()) + ':' + pad(d.getUTCSeconds()); }
  function hm(t) { var d = msk(t); return pad(d.getUTCHours()) + ':' + pad(d.getUTCMinutes()); }
  function mskMidnight(t) { return Math.floor((t + 3 * 3600) / 86400) * 86400 - 3 * 3600; }
  function now() { return Math.floor(Date.now() / 1000); }
  var WD = ['Вс', 'Пн', 'Вт', 'Ср', 'Чт', 'Пт', 'Сб'];

  function fillDays() {
    daySel.innerHTML = '';
    var today = mskMidnight(now());
    for (var i = 0; i < DAYS; i++) {
      var t = today - i * 86400, d = msk(t), o = document.createElement('option');
      o.value = t;
      o.textContent = i === 0 ? 'Сегодня' : i === 1 ? 'Вчера' : WD[d.getUTCDay()] + ', ' + d.getUTCDate() + '.' + pad(d.getUTCMonth() + 1);
      daySel.appendChild(o);
    }
  }

  function show(text) {
    msg.textContent = text || ''; msg.hidden = !text;
    // "Архив доступен с 24.12.2026 17:01:00": offer to jump to the oldest record
    var m = /(\d\d)\.(\d\d)\.(\d{4}) (\d\d):(\d\d)/.exec(text || '');
    if (!m) return;
    var t = Date.UTC(+m[3], +m[2] - 1, +m[1], +m[4], +m[5]) / 1000 - 3 * 3600 + 180;
    msg.textContent = '';
    var p = document.createElement('p'); p.textContent = text; msg.appendChild(p);
    var b = document.createElement('button'); b.type = 'button'; b.className = 'btn small red'; b.textContent = 'Перейти к началу записи';
    b.addEventListener('click', function () { play(t); loadEventsFor(t); });
    var w = document.createElement('div'); w.appendChild(p); w.appendChild(b); msg.appendChild(w);
  }

  function stop() {
    clearTimeout(seekTimer);
    if (player) { try { player.destroy(); } catch (e) {} player = null; }
    base = null;
  }

  function play(t) {
    stop();
    t = Math.max(now() - DAYS * 86400 + 120, Math.min(now() - 5, Math.floor(t)));
    ts0 = t; pos = t; follow = true; paused = false; setPlayIcon();
    show('Загружаю запись… Старые записи Дом.ру ищет до 20 секунд.');
    if (soundBtn) soundBtn.hidden = true;
    var url = '/api/archive/' + cam + '?ts=' + t;
    player = mpegts.createPlayer({ type: 'flv', isLive: true, url: url },
      { enableWorker: false, liveBufferLatencyChasing: false, lazyLoad: false, stashInitialSize: 128 * 1024 });
    var mine = player;
    // residents' sessions are time-limited: the stream simply ends
    player.on(mpegts.Events.LOADING_COMPLETE, function () {
      if (player !== mine) return;
      setTimeout(function () {
        if (player !== mine) return;
        stop(); paused = true; setPlayIcon();
        show('Сеанс просмотра закончился. Нажмите ▶, чтобы смотреть дальше.');
      }, 1500);
    });
    player.on(mpegts.Events.MEDIA_INFO, function (mi) { if (soundBtn && mi && mi.hasAudio) soundBtn.hidden = false; });
    player.on(mpegts.Events.ERROR, function () {
      if (player !== mine) return;
      stop();
      // ask again only to read why it failed (e.g. outside of the stored days)
      fetch(url).then(function (r) {
        if (r.ok) { if (r.body) r.body.cancel(); return 'Не удалось показать запись'; }
        return r.json().then(function (j) { return j.error || 'Запись недоступна'; }, function () { return 'Запись недоступна'; });
      }).catch(function () { return 'Нет связи с сервером'; }).then(show);
    });
    player.attachMediaElement(video);
    player.load();
    var p = player.play(); if (p && p.catch) p.catch(function () {});
    draw();
  }

  video.addEventListener('playing', function () {
    if (base === null) base = video.currentTime;
    show('');
  });

  function tick() {
    raf = requestAnimationFrame(tick);
    if (player && base !== null && !dragging) pos = ts0 + (video.currentTime - base);
    timeEl.textContent = hms(pos);
    if (document.activeElement !== atInput && !atInput.matches(':focus-within')) atInput.value = hms(pos);
    draw();
  }

  // ---------- time line ----------
  function span() { return SPANS[spanIdx]; }
  function draw() {
    var r = window.devicePixelRatio || 1, W = tl.clientWidth, H = tl.clientHeight;
    if (tl.width !== Math.round(W * r)) { tl.width = Math.round(W * r); tl.height = Math.round(H * r); }
    var c = tlc; c.setTransform(r, 0, 0, r, 0, 0); c.clearRect(0, 0, W, H);
    var s = span(), left = pos - s / 2, px = W / s, n = now(), oldest = n - DAYS * 86400;
    // unavailable stretches (future, beyond the stored days) are dimmed
    c.fillStyle = 'rgba(255,255,255,.06)'; c.fillRect(0, 0, W, H);
    var a = Math.max(left, oldest), b = Math.min(left + s, n);
    if (b > a) { c.fillStyle = 'rgba(255,255,255,.12)'; c.fillRect((a - left) * px, 0, (b - a) * px, H); }
    // events
    c.fillStyle = 'rgba(230,57,70,.85)';
    events.forEach(function (e) {
      var x0 = (e.t - left) * px, w = Math.max(3, e.d * px);
      if (x0 + w >= 0 && x0 <= W) c.fillRect(x0, H * 0.55, w, H * 0.3);
    });
    // ticks: pick a step that leaves room for labels
    var steps = [60, 300, 600, 1800, 3600, 3 * 3600], step = steps[0];
    for (var i = 0; i < steps.length; i++) { step = steps[i]; if (step * px >= 70) break; }
    var minor = step / (step >= 3600 ? 4 : 5);
    c.strokeStyle = 'rgba(255,255,255,.55)'; c.fillStyle = 'rgba(255,255,255,.8)';
    c.font = '12px Roboto, sans-serif'; c.textAlign = 'center'; c.textBaseline = 'top';
    var t = Math.ceil((left + 3 * 3600) / minor) * minor - 3 * 3600;
    c.beginPath();
    for (; t <= left + s; t += minor) {
      var x = Math.round((t - left) * px) + 0.5, major = ((t + 3 * 3600) % step) === 0;
      c.moveTo(x, 0); c.lineTo(x, major ? H * 0.42 : H * 0.22);
      if (major) c.fillText(hm(t), x, H * 0.44);
    }
    c.stroke();
    // the needle
    c.fillStyle = '#e63946'; c.fillRect(W / 2 - 1, 0, 2, H);
  }

  function scheduleSeek() {
    clearTimeout(seekTimer);
    seekTimer = setTimeout(function () { play(pos); loadEventsFor(pos); }, 450);
  }

  var startX = 0, startPos = 0, moved = false;
  tl.addEventListener('pointerdown', function (e) {
    dragging = true; moved = false; startX = e.clientX; startPos = pos; tl.setPointerCapture(e.pointerId);
    clearTimeout(seekTimer);
  });
  tl.addEventListener('pointermove', function (e) {
    if (!dragging) return;
    var dx = e.clientX - startX;
    if (Math.abs(dx) > 3) moved = true;
    pos = startPos - dx * span() / tl.clientWidth;
    pos = Math.max(now() - DAYS * 86400 + 120, Math.min(now() - 5, pos));
  });
  function endDrag(e) {
    if (!dragging) return;
    dragging = false;
    if (!moved) { // a tap jumps to that moment
      var rect = tl.getBoundingClientRect();
      pos = pos + (e.clientX - rect.left - rect.width / 2) * span() / rect.width;
    }
    scheduleSeek();
  }
  tl.addEventListener('pointerup', endDrag);
  tl.addEventListener('pointercancel', function () { dragging = false; });
  tl.addEventListener('wheel', function (e) {
    e.preventDefault();
    pos += (e.deltaX || e.deltaY) * span() / tl.clientWidth;
    scheduleSeek();
  }, { passive: false });

  zoomEl.addEventListener('click', function (e) {
    var b = e.target.closest('button'); if (!b) return;
    spanIdx = Math.max(0, Math.min(SPANS.length - 1, spanIdx + (b.dataset.z === 'in' ? -1 : 1)));
    zoomEl.querySelector('span').textContent = ['30 мин', '2 часа', '6 часов', 'сутки'][spanIdx];
  });

  // ---------- controls ----------
  function setPlayIcon() {
    playBtn.querySelector('use').setAttribute('href', paused ? '#i-play' : '#i-pause');
    playBtn.setAttribute('aria-label', paused ? 'Продолжить' : 'Пауза');
  }
  playBtn.addEventListener('click', function () {
    if (!player) { play(pos); return; }
    paused = !paused;
    if (paused) video.pause(); else { var p = video.play(); if (p && p.catch) p.catch(function () {}); }
    setPlayIcon();
  });
  box.querySelectorAll('.js-ar-jump').forEach(function (b) {
    b.addEventListener('click', function () { pos += +b.dataset.s; play(pos); loadEventsFor(pos); });
  });
  if (soundBtn) soundBtn.addEventListener('click', function () {
    video.muted = !video.muted;
    soundBtn.classList.toggle('on', !video.muted);
    soundBtn.querySelector('use').setAttribute('href', video.muted ? '#i-mute' : '#i-sound');
  });
  // exact time: the chosen day + the typed time (Moscow)
  atInput.addEventListener('change', function () {
    var v = atInput.value.split(':');
    if (v.length < 2) return;
    var t = +daySel.value + (+v[0]) * 3600 + (+v[1]) * 60 + (+(v[2] || 0));
    if (t > now() - 5) { show('Это время ещё не наступило'); return; }
    play(t); loadEventsFor(t);
  });
  daySel.addEventListener('change', function () {
    var d = +daySel.value, tod = (pos + 3 * 3600) % 86400;
    var t = d + tod;
    if (t > now() - 5) t = now() - 60;
    play(t); loadEvents(d);
  });

  // ---------- events ----------
  function loadEventsFor(t) {
    var d = mskMidnight(t);
    if (d !== dayStart) { loadEvents(d); daySel.value = d; }
  }
  function loadEvents(d) {
    dayStart = d;
    var to = Math.min(d + 86400, now());
    evList.innerHTML = '<p class="muted">Загружаю события…</p>';
    fetch('/api/archive/' + cam + '/events?from=' + d + '&to=' + to).then(function (r) {
      if (!r.ok) throw new Error();
      return r.json();
    }).then(function (j) {
      if (d !== dayStart) return;
      events = j.events || [];
      renderEvents();
    }).catch(function () {
      if (d === dayStart) { events = []; evList.innerHTML = '<p class="muted">События не загрузились. Ленту времени можно листать и без них.</p>'; }
    });
  }
  function renderEvents() {
    evList.innerHTML = '';
    if (!events.length) { evList.innerHTML = '<p class="muted">За этот день движения не было — или камера его не отмечает. Листайте ленту времени.</p>'; return; }
    var h = document.createElement('p'); h.className = 'muted'; h.textContent = 'Движение в кадре: ' + events.length;
    evList.appendChild(h);
    events.forEach(function (e) {
      var b = document.createElement('button');
      b.type = 'button'; b.className = 'ar-ev';
      b.innerHTML = '<svg><use href="#i-play"/></svg><b></b><span></span>';
      b.querySelector('b').textContent = hms(e.t);
      b.querySelector('span').textContent = e.d + ' сек';
      b.addEventListener('click', function () { play(e.t - 3); });
      evList.appendChild(b);
    });
  }

  // ---------- open / close ----------
  function open(card) {
    cam = card.dataset.camera;
    $('.ar-title').textContent = card.querySelector('.name').textContent;
    fillDays();
    box.hidden = false; document.body.classList.add('no-scroll');
    video.muted = true;
    if (soundBtn) { soundBtn.classList.remove('on'); soundBtn.querySelector('use').setAttribute('href', '#i-mute'); }
    var start = now() - 10 * 60;
    pos = start; dayStart = 0;
    loadEventsFor(start);
    play(start);
    cancelAnimationFrame(raf); tick();
  }
  function close() {
    stop(); cancelAnimationFrame(raf);
    box.hidden = true; document.body.classList.remove('no-scroll');
    events = [];
  }
  box.querySelectorAll('.js-ar-close').forEach(function (b) { b.addEventListener('click', close); });
  box.addEventListener('click', function (e) { if (e.target === box) close(); });
  document.addEventListener('keydown', function (e) {
    if (box.hidden) return;
    if (e.key === 'Escape') close();
    if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') { pos += e.key === 'ArrowLeft' ? -30 : 30; play(pos); loadEventsFor(pos); }
  });
  document.querySelectorAll('.js-archive').forEach(function (b) {
    b.addEventListener('click', function () {
      var card = b.closest('.cam');
      // the live video of that card is stopped so the two do not compete
      var stopBtn = card.querySelector('.js-live use');
      if (stopBtn && stopBtn.getAttribute('href') === '#i-stop') card.querySelector('.js-live').click();
      open(card);
    });
  });
})();
