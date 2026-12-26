(function () {
  'use strict';
  var BACKUP_KEY = 'dw_residents_backup';
  var $ = function (id) { return document.getElementById(id); };
  var toastEl = $('toast'), toastTimer;
  function toast(text, bad) {
    toastEl.textContent = text; toastEl.className = 'toast' + (bad ? ' bad' : ''); toastEl.hidden = false;
    clearTimeout(toastTimer); toastTimer = setTimeout(function () { toastEl.hidden = true; }, 4000);
  }
  function post(url, body) {
    return fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}) })
      .then(function (r) { return r.json().then(function (j) { if (!r.ok) throw new Error(j.error || 'ошибка'); return j; }); });
  }
  function keepBackup(b) { if (b) try { localStorage.setItem(BACKUP_KEY, b); } catch (e) {} }
  function mb(n) { return n >= 1e9 ? (n / 1e9).toFixed(1) + ' ГБ' : (n / 1e6).toFixed(n < 1e7 ? 1 : 0) + ' МБ'; }
  function when(unix, now) {
    if (!unix) return '—';
    var s = now - unix;
    if (s < 300) return 'сейчас';
    if (s < 3600) return Math.round(s / 60) + ' мин назад';
    return new Date(unix * 1000).toLocaleString('ru-RU', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });
  }
  function cell(tr, text, cls) { var td = document.createElement('td'); td.textContent = text; if (cls) td.className = cls; tr.appendChild(td); return td; }

  // ---------- residents: search and pages ----------
  var residents = [], nowTs = 0, page = 0, PAGE = 15;
  function renderResidents() {
    var q = ($('adm-q').value || '').trim().toLowerCase();
    var list = residents.filter(function (u) {
      return !q || [u.name, u.login, String(u.apt), String(u.entrance) + ' подъезд'].join(' ').toLowerCase().indexOf(q) >= 0;
    });
    var pages = Math.max(1, Math.ceil(list.length / PAGE));
    page = Math.min(page, pages - 1);
    var tb = $('adm-list'); tb.innerHTML = '';
    if (!residents.length) tb.innerHTML = '<tr><td colspan="7" class="muted">Пока никто не зарегистрировался. Дайте соседям ссылку на сайт — вход через Дом.ру.</td></tr>';
    else if (!list.length) tb.innerHTML = '<tr><td colspan="7" class="muted">Никого не нашлось.</td></tr>';
    list.slice(page * PAGE, page * PAGE + PAGE).forEach(function (u) {
      var tr = document.createElement('tr'); if (u.disabled) tr.className = 'off';
      cell(tr, u.name + (u.demo ? ' · тест' : '') + (u.disabled ? (u.auto_off ? ' · нет доступа в Дом.ру' : ' · заблокирован') : ''), 'adm-name');
      var lab = function (td, l) { td.setAttribute('data-l', l); };
      lab(cell(tr, u.entrance), 'Подъезд'); lab(cell(tr, u.apt), 'Квартира'); lab(cell(tr, u.login, 'mono'), 'Логин');
      lab(cell(tr, when(u.last_seen, nowTs)), 'Был на сайте'); lab(cell(tr, mb(u.traffic || 0)), 'Трафик');
      var acts = cell(tr, '', 'adm-actions');
      function btn(label, action, cls) {
        var b = document.createElement('button'); b.className = 'btn small ' + (cls || 'flat'); b.textContent = label;
        b.addEventListener('click', function () {
          if (action === 'delete' && b.dataset.sure !== '1') { b.dataset.sure = '1'; b.textContent = 'Точно удалить?'; return; }
          post('/api/admin/residents/' + encodeURIComponent(u.id) + '/' + action).then(function (j) { keepBackup(j.backup); load(); })
            .catch(function (e) { toast(e.message, true); });
        });
        acts.appendChild(b);
      }
      btn(u.disabled ? 'Разблокировать' : 'Заблокировать', u.disabled ? 'unblock' : 'block');
      btn('Удалить', 'delete', 'flat danger');
      tb.appendChild(tr);
    });
    var pg = $('adm-pager');
    pg.hidden = pages < 2;
    $('adm-page').textContent = (page + 1) + ' из ' + pages + ' · всего ' + list.length;
    $('adm-prev').disabled = page === 0; $('adm-next').disabled = page >= pages - 1;
  }
  $('adm-q').addEventListener('input', function () { page = 0; renderResidents(); });
  $('adm-prev').addEventListener('click', function () { page--; renderResidents(); $('adm-q').scrollIntoView({ block: 'start' }); });
  $('adm-next').addEventListener('click', function () { page++; renderResidents(); $('adm-q').scrollIntoView({ block: 'start' }); });

  function render(st) {
    keepBackup(st.backup);
    var t = st.traffic || {}, media = 0, residentsT = 0;
    ['stream_admin', 'stream_res', 'snap_admin', 'snap_res'].forEach(function (k) { media += t[k] || 0; });
    var total = Math.max(t.all || 0, media);
    st.residents.forEach(function (u) { residentsT += u.traffic || 0; });
    var live = st.live, active = st.residents.filter(function (u) { return !u.disabled; }).length;
    $('adm-stats').innerHTML = '';
    [
      ['Жителей', active + (st.residents.length > active ? ' (+' + (st.residents.length - active) + ' заблок.)' : '')],
      ['Видео жителей сейчас', live.active + ' из ' + live.max],
      ['Видео жителей сегодня', Math.round(live.used_min) + ' из ' + Math.round(live.budget_min) + ' мин'],
      ['Трафик сайта за месяц', mb(total) + ' из 3 ТБ'],
      ['Ваш трафик', mb(st.owner_traffic || 0)],
      ['Трафик жителей', mb(residentsT)],
    ].forEach(function (x) {
      var d = document.createElement('div'); d.className = 'adm-stat';
      d.innerHTML = '<small></small><b></b>'; d.querySelector('small').textContent = x[0]; d.querySelector('b').textContent = x[1];
      $('adm-stats').appendChild(d);
    });

    tfShow(!!st.totp);
    if (st.last_backup) $('bk-last').textContent = 'Последняя копия: ' + when(st.last_backup, st.now) + '. Делаются каждые 6 часов';
    else $('bk-last').textContent = 'Копий ещё не было. Первая появится в течение 6 часов';
    residents = st.residents; nowTs = st.now; renderResidents();

    var cb = $('adm-cams'); cb.innerHTML = '';
    (st.cameras || []).forEach(function (c) {
      var tr = document.createElement('tr');
      cell(tr, c.name);
      ['e1', 'e2'].forEach(function (k) {
        var td = cell(tr, ''), box = document.createElement('input');
        box.type = 'checkbox'; box.checked = c[k]; box.dataset.cam = c.id; box.dataset.ent = k;
        td.appendChild(box);
      });
      cb.appendChild(tr);
    });
  }

  function load() {
    return fetch('/api/admin/state').then(function (r) { return r.json(); }).then(render)
      .catch(function (e) { toast('Не загрузилось: ' + e.message, true); });
  }

  document.querySelector('.js-demo').addEventListener('click', function () {
    post('/api/admin/demo').then(function (j) {
      var el = $('adm-demo-code'), till = new Date(j.until * 1000).toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' });
      el.textContent = 'Откройте сайт в другом браузере или в режиме инкогнито → «Войти через Дом.ру» → телефон +7 (000) 000-00-00 (после +7 только нули, не 900) → договор «Тестовый» → код ' + j.code + ' (до ' + till + ')';
      el.hidden = false;
    }).catch(function (e) { toast(e.message, true); });
  });

  function loadNotices() {
    fetch('/api/admin/notices').then(function (r) { return r.json(); }).then(function (j) {
      var box = $('adm-notices'), ul = $('adm-notices-list'), list = (j.notices || []).slice().reverse();
      ul.innerHTML = ''; box.hidden = !list.length;
      list.forEach(function (n) {
        var li = document.createElement('li'), t = document.createElement('small');
        t.textContent = when(n.at, j.now); li.appendChild(t); li.appendChild(document.createTextNode(' ' + n.text)); ul.appendChild(li);
      });
    }).catch(function () {});
  }
  document.querySelector('.js-notices-clear').addEventListener('click', function () {
    post('/api/admin/notices/clear').then(loadNotices).catch(function (e) { toast(e.message, true); });
  });
  document.querySelector('.js-check-access').addEventListener('click', function (ev) {
    var b = ev.currentTarget; b.disabled = true; b.textContent = 'Проверяю…';
    post('/api/admin/check-access').then(function (j) {
      toast('Проверено: ' + j.checked + (j.blocked ? ', заблокировано: ' + j.blocked : ', у всех доступ есть'));
      load(); loadNotices();
    }).catch(function (e) { toast(e.message, true); })
      .then(function () { b.disabled = false; b.textContent = 'Проверить сейчас'; });
  });
  loadNotices();

  // ---------- two-step sign-in ----------
  function tfShow(on) {
    $('tf-on').hidden = !on; $('tf-off').hidden = on; $('tf-setup').hidden = true;
    $('tf-sum').textContent = on ? 'Включён' : 'Выключен — рекомендуем включить';
  }
  document.querySelector('.js-tf-setup').addEventListener('click', function () {
    post('/api/admin/2fa/setup').then(function (j) {
      $('tf-qr').src = j.qr; $('tf-secret').textContent = j.secret;
      $('tf-setup').hidden = false; $('tf-off').hidden = true; $('tf-code').focus();
    }).catch(function (e) { toast(e.message, true); });
  });
  document.querySelector('.js-tf-enable').addEventListener('click', function () {
    post('/api/admin/2fa/enable', { code: $('tf-code').value }).then(function () {
      $('tf-code').value = ''; $('tf-qr').removeAttribute('src'); $('tf-secret').textContent = '';
      tfShow(true); toast('Вход в два шага включён');
    }).catch(function (e) { toast(e.message, true); });
  });
  document.querySelector('.js-tf-disable').addEventListener('click', function () {
    post('/api/admin/2fa/disable', { code: $('tf-off-code').value }).then(function () {
      $('tf-off-code').value = ''; tfShow(false); toast('Вход в два шага выключен');
    }).catch(function (e) { toast(e.message, true); });
  });

  document.querySelector('.js-save-ent').addEventListener('click', function () {
    var body = { e1: [], e2: [] };
    document.querySelectorAll('#adm-cams input:checked').forEach(function (b) { body[b.dataset.ent].push(+b.dataset.cam); });
    post('/api/admin/entrances', body).then(function () { toast('Сохранено'); }).catch(function (e) { toast(e.message, true); });
  });

  // The free Key Value can forget the list on restart: hand back the signed copy kept here.
  var saved = null;
  try { saved = localStorage.getItem(BACKUP_KEY); } catch (e) {}
  (saved ? post('/api/admin/restore', { blob: saved }).then(function (j) { if (j.restored) toast('Список жителей восстановлен из резервной копии'); }).catch(function () {}) : Promise.resolve())
    .then(load);

  // ---------- parking mistake reports ----------
  var KINDS = { taken: 'Отмечено свободным, а там занято', missed: 'Свободно, а место не найдено', other: 'Другое' };
  function loadReports() {
    fetch('/api/admin/reports').then(function (r) { return r.json(); }).then(function (j) {
      var list = $('rep-list'), reps = j.reports || [];
      $('rep-count').textContent = reps.length ? '· ' + reps.length : '';
      list.innerHTML = '';
      if (!reps.length) { list.innerHTML = '<p class="muted">Сообщений нет.</p>'; return; }
      reps.forEach(function (rp) {
        var el = document.createElement('div'); el.className = 'rep';
        el.innerHTML = '<div class="rep-pic"><img alt=""></div><div class="rep-info"><div class="rep-kind"></div><div class="rep-meta"></div><div class="rep-text"></div><div><button class="btn small flat danger">Удалить</button></div></div>';
        el.querySelector('img').src = rp.img;
        el.querySelector('img').addEventListener('click', function () { el.classList.toggle('big'); });
        el.querySelector('.rep-kind').textContent = (KINDS[rp.kind] || rp.kind) + (rp.has_point ? (rp.points && rp.points.length > 1 ? ' · мест: ' + rp.points.length : '') : ' (без отметки на снимке)');
        el.querySelector('.rep-meta').textContent = rp.cam_name + ' · ' + rp.by + ' · ' + new Date(rp.at * 1000).toLocaleString('ru-RU', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });
        el.querySelector('.rep-text').textContent = rp.comment || '';
        el.querySelector('button').addEventListener('click', function () {
          post('/api/admin/reports/' + encodeURIComponent(rp.id) + '/delete').then(loadReports).catch(function (e) { toast(e.message, true); });
        });
        list.appendChild(el);
      });
      if (location.hash === '#reports') $('rep-fold').open = true;
    }).catch(function () { $('rep-list').innerHTML = '<p class="muted">Не удалось загрузить.</p>'; });
  }
  loadReports();

  $('bk-file').addEventListener('change', function () {
    var f = this.files[0]; this.value = '';
    if (!f) return;
    f.text().then(function (txt) {
      return fetch('/api/admin/restore-file', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: txt });
    }).then(function (r) { return r.json().then(function (j) { if (!r.ok) throw new Error(j.error || 'ошибка'); return j; }); })
      .then(function (j) { toast('Готово: вернулось жителей — ' + j.added + (j.prefs ? ', настройки камер восстановлены' : '')); load(); })
      .catch(function (e) { toast('Не получилось: ' + e.message, true); });
  });
})();
