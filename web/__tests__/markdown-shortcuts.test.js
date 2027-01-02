const { describe, it } = require('node:test');
const assert = require('node:assert/strict');
const path = require('node:path');
const fs = require('node:fs');

function loadShared(docOverride) {
  const src = fs.readFileSync(path.join(__dirname, '..', 'crit-shared.js'), 'utf8');
  const win = {};
  const doc = docOverride || { cookie: '' };
  const fn = new Function('window', 'document', src + '\nreturn window;');
  fn(win, doc);
  return win.crit.shared;
}

function makeTextarea(value, selStart, selEnd) {
  const listeners = {};
  const ta = {
    value,
    selectionStart: selStart,
    selectionEnd: selEnd,
    inputEvents: 0,
    addEventListener(type, fn) {
      if (!listeners[type]) listeners[type] = [];
      listeners[type].push(fn);
    },
    dispatchEvent(e) {
      if (e.type === 'input') ta.inputEvents++;
      (listeners[e.type] || []).forEach((fn) => fn(e));
    },
    setSelectionRange(start, end) {
      ta.selectionStart = start;
      ta.selectionEnd = end;
    },
    setRangeText(replacement, start, end) {
      ta.value = ta.value.slice(0, start) + replacement + ta.value.slice(end);
    },
  };
  return ta;
}

function makeKeyEvent(key, opts) {
  const ev = Object.assign({
    type: 'keydown',
    key,
    ctrlKey: false,
    metaKey: false,
    shiftKey: false,
    altKey: false,
    isComposing: false,
    keyCode: 0,
    prevented: false,
    stopped: false,
    preventDefault() { ev.prevented = true; },
    stopPropagation() { ev.stopped = true; },
  }, opts);
  return ev;
}

