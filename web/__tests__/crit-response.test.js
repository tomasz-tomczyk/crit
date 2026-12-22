'use strict';
// Unit tests for crit-response.js pure helpers and the history list renderer.
const { test } = require('node:test');
const assert = require('node:assert/strict');

// Minimal DOM shim for buildHistoryItem / renderHistory.
function makeEl(tag) {
  const el = {
    tagName: tag,
    children: [],
    className: '',
    dataset: {},
    hidden: false,
    textContent: '',
    attrs: {},
    title: '',
    setAttribute(k, v) { this.attrs[k] = String(v); },
    getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; },
    removeAttribute(k) { delete this.attrs[k]; },
    classList: {
      list: new Set(),
      add(c) { this.list.add(c); },
      contains(c) { return this.list.has(c); },
    },
    appendChild(c) { this.children.push(c); return c; },
    replaceChildren(...c) { this.children = c; },
    querySelector(sel) {
      const cls = sel.replace(/^\./, '');
      const stack = [...this.children];
      while (stack.length) {
        const n = stack.shift();
        if (String(n.className).split(' ').includes(cls)) return n;
        stack.push(...n.children);
      }
      return null;
    },
  };
  return el;
}
const byId = {};
global.document = { createTextNode: (t) => ({ nodeType: 3, textContent: t, className: '', children: [] }), createElement: makeEl, createElementNS: (_ns, tag) => makeEl(tag), getElementById: (id) => byId[id] || null };
global.window = { crit: {} };

const response = require('../crit-response.js');

function texts(el) {
  return [el.textContent, ...el.children.flatMap(texts)].filter(Boolean);
}

test('STATES are listed Approve, Request changes, Comment with A/R/C keys', () => {
  assert.deepEqual(response.STATES.map((st) => st.label), ['Approve', 'Request changes', 'Comment']);
  assert.deepEqual(response.STATES.map((st) => st.key), ['a', 'r', 'c']);
});

test('stateLabel uses GitHub-style labels', () => {
  assert.equal(response.stateLabel('commented'), 'Comment');
  assert.equal(response.stateLabel('approved'), 'Approve');
  assert.equal(response.stateLabel('changes_requested'), 'Request changes');
});

test('describeResponse names author, verb and round', () => {
  assert.equal(response.describeResponse({ author: 'Ana', state: 'approved', review_round: 3 }), 'Ana approved round 3');
  assert.equal(response.describeResponse({ state: 'changes_requested', review_round: 1 }), 'Reviewer requested changes round 1');
  assert.equal(response.describeResponse({ author: 'Bo', state: 'commented' }), 'Bo commented');
});

test('defaultState matches the server inference', () => {
  assert.equal(response.defaultState(0), 'approved');
  assert.equal(response.defaultState(3), 'commented');
});

test('finishHeading', () => {
  assert.equal(response.finishHeading('approved', true), 'Approved');
  assert.equal(response.finishHeading('changes_requested', false), 'Changes requested');
  assert.equal(response.finishHeading('commented', false), 'Review Complete');
  assert.equal(response.finishHeading(undefined, false), 'Review Complete');
});

test('newestFirst does not mutate its input', () => {
  const list = [{ id: 'a' }, { id: 'b' }];
  assert.deepEqual(response.newestFirst(list).map((r) => r.id), ['b', 'a']);
  assert.deepEqual(list.map((r) => r.id), ['a', 'b']);
  assert.deepEqual(response.newestFirst(null), []);
});

test('buildHistoryItem renders icon, author first, verb, round, origin and summary', () => {
  const li = response.buildHistoryItem({
    id: 'resp_1', state: 'changes_requested', author: 'Ana', review_round: 2, body: 'Fix the tests', origin: 'web',
  });
  assert.equal(li.className, 'crit-response-item crit-response-item--changes_requested');
  assert.equal(li.dataset.responseId, 'resp_1');
  assert.equal(li.children[0].tagName, 'svg');
  const head = li.children[1];
  assert.equal(head.className, 'crit-response-item-head');
  const parts = head.children.filter((c) => c.nodeType !== 3);
  assert.equal(texts(head).join(''), 'Ana requested changes round 2 via web');
  assert.equal(parts[1].className, 'crit-response-verb crit-response-verb--changes_requested');
  assert.equal(parts[3].title, 'Submitted on crit-web');
  assert.equal(li.children[2].textContent, 'Fix the tests');
});

test('buildHistoryItem skips the body when the summary is empty', () => {
  const li = response.buildHistoryItem({ id: 'r', state: 'approved', author: 'Bo' });
  assert.equal(li.children.length, 2);
});

