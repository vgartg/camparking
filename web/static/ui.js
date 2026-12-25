// Small helpers for every page: input masks, form errors in the site's own
// style instead of the browser's bubbles, copy buttons and dismissible notices.
(function () {
  'use strict';

  // ---------- masks: +7 (900) 123-45-67 and a 12-digit contract number ----------
  function phoneDigits(v) {
    var d = v.replace(/\D/g, '');
    if (!d) return '';
    if (d[0] === '8') d = '7' + d.slice(1);
    else if (d[0] !== '7') d = '7' + d;
    return d.slice(0, 11);
  }
  function formatPhone(d) {
    if (!d) return '';
    var s = '+7', r = d.slice(1);
    if (r.length) s += ' (' + r.slice(0, 3);
    if (r.length >= 3) s += ')';
    if (r.length > 3) s += ' ' + r.slice(3, 6);
    if (r.length > 6) s += '-' + r.slice(6, 8);
    if (r.length > 8) s += '-' + r.slice(8, 10);
    return s;
  }
  function bind(el, fmt) {
    var apply = function () {
      var v = fmt(el.value);
      if (v !== el.value) {
        el.value = v;
        try { el.setSelectionRange(v.length, v.length); } catch (e) { /* no selection on this type */ }
      }
    };
    el.addEventListener('input', apply);
    apply();
  }
  document.querySelectorAll('input[data-mask="phone"]').forEach(function (el) {
    bind(el, function (v) { return formatPhone(phoneDigits(v)); });
    el.addEventListener('keydown', function (e) {
      // Backspace right after a bracket or dash removes the digit before it too
      if (e.key === 'Backspace' && el.selectionStart === el.value.length && /[\s()\-]$/.test(el.value)) {
        e.preventDefault();
        var d = phoneDigits(el.value);
        el.value = formatPhone(d.length > 1 ? d.slice(0, -1) : '');
      }
    });
  });
  document.querySelectorAll('input[data-mask="contract"]').forEach(function (el) {
    bind(el, function (v) { return v.replace(/\D/g, '').slice(0, 12); });
  });

  // ---------- form errors ----------
  function holder(el) {
    return el.closest('.check, .seg, .field') || el;
  }
  function messageFor(el) {
    var v = el.validity;
    if (el.dataset.msg && !v.valid) return el.dataset.msg;
    if (v.valueMissing) {
      if (el.type === 'checkbox') return 'Отметьте, чтобы продолжить';
      if (el.type === 'radio') return 'Выберите вариант';
      return 'Заполните это поле';
    }
    if (v.tooShort) return 'Не короче ' + el.minLength + ' символов';
    if (v.rangeUnderflow || v.rangeOverflow || v.stepMismatch || v.badInput) return 'Введите число от ' + (el.min || 1) + ' до ' + (el.max || '…');
    if (v.patternMismatch || v.typeMismatch) return el.title || 'Проверьте формат';
    return el.validationMessage;
  }
  function clearError(box) {
    box.classList.remove('invalid');
    var next = box.nextElementSibling;
    if (next && next.classList.contains('field-error')) next.remove();
  }
  function showError(el, text) {
    var box = holder(el);
    clearError(box);
    box.classList.add('invalid');
    var e = document.createElement('div');
    e.className = 'field-error';
    e.textContent = text;
    box.insertAdjacentElement('afterend', e);
  }
  document.querySelectorAll('form').forEach(function (form) {
    form.noValidate = true;
    form.addEventListener('submit', function (ev) {
      var first = null, seen = {};
      form.querySelectorAll('input, select, textarea').forEach(function (el) {
        if (el.type === 'radio') {
          if (seen[el.name]) return;
          seen[el.name] = 1;
        }
        clearError(holder(el));
        if (!el.willValidate || el.checkValidity()) return;
        showError(el, messageFor(el));
        if (!first) first = el;
      });
      if (first) { ev.preventDefault(); first.focus(); }
    });
    form.addEventListener('input', function (ev) { clearError(holder(ev.target)); });
    form.addEventListener('change', function (ev) { clearError(holder(ev.target)); });
  });

  // ---------- copy buttons ----------
  document.querySelectorAll('[data-copy]').forEach(function (btn) {
    btn.addEventListener('click', function () {
      var src = document.getElementById(btn.dataset.copy);
      var text = src ? src.textContent.trim() : '';
      var done = function () {
        btn.classList.add('copied'); btn.title = 'Скопировано';
        setTimeout(function () { btn.classList.remove('copied'); btn.title = 'Скопировать'; }, 1600);
      };
      if (navigator.clipboard && navigator.clipboard.writeText) navigator.clipboard.writeText(text).then(done, function () {});
      else {
        var r = document.createRange(); r.selectNodeContents(src);
        var s = getSelection(); s.removeAllRanges(); s.addRange(r);
        try { document.execCommand('copy'); done(); } catch (e) { /* the text stays selected */ }
      }
    });
  });

  // ---------- dismissible notices ----------
  document.querySelectorAll('[data-dismiss]').forEach(function (btn) {
    btn.addEventListener('click', function () {
      document.cookie = btn.dataset.dismiss + '=1; path=/; max-age=2592000; SameSite=Lax; Secure';
      btn.closest('.notice').remove();
    });
  });
})();

// "Install as an app" hint: phones only, not when already opened from the home screen
(function () {
  var hint = document.getElementById('app-hint');
  if (!hint) return;
  var standalone = window.matchMedia('(display-mode: standalone)').matches || navigator.standalone === true;
  var ios = /iPhone|iPad|iPod/.test(navigator.userAgent) || (/Macintosh/.test(navigator.userAgent) && navigator.maxTouchPoints > 1);
  var phone = ios || /Android|Mobile/.test(navigator.userAgent);
  if (standalone || !phone || /(?:^|;\s*)dw_hide_app=1/.test(document.cookie)) return;
  var how = hint.querySelector('.app-how');
  how.textContent = ios ? how.getAttribute('data-ios') : how.getAttribute('data-android');
  hint.hidden = false;
  var btn = hint.querySelector('.js-install'), prompt = null;
  window.addEventListener('beforeinstallprompt', function (e) {
    e.preventDefault(); prompt = e; btn.hidden = false;
  });
  btn.addEventListener('click', function () {
    if (!prompt) return;
    prompt.prompt();
    prompt.userChoice.then(function () { prompt = null; btn.hidden = true; });
  });
  window.addEventListener('appinstalled', function () { hint.hidden = true; });
})();
