// Input masks: a Russian phone number as +7 (900) 123-45-67 and a 12-digit
// Dom.ru contract number. People often start a phone with 8 — it becomes +7.
(function () {
  'use strict';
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
        try { el.setSelectionRange(v.length, v.length); } catch (e) { /* type without selection */ }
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
})();
