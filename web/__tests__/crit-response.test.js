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
    appendChild(c) { this.children.push(c); return c; },
    replaceChildren(...c) { this.children = c; },
    querySelector(sel) {
      const cls = sel.replace(/^\./, '');
      const stack = [...this.children];
      while (stack.length) {
        const n = stack.shift();
        if (n.className.split(' ').includes(cls)) return n;
        stack.push(...n.children);
      }
      return null;
    },
  };
  return el;
}
global.document = { createElement: makeEl };
global.window = { crit: {} };

const response = require('../crit-response.js');

function texts(el) {
  return [el.textContent, ...el.children.flatMap(texts)].filter(Boolean);
}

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

test('buildHistoryItem renders state badge, text, origin and summary', () => {
  const li = response.buildHistoryItem({
    id: 'resp_1', state: 'changes_requested', author: 'Ana', review_round: 2, body: 'Fix the tests', origin: 'web',
  });
  assert.equal(li.className, 'crit-response-item crit-response-item--changes_requested');
  assert.equal(li.dataset.responseId, 'resp_1');
  const all = texts(li);
  assert.ok(all.includes('Request changes'));
  assert.ok(all.includes('Ana requested changes round 2'));
  assert.ok(all.includes('web'));
  assert.ok(all.includes('Fix the tests'));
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

test('bot badge renders only for service accounts', () => {
  const card = require('../crit-comment-card.js');
  assert.equal(card.buildBotBadge({ author: 'ana', author_type: 'user' }), null);
  assert.equal(card.buildBotBadge(null), null);
  const badge = card.buildBotBadge({ author: 'ci[bot]', author_type: 'service_account' });
  assert.equal(badge.className, 'crit-author-badge crit-author-badge--bot');
  assert.equal(badge.textContent, 'bot');
  const parent = makeEl('div');
  card.appendBotBadge(parent, { author_type: 'identity' });
  assert.equal(parent.children.length, 0);
  card.appendBotBadge(parent, { author_type: 'service_account' });
  assert.equal(parent.children.length, 1);
});
