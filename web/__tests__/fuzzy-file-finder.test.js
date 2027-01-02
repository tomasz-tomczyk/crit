'use strict';
const { describe, it } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const appJs = fs.readFileSync(path.join(__dirname, '..', 'app.js'), 'utf8');
const indexHtml = fs.readFileSync(path.join(__dirname, '..', 'index.html'), 'utf8');

function extractFunction(name) {
  const start = appJs.indexOf(`function ${name}(`);
  assert.notEqual(start, -1, `${name} must exist in web/app.js`);
  const bodyStart = appJs.indexOf('{', start);
  let depth = 0;
  for (let i = bodyStart; i < appJs.length; i++) {
    if (appJs[i] === '{') depth++;
    if (appJs[i] === '}') {
      depth--;
      if (depth === 0) return appJs.slice(start, i + 1);
    }
  }
  throw new Error(`could not extract ${name}`);
}

const escapeHtml = (s) => String(s)
  .replace(/&/g, '&amp;')
  .replace(/</g, '&lt;')
  .replace(/>/g, '&gt;')
  .replace(/"/g, '&quot;');

const { fuzzyMatchPath, rankFuzzyFiles, highlightFuzzyRange } = new Function(
  'escapeHtml',
  [
    extractFunction('scoreFuzzySubsequence'),
    extractFunction('fuzzyMatchPath'),
    extractFunction('rankFuzzyFiles'),
    extractFunction('highlightFuzzyRange'),
    'return { fuzzyMatchPath, rankFuzzyFiles, highlightFuzzyRange };',
  ].join('\n\n')
)(escapeHtml);

describe('fuzzy file finder (#857)', () => {
  describe('fuzzyMatchPath', () => {
    it('matches empty or whitespace query with score 0 and no highlights', () => {
      assert.deepEqual(fuzzyMatchPath('', 'internal/vcs/git.go'), { score: 0, indices: [] });
      assert.deepEqual(fuzzyMatchPath('   ', 'web/app.js'), { score: 0, indices: [] });
    });

    it('matches case-insensitive subsequences across directory and filename', () => {
      const m = fuzzyMatchPath('ivgit', 'internal/vcs/git.go');
      assert.ok(m);
      assert.equal(m.indices.length, 5);
      const chars = m.indices.map((idx) => 'internal/vcs/git.go'[idx]).join('');
      assert.equal(chars, 'ivgit');
    });

    it('returns null when characters do not appear in order', () => {
      assert.equal(fuzzyMatchPath('zzz', 'internal/vcs/git.go'), null);
      assert.equal(fuzzyMatchPath('go.git', 'internal/vcs/git.go'), null);
    });

    it('prefers basename match over directory match when query appears in both', () => {
      const m = fuzzyMatchPath('git', 'internal/git/vcs/git.go');
      assert.ok(m);
      // Should highlight "git" inside basename "git.go" (indices 17, 18, 19), not directory "git"
      assert.deepEqual(m.indices, [17, 18, 19]);
    });
  });

  describe('rankFuzzyFiles', () => {
    it('preserves original order for empty query', () => {
      const list = [{ path: 'z.go' }, { path: 'a.go' }, { path: 'm.go' }];
      const ranked = rankFuzzyFiles('', list);
      assert.deepEqual(ranked.map((r) => r.file.path), ['z.go', 'a.go', 'm.go']);
    });

    it('ranks basename prefix matches ahead of directory or loose matches', () => {
      const list = [
        { path: 'docs/git-notes/overview.md' },
        { path: 'internal/vcs/my_git_helper.go' },
        { path: 'internal/vcs/git.go' },
        { path: 'web/app.js' },
      ];
      const ranked = rankFuzzyFiles('git', list);
      assert.deepEqual(ranked.map((r) => r.file.path), [
        'internal/vcs/git.go',
        'internal/vcs/my_git_helper.go',
        'docs/git-notes/overview.md',
      ]);
    });

    it('scores camelCase and word-boundary matches cleanly', () => {
      const list = [
        { path: 'web/some_other_file.js' },
        { path: 'web/crit-comment-form.js' },
        { path: 'web/concat_c_foo.js' },
      ];
      const ranked = rankFuzzyFiles('ccf', list);
      assert.equal(ranked[0].file.path, 'web/crit-comment-form.js');
    });
  });

  describe('highlightFuzzyRange', () => {
    it('merges consecutive matched characters into a single <mark> tag', () => {
      assert.equal(highlightFuzzyRange('git.go', [13, 14, 15], 13), '<mark>git</mark>.go');
      assert.equal(highlightFuzzyRange('git.go', [13, 15], 13), '<mark>g</mark>i<mark>t</mark>.go');
    });

    it('escapes HTML characters inside and outside matched spans', () => {
      assert.equal(highlightFuzzyRange('<a&b>.js', [0, 1, 2], 0), '<mark>&lt;a&amp;</mark>b&gt;.js');
    });

    it('leaves text unhighlighted when indices fall outside the slice offset', () => {
      assert.equal(highlightFuzzyRange('internal/vcs', [13, 14, 15], 0), 'internal/vcs');
    });
  });

  describe('UI and shortcut wiring', () => {
    it('index.html defines file finder dialog and accessible search button', () => {
      assert.match(indexHtml, /id="fileFinderDialog"/);
      assert.match(indexHtml, /id="fileFinderInput"/);
      assert.match(indexHtml, /id="fileFinderList"/);
      assert.match(indexHtml, /id="fileTreeSearchBtn"[^>]*aria-label=/);
    });

    it('crit-shortcuts.js documents Cmd/Ctrl+P', () => {
      const shortcutsSrc = fs.readFileSync(path.join(__dirname, '..', 'crit-shortcuts.js'), 'utf8');
      assert.match(shortcutsSrc, /Cmd\/Ctrl\+P/);
    });
  });
});
