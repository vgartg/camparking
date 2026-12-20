// Closes the usual shortcuts to the browser's developer tools and the context
// menu. This is only a hurdle for casual visitors: the browser menu still opens
// the tools, and nothing secret is ever sent to the page anyway.
(function () {
  'use strict';
  document.addEventListener('keydown', function (e) {
    var k = (e.key || '').toLowerCase(), mod = e.ctrlKey || e.metaKey;
    if (e.key === 'F12' ||
        (mod && e.shiftKey && (k === 'i' || k === 'j' || k === 'c' || k === 'k')) ||
        (e.metaKey && e.altKey && (k === 'i' || k === 'j' || k === 'c')) ||
        (mod && k === 'u')) {
      e.preventDefault();
      e.stopPropagation();
    }
  }, true);
  document.addEventListener('contextmenu', function (e) {
    if (e.target.closest && e.target.closest('input, textarea')) return; // keep paste menu in fields
    e.preventDefault();
  }, true);
})();