describe('markdown formatting shortcuts (#1185)', () => {
  const shared = loadShared();

  describe('formatMarkdownShortcut', () => {
    it('wraps selected text with bold, italic, and inline code markers', () => {
      const b = shared.formatMarkdownShortcut('hello world', 6, 11, 'b');
      assert.equal(b.value, 'hello **world**');
      assert.equal(b.selectionStart, 8);
      assert.equal(b.selectionEnd, 13);

      const i = shared.formatMarkdownShortcut('hello world', 6, 11, 'i');
      assert.equal(i.value, 'hello *world*');
      assert.equal(i.selectionStart, 7);
      assert.equal(i.selectionEnd, 12);

      const e = shared.formatMarkdownShortcut('run test now', 4, 8, 'e');
      assert.equal(e.value, 'run `test` now');
      assert.equal(e.selectionStart, 5);
      assert.equal(e.selectionEnd, 9);
    });

    it('inserts marker pair with cursor inside when selection is empty', () => {
      const b = shared.formatMarkdownShortcut('hello ', 6, 6, 'b');
      assert.equal(b.value, 'hello ****');
      assert.equal(b.selectionStart, 8);
      assert.equal(b.selectionEnd, 8);

      const i = shared.formatMarkdownShortcut('', 0, 0, 'i');
      assert.equal(i.value, '**');
      assert.equal(i.selectionStart, 1);
      assert.equal(i.selectionEnd, 1);

      const e = shared.formatMarkdownShortcut('a b', 2, 2, 'e');
      assert.equal(e.value, 'a ``b');
      assert.equal(e.selectionStart, 3);
      assert.equal(e.selectionEnd, 3);
    });

    it('toggles markers off when already wrapped outside or inside selection', () => {
      const unwrapOutside = shared.formatMarkdownShortcut('hello **world**!', 8, 13, 'b');
      assert.equal(unwrapOutside.value, 'hello world!');
      assert.equal(unwrapOutside.selectionStart, 6);
      assert.equal(unwrapOutside.selectionEnd, 11);

      const unwrapInside = shared.formatMarkdownShortcut('hello **world**!', 6, 15, 'b');
      assert.equal(unwrapInside.value, 'hello world!');
      assert.equal(unwrapInside.selectionStart, 6);
      assert.equal(unwrapInside.selectionEnd, 11);

      const unwrapCode = shared.formatMarkdownShortcut('call `foo`', 6, 9, 'e');
      assert.equal(unwrapCode.value, 'call foo');
      assert.equal(unwrapCode.selectionStart, 5);
      assert.equal(unwrapCode.selectionEnd, 8);
    });

    it('does not confuse italic * with bold ** markers', () => {
      // Bold text with inner word selected: Cmd+I wraps into ***world***
      const boldToBoldItalic = shared.formatMarkdownShortcut('**world**', 2, 7, 'i');
      assert.equal(boldToBoldItalic.value, '***world***');
      assert.equal(boldToBoldItalic.selectionStart, 3);
      assert.equal(boldToBoldItalic.selectionEnd, 8);

      // Bold+italic text: Cmd+I removes only the italic marker, leaving **world**
      const backToBold = shared.formatMarkdownShortcut('***world***', 3, 8, 'i');
      assert.equal(backToBold.value, '**world**');
      assert.equal(backToBold.selectionStart, 2);
      assert.equal(backToBold.selectionEnd, 7);

      // Selecting **world** itself and pressing Cmd+I wraps, does not unwrap bold
      const wrapBoldSelection = shared.formatMarkdownShortcut('**world**', 0, 9, 'i');
      assert.equal(wrapBoldSelection.value, '***world***');
      assert.equal(wrapBoldSelection.selectionStart, 1);
      assert.equal(wrapBoldSelection.selectionEnd, 10);
    });

    it('formats links for selected text, selected URL, and empty selection', () => {
      const textLink = shared.formatMarkdownShortcut('see docs here', 4, 8, 'k');
      assert.equal(textLink.value, 'see [docs](url) here');
      assert.equal(textLink.value.slice(textLink.selectionStart, textLink.selectionEnd), 'url');

      const urlLink = shared.formatMarkdownShortcut('check https://example.com/a', 6, 27, 'k');
      assert.equal(urlLink.value, 'check [](https://example.com/a)');
      assert.equal(urlLink.selectionStart, 7);
      assert.equal(urlLink.selectionEnd, 7);

      const emptyLink = shared.formatMarkdownShortcut('hi ', 3, 3, 'k');
      assert.equal(emptyLink.value, 'hi [](url)');
      assert.equal(emptyLink.selectionStart, 4);
      assert.equal(emptyLink.selectionEnd, 4);
    });

    it('matches uppercase keys (e.g. CapsLock) and returns null for unknown keys', () => {
      const upper = shared.formatMarkdownShortcut('abc', 0, 3, 'B');
      assert.equal(upper.value, '**abc**');
      assert.equal(shared.formatMarkdownShortcut('abc', 0, 3, 'x'), null);
    });
  });

  describe('attachMarkdownShortcuts', () => {
    it('handles Ctrl and Cmd shortcuts and dispatches input event', () => {
      const ta = makeTextarea('fix bug', 4, 7);
      shared.attachMarkdownShortcuts(ta);

      const ev1 = makeKeyEvent('b', { ctrlKey: true });
      ta.dispatchEvent(ev1);
      assert.equal(ev1.prevented, true);
      assert.equal(ev1.stopped, true);
      assert.equal(ta.value, 'fix **bug**');
      assert.equal(ta.selectionStart, 6);
      assert.equal(ta.selectionEnd, 9);
      assert.equal(ta.inputEvents, 1);

      const ev2 = makeKeyEvent('b', { metaKey: true });
      ta.dispatchEvent(ev2);
      assert.equal(ta.value, 'fix bug');
      assert.equal(ta.inputEvents, 2);
    });

    it('ignores shortcuts while IME is composing', () => {
      const ta = makeTextarea('hello', 0, 5);
      shared.attachMarkdownShortcuts(ta);

      const evComposing = makeKeyEvent('b', { metaKey: true, isComposing: true });
      ta.dispatchEvent(evComposing);
      assert.equal(evComposing.prevented, false);
      assert.equal(ta.value, 'hello');

      const evKeyCode229 = makeKeyEvent('b', { ctrlKey: true, keyCode: 229 });
      ta.dispatchEvent(evKeyCode229);
      assert.equal(evKeyCode229.prevented, false);
      assert.equal(ta.value, 'hello');
    });

    it('ignores events with Shift, Alt, or no primary modifier', () => {
      const ta = makeTextarea('hello', 0, 5);
      shared.attachMarkdownShortcuts(ta);

      for (const opts of [
        { metaKey: true, shiftKey: true },
        { ctrlKey: true, shiftKey: true },
        { ctrlKey: true, altKey: true },
        { altKey: true },
        {},
      ]) {
        const ev = makeKeyEvent('i', opts);
        ta.dispatchEvent(ev);
        assert.equal(ev.prevented, false);
        assert.equal(ta.value, 'hello');
      }
    });

    it('is idempotent when attached multiple times to the same textarea', () => {
      const ta = makeTextarea('word', 0, 4);
      shared.attachMarkdownShortcuts(ta);
      shared.attachMarkdownShortcuts(ta);

      ta.dispatchEvent(makeKeyEvent('e', { ctrlKey: true }));
      assert.equal(ta.value, '`word`');
      assert.equal(ta.inputEvents, 1);
    });

    it('uses document.execCommand insertText when available to preserve undo stack', () => {
      let execCalls = 0;
      const ta = makeTextarea('hello world', 6, 11);
      const doc = {
        cookie: '',
        execCommand(cmd, _showUI, text) {
          execCalls++;
          assert.equal(cmd, 'insertText');
          ta.setRangeText(text, ta.selectionStart, ta.selectionEnd);
          return true;
        },
      };
      const sharedWithExec = loadShared(doc);
      sharedWithExec.attachMarkdownShortcuts(ta);

      ta.dispatchEvent(makeKeyEvent('b', { metaKey: true }));
      assert.equal(execCalls, 1);
      assert.equal(ta.value, 'hello **world**');
      assert.equal(ta.selectionStart, 8);
      assert.equal(ta.selectionEnd, 13);
      // Native execCommand fires input in real browsers, so fallback must not double-fire.
      assert.equal(ta.inputEvents, 0);
    });
  });

  describe('form wiring', () => {
    it('wires attachMarkdownShortcuts in comment, reply, live-mode, and response forms', () => {
      for (const file of ['app.js', 'crit-comment-form.js', 'live-mode.js', 'crit-response.js']) {
        const src = fs.readFileSync(path.join(__dirname, '..', file), 'utf8');
        assert.match(src, /attachMarkdownShortcuts/, `${file} should wire attachMarkdownShortcuts`);
      }
    });
  });
});
