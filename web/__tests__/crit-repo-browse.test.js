const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const repoBrowse = require('../crit-repo-browse.js');
const shortcuts = require('../crit-shortcuts.js');

test('buildRepoTree collapses single-child dirs and distinguishes changed vs unchanged files', () => {
  const paths = [
    'README.md',
    'cmd/crit/main.go',
    'internal/server/repo_files.go',
    'internal/server/server.go',
    'internal/vcs/git.go',
  ];
  const changedMap = {
    'internal/server/repo_files.go': { status: 'added', isChanged: true, viewed: false, commentCount: 0 },
    'README.md': { status: 'unchanged', isChanged: false, viewed: false, commentCount: 2 },
  };

  const tree = repoBrowse.buildRepoTree(paths, changedMap);

  // Single-child prefix cmd/crit is collapsed
  assert.ok(tree.children['cmd/crit'], 'expected cmd/crit collapsed folder');
  assert.equal(tree.children['cmd/crit'].hasChanged, false);
  assert.equal(tree.children['cmd/crit'].files[0].status, 'unchanged');
  assert.equal(tree.children['cmd/crit'].files[0].isChanged, false);

  // internal has two children (server, vcs) so stays uncollapsed
  assert.ok(tree.children.internal);
  assert.equal(tree.children.internal.hasChanged, true);
  assert.equal(tree.children.internal.children.server.hasChanged, true);
  assert.equal(tree.children.internal.children.vcs.hasChanged, false);

  const serverFiles = tree.children.internal.children.server.files;
  const repoFile = serverFiles.find(f => f.path === 'internal/server/repo_files.go');
  const serverFile = serverFiles.find(f => f.path === 'internal/server/server.go');
  assert.equal(repoFile.isChanged, true);
  assert.equal(repoFile.status, 'added');
  assert.equal(serverFile.isChanged, false);
  assert.equal(serverFile.status, 'unchanged');

  // Root README.md preserves commentCount
  const readme = tree.files.find(f => f.path === 'README.md');
  assert.equal(readme.isChanged, false);
  assert.equal(readme.commentCount, 2);
});

test('fuzzyFilter ranks exact and basename matches ahead of scattered matches', () => {
  const paths = [
    'docs/reference/server-guide.md',
    'internal/server/repo_files.go',
    'internal/server/server.go',
    'web/crit-repo-browse.js',
  ];

  const results = repoBrowse.fuzzyFilter(paths, 'server.go');
  assert.ok(results.length >= 1);
  assert.equal(results[0].path, 'internal/server/server.go');
  assert.ok(results[0].indices.length === 'server.go'.length);

  const repoResults = repoBrowse.fuzzyFilter(paths, 'repobrowse');
  assert.equal(repoResults.length, 1);
  assert.equal(repoResults[0].path, 'web/crit-repo-browse.js');

  const none = repoBrowse.fuzzyFilter(paths, 'zzzzzz');
  assert.equal(none.length, 0);
});

test('fuzzyFilter with empty query puts changed files first and respects limit', () => {
  const paths = ['a.go', 'b.go', 'c.go', 'd.go'];
  const results = repoBrowse.fuzzyFilter(paths, '', {
    limit: 3,
    changedSet: { 'c.go': true },
  });
  assert.deepEqual(results.map(r => r.path), ['c.go', 'a.go', 'b.go']);
});

test('formatByteSize formats bytes, KB, and MB cleanly', () => {
  assert.equal(repoBrowse.formatByteSize(512), '512 B');
  assert.equal(repoBrowse.formatByteSize(2048), '2 KB');
  assert.equal(repoBrowse.formatByteSize(1536), '1.5 KB');
  assert.equal(repoBrowse.formatByteSize(1024 * 1024), '1 MB');
  assert.equal(repoBrowse.formatByteSize(2.5 * 1024 * 1024), '2.5 MB');
});

test('index.html loads crit-repo-browse.js before app.js and crit-shortcuts registers Cmd/Ctrl+P', () => {
  const html = fs.readFileSync(path.join(__dirname, '..', 'index.html'), 'utf8');
  const rbIdx = html.indexOf("'crit-repo-browse.js'");
  const appIdx = html.indexOf("'app.js'");
  assert.ok(rbIdx > 0 && appIdx > rbIdx, 'crit-repo-browse.js must load before app.js');

  const viewGroup = shortcuts.groups.find(g => g.label === 'View');
  assert.ok(viewGroup, 'View shortcut group must exist');
  const quickOpen = viewGroup.shortcuts.find(s => s.binding === 'Cmd/Ctrl+P');
  assert.ok(quickOpen, 'Cmd/Ctrl+P shortcut must be registered in View group');
  assert.equal(quickOpen.fixed, true);
});

test('buildRepoTree and fuzzyFilter handle Object.prototype directory and file names', () => {
  const paths = [
    'src/constructor/index.js',
    'pkg/toString/valueOf.go',
    'hasOwnProperty/prototype/file.ts',
    'toString',
  ];
  const tree = repoBrowse.buildRepoTree(paths, {});
  assert.ok(tree.children['src/constructor'], 'expected src/constructor folder');
  assert.equal(tree.children['src/constructor'].files[0].path, 'src/constructor/index.js');
  assert.ok(tree.children['pkg/toString'], 'expected pkg/toString folder');
  assert.ok(tree.children['hasOwnProperty/prototype'], 'expected hasOwnProperty/prototype folder');

  const rootFile = tree.files.find(f => f.path === 'toString');
  assert.ok(rootFile, 'expected root toString file');
  assert.equal(rootFile.status, 'unchanged');
  assert.equal(rootFile.isChanged, false);

  const filtered = repoBrowse.fuzzyFilter(paths, '', { changedSet: {} });
  assert.equal(filtered.length, 4);
  assert.equal(filtered.every(r => r.score === 0), true);
});
