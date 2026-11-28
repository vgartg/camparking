(function () {
  'use strict';
  var SNAP_EVERY = 3000;
  var LIVE_LIMIT = 5 * 60 * 1000; // stop video after 5 min to save traffic

  var toastEl = document.getElementById('toast');
  var toastTimer;
  function toast(text, bad) {
    toastEl.textContent = text;
    toastEl.className = 'toast' + (bad ? ' bad' : '');
    toastEl.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { toastEl.hidden = true; }, 3500);
  }

  function params(card) {
    var p = new URLSearchParams();
    if (card.dataset.place) p.set('place', card.dataset.place);
    if (card.dataset.door) p.set('door', card.dataset.door);
    if (card.dataset.camera && card.dataset.camera !== '0') p.set('camera', card.dataset.camera);
    return p;
  }

  document.querySelectorAll('.cam').forEach(function (card) {
    var img = card.querySelector('.snap');
    var video = card.querySelector('.live');
    var badge = card.querySelector('.badge');
    var liveBtn = card.querySelector('.js-live');
    var openBtn = card.querySelector('.js-open');
    var player = null, liveTimer = null, snapTimer = null;

    // ---- snapshots ----
    function nextSnap(delay) {
      clearTimeout(snapTimer);
      snapTimer = setTimeout(loadSnap, delay);
    }
    function loadSnap() {
      if (player || document.hidden) return nextSnap(SNAP_EVERY);
      var p = params(card);
      p.set('t', Date.now());
      img.src = '/api/snapshot?' + p.toString();
    }
    img.addEventListener('load', function () { badge.textContent = 'фото'; card.classList.remove('nosnap'); nextSnap(SNAP_EVERY); });
    img.addEventListener('error', function () { badge.textContent = 'нет фото'; card.classList.add('nosnap'); nextSnap(SNAP_EVERY * 3); });
    loadSnap();

    // ---- live video ----
    function setLiveBtn(on) {
      if (!liveBtn) return;
      liveBtn.querySelector('use').setAttribute('href', on ? '#i-stop' : '#i-play');
      liveBtn.querySelector('span').textContent = on ? 'Стоп' : 'Видео';
    }
    function stopLive() {
      clearTimeout(liveTimer);
      if (player) { try { player.destroy(); } catch (e) {} player = null; }
      video.hidden = true; img.hidden = false;
      badge.textContent = 'фото'; badge.classList.remove('on');
      setLiveBtn(false);
      nextSnap(0);
    }
    function startLive() {
      if (!window.mpegts || !mpegts.getFeatureList().mseLivePlayback) {
        toast('Этот браузер не умеет показывать живое видео. Остаются фото.', true);
        return;
      }
      player = mpegts.createPlayer(
        { type: 'flv', isLive: true, url: '/api/stream/' + card.dataset.camera },
        { enableWorker: false, liveBufferLatencyChasing: true, lazyLoad: false, stashInitialSize: 128 * 1024 }
      );
      player.attachMediaElement(video);
      player.on(mpegts.Events.ERROR, function () { toast('Видео прервалось', true); stopLive(); });
      player.load();
      video.hidden = false; img.hidden = true; video.controls = true;
      var pr = player.play(); if (pr && pr.catch) pr.catch(function () {});
      badge.textContent = 'live'; badge.classList.add('on');
      setLiveBtn(true);
      liveTimer = setTimeout(stopLive, LIVE_LIMIT);
    }
    if (liveBtn) liveBtn.addEventListener('click', function () { player ? stopLive() : startLive(); });

    // ---- hold to open ----
    if (openBtn) {
      var HOLD = 1200, holdTimer = null, busy = false;
      var label = openBtn.querySelector('.text');
      var idle = label.textContent;
      var pressedAt = 0;
      function cancel(e) {
        if (!openBtn.classList.contains('holding')) return;
        clearTimeout(holdTimer); openBtn.classList.remove('holding');
        if (e && e.type === 'pointerup' && Date.now() - pressedAt < HOLD) toast('Удерживайте кнопку, чтобы открыть', true);
      }
      openBtn.addEventListener('pointerdown', function (e) {
        if (busy) return;
        e.preventDefault();
        openBtn.classList.add('holding'); pressedAt = Date.now();
        holdTimer = setTimeout(doOpen, HOLD);
      });
      ['pointerup', 'pointerleave', 'pointercancel'].forEach(function (ev) { openBtn.addEventListener(ev, cancel); });
      openBtn.addEventListener('contextmenu', function (e) { e.preventDefault(); });
      function doOpen() {
        openBtn.classList.remove('holding');
        busy = true; label.textContent = 'Открываю…';
        if (navigator.vibrate) navigator.vibrate(60);
        fetch('/api/open', {
          method: 'POST', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ place: +card.dataset.place, door: +card.dataset.door })
        }).then(function (r) { return r.json().then(function (j) { return { ok: r.ok, j: j }; }); })
          .then(function (res) {
            if (res.ok) { toast('Дверь открыта'); openBtn.classList.add('done'); }
            else toast('Не открылось: ' + (res.j.error || 'ошибка'), true);
          })
          .catch(function () { toast('Нет связи с сервером', true); })
          .finally(function () {
            setTimeout(function () { busy = false; label.textContent = idle; openBtn.classList.remove('done'); }, 2500);
          });
      }
    }
  });

})();
