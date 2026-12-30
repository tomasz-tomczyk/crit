'use strict';
(function (root, factory) {
  var api = factory();
  if (typeof module === 'object' && module.exports) module.exports = api;
  else {
    root.crit = root.crit || {};
    root.crit.live = root.crit.live || {};
    root.crit.live.shortcut = api;
  }
})(typeof window !== 'undefined' ? window : globalThis, function () {
  function handleShortcut(ev, ctx) {
    if (ctx.focusInInput) return;
    var isHelpKey = ev.key === '?' ||
      (!/^[a-zA-Z]$/.test(ev.key || '') && ev.shiftKey && !ev.ctrlKey && !ev.altKey && !ev.metaKey && ev.code === 'Slash');
    if (isHelpKey) {
      if (typeof ev.preventDefault === 'function') ev.preventDefault();
      if (typeof ev.stopImmediatePropagation === 'function') ev.stopImmediatePropagation();
      if (typeof ctx.toggleShortcuts === 'function') ctx.toggleShortcuts();
      return;
    }
    if (ctx.settingsOpen) return;
    var target = ev.target;
    var tag = target && target.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || (target && target.isContentEditable)) return;
    var interactive = target && target.closest && target.closest(
      'button, a[href], select, summary, [role="button"], [role="link"], [role="radio"], [role="checkbox"], [role="switch"], [role="tab"], [role="menuitem"], [role="option"], [role="slider"], [role="combobox"], [role="textbox"], [role="spinbutton"]'
    );
    if (interactive && [' ', 'Enter', 'ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Home', 'End'].indexOf(ev.key) !== -1) return;
    var action = typeof ctx.actionForEvent === 'function' ? ctx.actionForEvent(ev) : '';
    // Shift+F triggers Finish Review for parity with code-review mode.
    // Match against `key` (case-sensitive 'F' arrives when shift is held)
    // AND require shiftKey, so plain 'f' on layouts where shift produces a
    // different glyph still works. Ignore when other modifiers are pressed
    // — we don't want Cmd+Shift+F (browser find-in-page) to be hijacked.
    var nonAsciiCode = !/^[\x00-\x7f]+$/.test(ev.key || '') ? (ev.code || '') : '';
    if (action === 'finish_review' || (!ctx.actionForEvent && ev.shiftKey && !ev.ctrlKey && !ev.metaKey && !ev.altKey
        && (ev.key === 'F' || ev.key === 'f' || nonAsciiCode === 'KeyF'))) {
      if (typeof ctx.finishReview === 'function') {
        if (typeof ev.preventDefault === 'function') ev.preventDefault();
        ctx.finishReview();
      }
      return;
    }
    if (action === 'toggle_pin_mode' || (!ctx.actionForEvent && (ev.key === 'p' || ev.key === 'P'
        || (!ev.shiftKey && !ev.ctrlKey && !ev.metaKey && !ev.altKey && nonAsciiCode === 'KeyP')))) {
      if (typeof ev.preventDefault === 'function') ev.preventDefault();
      if (typeof ev.stopPropagation === 'function') ev.stopPropagation();
      ctx.setMode(ctx.getMode() === 'pin' ? 'navigate' : 'pin');
      return;
    }
    if (ev.key === 'Escape') {
      if (ctx.getMode() === 'pin') ctx.setMode('navigate');
      return;
    }
  }
  return { handleShortcut };
});
