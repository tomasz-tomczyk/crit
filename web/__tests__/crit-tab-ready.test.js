'use strict';
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { create, formatReviewTitle } = require('../crit-tab-ready.js');

function fakeDocument(visibility) {
  return {
    title: 'Crit Review',
    visibilityState: visibility || 'visible',
  };
}

test('notifyRoundReady badges when tab is hidden', () => {
  const doc = fakeDocument('hidden');
  const ready = create({ document: doc, baseTitle: 'Crit Review' });
  const result = ready.notifyRoundReady();
  assert.equal(result.badged, true);
  assert.equal(ready.isBadgeActive(), true);
  assert.ok(doc.title.startsWith(ready.BADGE_PREFIX));
});

test('notifyRoundReady is a no-op when tab is visible', () => {
  const doc = fakeDocument('visible');
  const ready = create({ document: doc, baseTitle: 'Crit Review' });
  const result = ready.notifyRoundReady();
  assert.equal(result.badged, false);
  assert.equal(ready.isBadgeActive(), false);
  assert.equal(doc.title, 'Crit Review');
});

test('notifyRoundReady with force badges even when the tab is visible', () => {
  const doc = fakeDocument('visible');
  const ready = create({ document: doc, baseTitle: 'Crit Review' });
  const result = ready.notifyRoundReady({ force: true });
  assert.equal(result.badged, true);
  assert.equal(ready.isBadgeActive(), true);
});

// The browser Notification path was removed on purpose: crit serves on an
// ephemeral localhost port, so a permission grant never survives to the next
// run. Desktop notifications are server-side (notify_on_round_ready).
test('no browser Notification is constructed, even when one is granted globally', () => {
  const constructed = [];
  function FakeNotification(title, opts) { constructed.push({ title, opts }); }
  FakeNotification.permission = 'granted';
  const prior = globalThis.Notification;
  globalThis.Notification = FakeNotification;
  try {
    const ready = create({ document: fakeDocument('hidden'), baseTitle: 'Crit Review' });
    ready.notifyRoundReady();
    assert.equal(constructed.length, 0);
    assert.equal(ready.requestPermission, undefined);
    assert.equal(ready.lastNotification, undefined);
  } finally {
    if (prior === undefined) delete globalThis.Notification;
    else globalThis.Notification = prior;
  }
});

test('clearTabBadge restores title', () => {
  const doc = fakeDocument('hidden');
  const ready = create({ document: doc, baseTitle: 'Crit Review' });
  ready.notifyRoundReady();
  ready.clearTabBadge();
  assert.equal(ready.isBadgeActive(), false);
  assert.equal(doc.title, 'Crit Review');
});

test('setDocumentTitle keeps the badge prefix while the badge is active', () => {
  const doc = fakeDocument('hidden');
  const ready = create({ document: doc, baseTitle: 'Crit Review' });
  ready.notifyRoundReady();
  ready.setDocumentTitle('Crit Review — app.js');
  assert.equal(doc.title, ready.BADGE_PREFIX + 'Crit Review — app.js');
  ready.clearTabBadge();
  assert.equal(doc.title, 'Crit Review — app.js');
});

test('formatReviewTitle puts the repo name first', () => {
  const cases = [
    [{ git: true, repoName: 'crit', label: 'feat/x' }, 'crit · feat/x — Crit'],
    [{ git: true, label: 'feat/x' }, 'Crit — feat/x'],
    [{ git: true, repoName: 'crit' }, 'crit · review — Crit'],
    [{ repoName: 'notes', label: 'plan.md, a.go' }, 'notes · Crit — plan.md, a.go'],
    [{ label: 'plan.md' }, 'Crit — plan.md'],
    [{ title: 'agent 3', git: true, repoName: 'crit', label: 'feat/x' }, 'agent 3 — Crit'],
    [{ title: '  swarm  ', repoName: 'notes', label: 'plan.md' }, 'swarm — Crit'],
    [{ title: '   ', git: true, repoName: 'crit', label: 'feat/x' }, 'crit · feat/x — Crit'],
    [{ title: 42, label: 'plan.md' }, 'Crit — plan.md'],
  ];
  for (const [opts, want] of cases) {
    assert.equal(formatReviewTitle(opts), want);
  }
});
