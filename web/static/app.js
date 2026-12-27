(function () {
  'use strict';
  var RESIDENT = (document.getElementById('grid') || {}).dataset && document.getElementById('grid').dataset.role === 'resident';
  var SNAP_EVERY = RESIDENT ? 8000 : 3000;
  var LIVE_LIMIT = (RESIDENT ? 3 : 5) * 60 * 1000;   // manual video stops after a few minutes
  var MAIN_IDLE = 15 * 60 * 1000;   // main video pauses after 15 min to save traffic
  var editing = false;

  // ---------- toast ----------
  var toastEl = document.getElementById('toast'), toastTimer;
  function toast(text, bad, ms) {
    toastEl.textContent = text;
    toastEl.className = 'toast' + (bad ? ' bad' : '');
    toastEl.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { toastEl.hidden = true; }, ms || 3500);
  }

  function fmtWait(sec) {
    if (sec < 60) return sec + ' сек';
    var m = Math.ceil(sec / 60);
    if (m < 60) return m + ' мин';
    return Math.floor(m / 60) + ' ч ' + (m % 60) + ' мин';
  }
  function explainStream(cam) {
    if (RESIDENT) return Promise.resolve('Видео сейчас недоступно, попробуйте позже. Фото продолжают обновляться.');
    return fetch('/api/diag/stream/' + cam).then(function (r) { return r.json(); }).then(function (d) {
      console.log('[domofon] stream diag', d);
      if (d.video_api_error) return 'Дом.ру не выдал ссылку на видео: ' + d.video_api_error;
      if (d.video_api_error_field) return 'Дом.ру: ' + d.video_api_error_field;
      if (d.stream_error) return 'Видеосервер недоступен: ' + d.stream_error;
      if (d.stream_status && d.stream_status !== 200) return 'Видеосервер ответил ' + d.stream_status;
      return 'Поток есть, но браузер не смог его воспроизвести';
    }).catch(function () { return 'Видео недоступно'; });
  }

  var mseOK = !!(window.mpegts && mpegts.getFeatureList().mseLivePlayback);
  var cards = Array.prototype.slice.call(document.querySelectorAll('.cam'));

  // only refresh photos of cards that are on screen
  var onScreen = new WeakMap();
  var io = 'IntersectionObserver' in window ? new IntersectionObserver(function (entries) {
    entries.forEach(function (e) { onScreen.set(e.target, e.isIntersecting); });
  }, { rootMargin: '200px' }) : null;

  cards.forEach(function (card) {
    if (io) { onScreen.set(card, true); io.observe(card); }
    var img = card.querySelector('.snap');
    var video = card.querySelector('.live');
    var badge = card.querySelector('.badge');
    var liveBtn = card.querySelector('.js-live'), soundBtn = card.querySelector('.js-sound');
    var openBtn = card.querySelector('.js-open');
    var cam = card.dataset.camera !== '0' ? card.dataset.camera : '';
    var player = null, liveTimer = null, failTimer = null, snapTimer = null, retryTimer = null, retryDelay = 2000, gotFrames = false;

    // ---------- snapshots ----------
    function nextSnap(delay) { clearTimeout(snapTimer); snapTimer = setTimeout(loadSnap, delay); }
    function loadSnap() {
      if (player || document.hidden || (card.classList.contains('is-hidden') && !editing) || (io && img.src && !onScreen.get(card))) return nextSnap(SNAP_EVERY);
      var p = new URLSearchParams();
      if (card.dataset.place !== '0') p.set('place', card.dataset.place);
      if (card.dataset.door !== '0') p.set('door', card.dataset.door);
      if (cam) p.set('camera', cam);
      p.set('t', Date.now());
      img.src = '/api/snapshot?' + p.toString();
    }
    img.addEventListener('load', function () { if (!player) badge.textContent = 'фото'; card.classList.remove('nosnap'); nextSnap(SNAP_EVERY); });
    img.addEventListener('error', function () { if (!player) badge.textContent = 'нет фото'; card.classList.add('nosnap'); nextSnap(SNAP_EVERY * 3); });
    loadSnap();

    // ---------- live video ----------
    function setSound(on) {
      if (!soundBtn) return;
      video.muted = !on;
      soundBtn.classList.toggle('on', on);
      soundBtn.querySelector('use').setAttribute('href', on ? '#i-sound' : '#i-mute');
      soundBtn.setAttribute('aria-label', on ? 'Выключить звук' : 'Включить звук');
    }
    if (soundBtn) soundBtn.addEventListener('click', function (e) { e.stopPropagation(); setSound(video.muted); });
    function setLiveBtn(on) {
      if (!liveBtn) return;
      liveBtn.querySelector('use').setAttribute('href', on ? '#i-stop' : '#i-play');
      liveBtn.querySelector('span').textContent = on ? 'Стоп' : 'Видео';
    }
    function stopLive() {
      clearTimeout(liveTimer); clearTimeout(retryTimer); clearTimeout(failTimer);
      if (player) { try { player.destroy(); } catch (e) {} player = null; }
      video.hidden = true; img.hidden = false; video.muted = true;
      if (soundBtn) { soundBtn.hidden = true; setSound(false); }
      badge.textContent = 'фото'; badge.classList.remove('on');
      setLiveBtn(false);
      nextSnap(0);
    }
    function failed(auto) {
      stopLive();
      if (RESIDENT) { toast('Видео остановлено: сеанс закончился или связь прервалась. Включить снова можно через минуту.', false, 6000); return; }
      if (auto || !card._retried) { card._retried = !auto; scheduleRetry(true); return; }
      card._retried = false;
      explainStream(cam).then(function (msg) { toast(msg, true, 8000); });
    }
    function startLive(auto, checked) {
      if (!cam || player) return;
      if (RESIDENT && !checked) {
        if (auto) return; // residents never start video automatically
        fetch('/api/live/check').then(function (r) { return r.json(); }).then(function (c) {
          if (!c.ok) { toast(c.error + ' Можно будет через ' + fmtWait(c.retry_after) + '.', true, 7000); return; }
          startLive(false, true);
        }).catch(function () { toast('Видео сейчас недоступно', true); });
        return;
      }
      if (!mseOK) { if (!auto) toast('Этот браузер не умеет показывать живое видео', true); return; }
      gotFrames = false;
      player = mpegts.createPlayer(
        { type: 'flv', isLive: true, url: '/api/stream/' + cam },
        { enableWorker: false, liveBufferLatencyChasing: true, liveBufferLatencyMaxLatency: 3, liveBufferLatencyMinRemain: 0.5, lazyLoad: false, stashInitialSize: 64 * 1024 }
      );
      player.on(mpegts.Events.ERROR, function (type, detail, info) {
        console.warn('[domofon] player error', type, detail, info);
        failed(auto);
      });
      // a speaker button only on cameras whose stream carries sound
      player.on(mpegts.Events.MEDIA_INFO, function (mi) { if (soundBtn && mi && mi.hasAudio) soundBtn.hidden = false; });
      player.attachMediaElement(video);
      player.load();
      video.hidden = false; img.hidden = true;
      var pr = player.play(); if (pr && pr.catch) pr.catch(function (e) { console.warn('[domofon] play()', e); });
      badge.textContent = 'подключение…'; badge.classList.add('on');
      setLiveBtn(true);
      liveTimer = setTimeout(function () {
        stopLive();
        if (auto) toast('Видео на паузе, чтобы не тратить трафик. Нажмите «Видео».');
        else if (RESIDENT) toast('Сеанс видео — 3 минуты, чтобы хватило всем. Включить снова можно через минуту.', false, 6000);
      }, auto ? MAIN_IDLE : LIVE_LIMIT);
      failTimer = setTimeout(function () { if (player && !gotFrames) failed(auto); }, 30000);
      // watchdog: the stream can silently stall; reconnect if the picture freezes
      var lastT = -1, still = 0;
      clearInterval(card._wd);
      card._wd = setInterval(function () {
        if (!player) { clearInterval(card._wd); return; }
        if (!gotFrames) return;
        if (video.currentTime === lastT) { if (++still >= 3) { clearInterval(card._wd); failed(true); } }
        else { still = 0; lastT = video.currentTime; }
      }, 4000);
    }
    video.addEventListener('playing', function () { gotFrames = true; retryDelay = 2000; card._retried = false; badge.textContent = 'live'; });
    function scheduleRetry(manual) {
      if (document.hidden || editing) return;
      clearTimeout(retryTimer);
      var isMain = card.classList.contains('main');
      retryTimer = setTimeout(function () { startLive(isMain || !manual ? true : false); }, retryDelay);
      retryDelay = Math.min(retryDelay * 2, 60000);
    }
    if (liveBtn) liveBtn.addEventListener('click', function () { player ? stopLive() : startLive(false); });
    if (card.classList.contains('main') && !RESIDENT) startLive(true);

    card._stop = stopLive;
    card._resume = function () { if (card.classList.contains('main') && !RESIDENT) startLive(true); };

    // ---------- hold to open ----------
    if (openBtn) {
      var HOLD = 1200, holdTimer = null, busy = false, pressedAt = 0;
      var label = openBtn.querySelector('.text');
      var idle = label.textContent;
      var cancel = function (e) {
        if (!openBtn.classList.contains('holding')) return;
        clearTimeout(holdTimer); openBtn.classList.remove('holding');
        if (e && e.type === 'pointerup' && Date.now() - pressedAt < HOLD) toast('Удерживайте кнопку, чтобы открыть', true);
      };
      var doOpen = function () {
        openBtn.classList.remove('holding');
        busy = true; label.textContent = 'Открываю…';
        if (navigator.vibrate) navigator.vibrate(60);
        fetch('/api/open', {
          method: 'POST', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ place: +card.dataset.place, door: +card.dataset.door })
        }).then(function (r) { return r.json().then(function (j) { return { ok: r.ok, j: j }; }); })
          .then(function (res) {
            if (res.ok) { toast(res.j.demo ? 'Тестовый аккаунт: дверь по-настоящему не открывается' : 'Дверь открыта'); openBtn.classList.add('done'); }
            else toast('Не открылось: ' + (res.j.error || 'ошибка'), true);
          })
          .catch(function () { toast('Нет связи с сервером', true); })
          .finally(function () {
            setTimeout(function () { busy = false; label.textContent = idle; openBtn.classList.remove('done'); }, 2500);
          });
      };
      openBtn.addEventListener('pointerdown', function (e) {
        if (busy || editing) return;
        e.preventDefault();
        openBtn.classList.add('holding'); pressedAt = Date.now();
        holdTimer = setTimeout(doOpen, HOLD);
      });
      ['pointerup', 'pointerleave', 'pointercancel'].forEach(function (ev) { openBtn.addEventListener(ev, cancel); });
      openBtn.addEventListener('contextmenu', function (e) { e.preventDefault(); });
    }
  });

  document.addEventListener('visibilitychange', function () {
    cards.forEach(function (c) { if (document.hidden) c._stop(); else if (!editing) c._resume(); });
  });

  // ---------- edit mode ----------
  var grid = document.getElementById('grid');
  var editBtn = document.querySelector('.js-edit');
  var editActions = document.querySelector('.edit-actions');
  if (editBtn && grid) {
    editBtn.addEventListener('click', function () {
      editing = true;
      document.body.classList.add('editing');
      editBtn.hidden = true; editActions.hidden = false;
      cards.forEach(function (c) {
        c._stop();
        c.querySelector('.name').hidden = true;
        c.querySelector('.rename').hidden = false;
      });
      Sortable.create(grid, { handle: '.grip', animation: 160, ghostClass: 'ghost', forceFallback: true, fallbackTolerance: 3 });
    });
    grid.addEventListener('click', function (e) {
      if (!editing) return;
      var card = e.target.closest('.cam');
      if (!card) return;
      if (e.target.closest('.js-hide')) {
        if (card.classList.contains('main')) { toast('Главную камеру скрыть нельзя', true); return; }
        card.classList.toggle('is-hidden');
      }
      if (e.target.closest('.js-main')) {
        if (card.dataset.camera === '0') { toast('У этой камеры нет видео', true); return; }
        cards.forEach(function (c) { c.classList.remove('main'); });
        card.classList.add('main'); card.classList.remove('is-hidden');
        grid.insertBefore(card, grid.firstChild);
      }
    });
    document.querySelector('.js-cancel').addEventListener('click', function () { location.reload(); });
    document.querySelector('.js-save').addEventListener('click', function () {
      fetch('/api/prefs').then(function (r) { return r.json(); }).then(function (prefs) {
        var order = [], hidden = [], names = {}, main = '';
        grid.querySelectorAll('.cam').forEach(function (c) {
          var k = c.dataset.key;
          order.push(k);
          if (c.classList.contains('is-hidden')) hidden.push(k);
          if (c.classList.contains('main')) main = k;
          var v = c.querySelector('.rename').value.trim();
          if (v && v !== c.dataset.orig) names[k] = v;
        });
        prefs.o = order; prefs.h = hidden; prefs.n = names; prefs.m = main;
        return fetch('/api/prefs', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(prefs) });
      }).then(function (r) {
        if (!r.ok) return r.json().then(function (j) { throw new Error(j.error || 'ошибка'); });
        location.reload();
      }).catch(function (e) { toast('Не сохранилось: ' + e.message, true); });
    });
  }
})();
