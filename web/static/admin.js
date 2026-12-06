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
  function mb(n) { return n >= 1e9 ? (n / 1e9).toFixed(1) + ' ГБ' : Math.round(n / 1e6) + ' МБ'; }
  function when(unix, now) {
    if (!unix) return '—';
    var s = now - unix;
    if (s < 120) return 'сейчас';
    if (s < 3600) return Math.round(s / 60) + ' мин назад';
    return new Date(unix * 1000).toLocaleString('ru-RU', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });
  }
  function showSecret(login, pw) {
    $('adm-secret-text').textContent = 'Сайт: ' + location.origin + '\nЛогин: ' + login + '\nПароль: ' + pw;
    $('adm-secret').hidden = false;
  }
  document.querySelector('.js-copy').addEventListener('click', function () {
    navigator.clipboard.writeText($('adm-secret-text').textContent).then(function () { toast('Скопировано'); });
  });

  function render(st) {
    keepBackup(st.backup);
    var t = st.traffic || {}, total = 0;
    Object.keys(t).forEach(function (k) { total += t[k]; });
    var live = st.live;
    $('adm-stats').innerHTML = '';
    [
      ['Видео жителей сейчас', live.active + ' из ' + live.max],
      ['Видео жителей сегодня', Math.round(live.used_min) + ' из ' + Math.round(live.budget_min) + ' мин'],
      ['Трафик за месяц', mb(total) + ' из ~100 ГБ'],
      ['Из них жители', mb((t.stream_res || 0) + (t.snap_res || 0))],
    ].forEach(function (x) {
      var d = document.createElement('div'); d.className = 'adm-stat';
      d.innerHTML = '<small></small><b></b>'; d.querySelector('small').textContent = x[0]; d.querySelector('b').textContent = x[1];
      $('adm-stats').appendChild(d);
    });
    var tb = $('adm-list'); tb.innerHTML = '';
    if (!st.residents.length) { tb.innerHTML = '<tr><td colspan="4" class="muted">Пока никого. Создайте аккаунт выше.</td></tr>'; return; }
    st.residents.forEach(function (u) {
      var tr = document.createElement('tr'); if (u.disabled) tr.className = 'off';
      tr.innerHTML = '<td class="mono"></td><td></td><td></td><td class="adm-actions"></td>';
      tr.children[0].textContent = u.login; tr.children[1].textContent = u.name || '—'; tr.children[2].textContent = when(u.last_seen, st.now);
      var acts = tr.children[3];
      function btn(label, action, cls) {
        var b = document.createElement('button'); b.className = 'btn small ' + (cls || 'flat'); b.textContent = label;
        b.addEventListener('click', function () {
          if (action === 'delete' && b.dataset.sure !== '1') { b.dataset.sure = '1'; b.textContent = 'Точно удалить?'; return; }
          post('/api/admin/residents/' + encodeURIComponent(u.id) + '/' + action).then(function (j) {
            keepBackup(j.backup);
            if (j.password) showSecret(u.login, j.password);
            load();
          }).catch(function (e) { toast(e.message, true); });
        });
        acts.appendChild(b);
      }
      btn('Новый пароль', 'reset');
      btn(u.disabled ? 'Включить' : 'Отключить', u.disabled ? 'enable' : 'disable');
      btn('Удалить', 'delete', 'flat danger');
      tb.appendChild(tr);
    });
  }

  function load() {
    return fetch('/api/admin/state').then(function (r) { return r.json(); }).then(render)
      .catch(function (e) { toast('Не загрузилось: ' + e.message, true); });
  }

  $('adm-new').addEventListener('submit', function (e) {
    e.preventDefault();
    var f = e.target;
    post('/api/admin/residents', { login: f.login.value, name: f.name.value }).then(function (j) {
      keepBackup(j.backup); showSecret(j.login, j.password); f.reset(); load();
    }).catch(function (err) { toast(err.message, true); });
  });

  // The free Key Value can forget the list on restart: hand back the signed copy kept here.
  var saved = null;
  try { saved = localStorage.getItem(BACKUP_KEY); } catch (e) {}
  (saved ? post('/api/admin/restore', { blob: saved }).then(function (j) { if (j.restored) toast('Список жителей восстановлен из резервной копии'); }).catch(function () {}) : Promise.resolve())
    .then(load);
})();