test('renderHistory hides an empty section and lists newest first', () => {
  const section = makeEl('section');
  const heading = section.appendChild(makeEl('h3'));
  const count = heading.appendChild(makeEl('span'));
  count.className = 'crit-response-history-count';
  const list = section.appendChild(makeEl('ol'));
  list.className = 'crit-response-list';

  response.renderHistory(section, []);
  assert.equal(section.hidden, true);

  response.renderHistory(section, [
    { id: 'a', state: 'commented', review_round: 1 },
    { id: 'b', state: 'approved', review_round: 2 },
  ]);
  assert.equal(section.hidden, false);
  assert.equal(count.textContent, '2');
  assert.deepEqual(list.children.map((li) => li.dataset.responseId), ['b', 'a']);
});

test('appendAuthor wraps bots in the author unit and leaves people alone', () => {
  const card = require('../crit-comment-card.js');
  assert.equal(card.isBotAuthor({ author: 'ana', author_type: 'user' }), false);
  assert.equal(card.isBotAuthor(null), false);
  assert.equal(card.isBotAuthor({ author: 'lint-bot[bot]' }), true);
  assert.equal(card.isBotAuthor({ author: 'Lint-Bot [BOT]' }), true);

  const human = makeEl('div');
  const name = makeEl('span');
  name.textContent = '@ana';
  card.appendAuthor(human, { author: 'ana' }, name, '@');
  assert.deepEqual(human.children, [name]);

  const parent = makeEl('div');
  const chip = makeEl('span');
  const unit = card.appendAuthor(parent, { author: 'lint-bot[bot]', author_type: 'service_account' }, chip, '@');
  assert.equal(unit.className, 'crit-author crit-author--bot');
  assert.equal(unit.title, 'lint-bot[bot] · service account');
  assert.equal(chip.textContent, '@lint-bot');
  assert.equal(unit.children[0], chip);
  const label = unit.children[1];
  assert.equal(label.className, 'crit-bot-label');
  assert.equal(label.children[0].textContent, 'bot');
  assert.equal(label.children[0].getAttribute('aria-hidden'), 'true');
  assert.equal(label.children[1].className, 'crit-sr-only');
  assert.equal(label.children[1].textContent, 'service account');

  const spaced = makeEl('span');
  card.appendAuthor(makeEl('div'), { author: 'ci agent [Bot]' }, spaced, '');
  assert.equal(spaced.textContent, 'ci agent');
});

test('canSend: Approve always; Comment and Request changes need comments or a summary', () => {
  assert.equal(response.canSend('approved', 0, ''), true);
  assert.equal(response.canSend('commented', 0, '  '), false);
  assert.equal(response.canSend('changes_requested', 0, ''), false);
  assert.equal(response.canSend('commented', 2, ''), true);
  assert.equal(response.canSend('changes_requested', 0, 'Fix it'), true);
});

test('isMac picks the key hint platform', () => {
  assert.equal(response.isMac({ platform: 'MacIntel' }), true);
  assert.equal(response.isMac({ platform: 'Win32' }), false);
  assert.equal(response.isMac({ userAgent: 'iPhone' }), true);
});

test('setFinishButton renders the count, title and waiting state', () => {
  const btn = makeEl('button');
  const toggle = makeEl('button');
  byId.responseToggle = toggle;

  response.setFinishButton(btn, { pending: 3 });
  assert.deepEqual(btn.children.map((c) => c.textContent), ['Finish review', '3', ', 3 pending comments']);
  assert.equal(btn.children[1].hidden, false);
  assert.equal(btn.title, 'Finish as Comment');
  assert.equal(btn.getAttribute('aria-disabled'), null);

  response.setFinishButton(btn, { pending: 0 });
  assert.deepEqual(btn.children.map((c) => c.textContent), ['Finish review', '0']);
  assert.equal(btn.children[1].hidden, true);
  assert.equal(btn.title, 'Finish as Approve');

  response.setFinishButton(btn, { waiting: true });
  assert.equal(btn.children[0].className, 'crit-response-spinner');
  assert.equal(btn.children[1].textContent, 'Waiting for agent');
  assert.equal(btn.getAttribute('aria-disabled'), 'true');
  assert.equal(toggle.getAttribute('aria-disabled'), 'true');
  assert.equal(btn.disabled, false);

  btn.dataset.promptTrustTitle = 'Review project prompts before finishing';
  response.setFinishButton(btn, { pending: 1 });
  assert.equal(btn.title, 'Review project prompts before finishing');
  assert.equal(toggle.getAttribute('aria-disabled'), null);
  delete byId.responseToggle;
});

test('setBusy disables the Finish buttons with aria-busy and enables them again', () => {
  for (const id of ['finishBtn', 'responseToggle', 'responseSubmit']) byId[id] = makeEl('button');
  response.setBusy(true);
  for (const id of ['finishBtn', 'responseToggle', 'responseSubmit']) {
    assert.equal(byId[id].disabled, true, id);
    assert.equal(byId[id].getAttribute('aria-busy'), 'true', id);
  }
  response.setBusy(false);
  for (const id of ['finishBtn', 'responseToggle', 'responseSubmit']) {
    assert.equal(byId[id].disabled, false, id);
    assert.equal(byId[id].getAttribute('aria-busy'), null, id);
    delete byId[id];
  }
});

test('showFinishError reports false before the dialog is wired', () => {
  assert.equal(response.showFinishError('boom'), false);
});

test('setFinishButton keeps the busy lock while a finish is sent', () => {
  const btn = makeEl('button');
  byId.finishBtn = btn;
  response.setBusy(true);
  response.setFinishButton(btn, { pending: 2 });
  assert.equal(btn.disabled, true);
  response.setBusy(false);
  response.setFinishButton(btn, { pending: 2 });
  assert.equal(btn.disabled, false);
  delete byId.finishBtn;
});

// Wires a fake Finish dialog through init and returns its parts. Runs last:
// before init, showFinishError and resetDraft are no-ops (tested above).
function wireDialog() {
  function node(extra) {
    const handlers = {};
    return Object.assign({
      dataset: {}, attrs: {},
      addEventListener(type, fn) { (handlers[type] = handlers[type] || []).push(fn); },
      fire(type, ev) { (handlers[type] || []).forEach(fn => fn(ev)); },
      setAttribute(k, v) { this.attrs[k] = String(v); },
      getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; },
      removeAttribute(k) { delete this.attrs[k]; },
      classList: { toggle() {}, contains() { return true; } },
      focus() {},
    }, extra);
  }
  const radios = ['approved', 'changes_requested', 'comment'].map(value =>
    node({ name: 'state', value, checked: false, disabled: false }));
  const summary = node({ value: '' });
  const error = node({ textContent: 'Add a comment or a summary.', hidden: true, id: 'responseError' });
  const closeBtn = node({});
  let submits = 0;
  const form = node({
    requestSubmit() { submits++; },
    querySelector(sel) {
      if (sel.includes(':checked')) return radios.find(r => r.checked) || null;
      const m = sel.match(/value="([^"]+)"/);
      return m ? radios.find(r => r.value === m[1]) || null : null;
    },
  });
  const dialog = node({
    open: false,
    showModal() { this.open = true; },
    close() { this.open = false; this.fire('close', {}); },
    querySelector(sel) {
      if (sel === 'form') return form;
      if (sel === 'textarea') return summary;
      if (sel === '.crit-response-error') return error;
      if (sel === '[data-response-close]') return closeBtn;
      return null;
    },
    querySelectorAll() { return []; },
  });
  byId.responseDialog = dialog;
  byId.responseToggle = node({ disabled: false });
  byId.finishBtn = node({ disabled: false });
  global.MutationObserver = class { observe() {} };
  response.init({ getUnresolvedCount: () => 1 });
  return { dialog, radios, summary, closeBtn, submits: () => submits };
}

function key(target, k, mods) {
  const ev = Object.assign({ key: k, target, stopped: false, prevented: false,
    stopPropagation() { this.stopped = true; }, preventDefault() { this.prevented = true; } }, mods);
  return ev;
}

test('dialog keys: page shortcuts never see them; Shift does not pick or submit', () => {
  const d = wireDialog();
  d.dialog.showModal();
  const radio = d.radios[2];
  radio.checked = true;

  const del = key(d.closeBtn, 'd');
  d.dialog.fire('keydown', del);
  assert.equal(del.stopped, true, 'd must not reach the page shortcut listener');
  assert.equal(del.prevented, false);

  const shiftA = key(d.closeBtn, 'A', { shiftKey: true });
  d.dialog.fire('keydown', shiftA);
  assert.equal(shiftA.stopped, true);
  assert.equal(d.radios[0].checked, false, 'Shift+A picks nothing');

  d.dialog.fire('keydown', key(d.closeBtn, 'a'));
  assert.equal(d.radios[0].checked, true, 'a picks Approve');

  d.dialog.fire('keydown', key(radio, 'Enter', { shiftKey: true }));
  d.dialog.fire('keydown', key(radio, 'Enter', { altKey: true }));
  assert.equal(d.submits(), 0, 'Shift/Alt+Enter on a radio does not submit');
  d.dialog.fire('keydown', key(radio, 'Enter'));
  d.dialog.fire('keydown', key(d.summary, 'Enter', { metaKey: true }));
  assert.equal(d.submits(), 2);
});

test('resetDraft clears the summary and closes an open dialog', () => {
  wireDialog();
  const dialog = byId.responseDialog;
  const summary = dialog.querySelector('textarea');
  dialog.showModal();
  summary.value = 'half written';
  response.resetDraft();
  assert.equal(summary.value, '');
  assert.equal(dialog.open, false);
});
