// crit-repo-browse.js — pure helpers for browsing tracked repository files
// (All files tree construction, fuzzy quick-open matching, byte-size formatting).
//
// Reads: nothing (pure module, no DOM dependencies).
// Exposes: window.crit.repoBrowse (and module.exports for Node.js tests).
(function () {
  'use strict';

  var sharedPathCompare = typeof window !== 'undefined' && window.crit && window.crit.shared && window.crit.shared.pathCompare;
  function pathCompare(a, b) {
    if (sharedPathCompare) return sharedPathCompare(a, b);
    return a < b ? -1 : a > b ? 1 : 0;
  }

  function hasOwn(obj, key) {
    return !!obj && Object.prototype.hasOwnProperty.call(obj, key);
  }

  // Build a nested directory tree from tracked repo paths plus a map of
  // changed/session file metadata keyed by path:
  //   changedMap[path] = { status, viewed, commentCount, isChanged }
  //
  // Each node has { name, children: Object<string, node>, files: Array, hasChanged: boolean }.
  function buildRepoTree(allPaths, changedMap) {
    var root = { name: '', children: Object.create(null), files: [], hasChanged: false };
    var map = changedMap || null;
    var list = Array.isArray(allPaths) ? allPaths : [];

    for (var i = 0; i < list.length; i++) {
      var p = list[i];
      if (!p) continue;
      var parts = p.split('/');
      var node = root;
      for (var j = 0; j < parts.length - 1; j++) {
        var dir = parts[j];
        if (!node.children[dir]) {
          node.children[dir] = { name: dir, children: Object.create(null), files: [], hasChanged: false };
        }
        node = node.children[dir];
      }
      var info = hasOwn(map, p) ? map[p] : null;
      var isChanged = !!(info && info.isChanged);
      node.files.push({
        path: p,
        status: info ? info.status : 'unchanged',
        isChanged: isChanged,
        viewed: !!(info && info.viewed),
        commentCount: (info && info.commentCount) || 0,
      });
    }

    markHasChanged(root);
    return collapseRepoTreePrefixes(root);
  }

  function markHasChanged(node) {
    var changed = false;
    for (var i = 0; i < node.files.length; i++) {
      if (node.files[i].isChanged || node.files[i].commentCount > 0) {
        changed = true;
      }
    }
    var dirs = Object.keys(node.children);
    for (var d = 0; d < dirs.length; d++) {
      if (markHasChanged(node.children[dirs[d]])) {
        changed = true;
      }
    }
    node.hasChanged = changed;
    return changed;
  }

  // Collapse chains of single-child directories ("a" -> "b" -> "c" => "a/b/c")
  // matching Crit's changed-files tree behavior.
  function collapseRepoTreePrefixes(node) {
    var collapsed = {
      name: node.name,
      children: Object.create(null),
      files: node.files.slice().sort(function (a, b) { return pathCompare(a.path, b.path); }),
      hasChanged: !!node.hasChanged,
    };
    var dirs = Object.keys(node.children);
    for (var i = 0; i < dirs.length; i++) {
      var key = dirs[i];
      var child = node.children[key];
      var mergedKey = key;
      while (child.files.length === 0 && Object.keys(child.children).length === 1) {
        var only = Object.keys(child.children)[0];
        mergedKey = mergedKey + '/' + only;
        child = child.children[only];
      }
      collapsed.children[mergedKey] = collapseRepoTreePrefixes(child);
    }
    return collapsed;
  }

  function isBoundary(str, idx) {
    if (idx === 0) return true;
    var prev = str[idx - 1];
    if (prev === '/' || prev === '_' || prev === '-' || prev === '.' || prev === ' ') return true;
    var ch = str[idx];
    return prev >= 'a' && prev <= 'z' && ch >= 'A' && ch <= 'Z';
  }

  // Fuzzy-score a query against a file path.
  // Returns { score, indices } or null when query does not match.
  // Prefers:
  //   - exact/prefix basename match
  //   - contiguous character runs
  //   - word/path-segment/camelCase boundary matches
  //   - shorter paths on ties
  function fuzzyMatch(query, target) {
    if (!query) return { score: 0, indices: [] };
    var q = String(query).trim().toLowerCase();
    if (!q) return { score: 0, indices: [] };
    var t = String(target || '');
    var tl = t.toLowerCase();
    var slashIdx = t.lastIndexOf('/');
    var baseStart = slashIdx + 1;

    // Fast subsequence check & greedy match favoring basename and boundaries.
    var indices = [];
    var qi = 0;
    var ti = 0;

    // First try matching completely inside the basename for a higher score.
    var baseIndices = matchRange(q, t, tl, baseStart);
    if (baseIndices) {
      indices = baseIndices;
    } else {
      while (qi < q.length && ti < tl.length) {
        if (tl[ti] === q[qi]) {
          indices.push(ti);
          qi++;
        }
        ti++;
      }
      if (qi < q.length) return null;
    }

    var score = 0;
    var consecutive = 0;
    for (var i = 0; i < indices.length; i++) {
      var pos = indices[i];
      score += 10;
      if (pos >= baseStart) score += 8;
      if (isBoundary(t, pos)) score += 12;
      if (i > 0 && pos === indices[i - 1] + 1) {
        consecutive++;
        score += 15 + consecutive * 3;
      } else {
        consecutive = 0;
        if (i > 0) score -= Math.min(8, pos - indices[i - 1] - 1);
      }
    }

    // Bonus for exact basename prefix or exact basename match.
    var baseLower = tl.slice(baseStart);
    if (baseLower === q) score += 120;
    else if (baseLower.indexOf(q) === 0) score += 60;
    else if (baseLower.indexOf(q) !== -1) score += 25;

    // Slight preference for shorter paths on equal match quality.
    score -= t.length * 0.15;

    return { score: score, indices: indices };
  }

  function matchRange(q, target, targetLower, startIdx) {
    var indices = [];
    var qi = 0;
    for (var ti = startIdx; ti < targetLower.length && qi < q.length; ti++) {
      if (targetLower[ti] === q[qi]) {
        indices.push(ti);
        qi++;
      }
    }
    return qi === q.length ? indices : null;
  }

  // Filter and rank paths for the quick-open palette.
  // opts: { limit, changedSet }
  // When query is empty, returns changed files first, then remaining paths
  // alphabetically up to limit.
  function fuzzyFilter(paths, query, opts) {
    var o = opts || {};
    var limit = o.limit || 50;
    var changedSet = o.changedSet || null;
    var list = Array.isArray(paths) ? paths : [];
    var q = String(query || '').trim();

    if (!q) {
      var changed = [];
      var rest = [];
      for (var i = 0; i < list.length; i++) {
        var p = list[i];
        if (hasOwn(changedSet, p) && changedSet[p]) changed.push({ path: p, score: 1, indices: [] });
        else rest.push({ path: p, score: 0, indices: [] });
      }
      return changed.concat(rest).slice(0, limit);
    }

    var matches = [];
    for (var j = 0; j < list.length; j++) {
      var pathStr = list[j];
      var m = fuzzyMatch(q, pathStr);
      if (!m) continue;
      // Gentle boost for files already in the active diff.
      var boost = hasOwn(changedSet, pathStr) && changedSet[pathStr] ? 6 : 0;
      matches.push({ path: pathStr, score: m.score + boost, indices: m.indices });
    }

    matches.sort(function (a, b) {
      if (b.score !== a.score) return b.score - a.score;
      return pathCompare(a.path, b.path);
    });

    return matches.slice(0, limit);
  }

  // Human-readable byte size for oversized-file notices.
  function formatByteSize(bytes) {
    var n = Number(bytes) || 0;
    if (n < 1024) return n + ' B';
    if (n < 1024 * 1024) return (n / 1024).toFixed(1).replace(/\.0$/, '') + ' KB';
    return (n / (1024 * 1024)).toFixed(1).replace(/\.0$/, '') + ' MB';
  }

  var api = {
    buildRepoTree: buildRepoTree,
    fuzzyMatch: fuzzyMatch,
    fuzzyFilter: fuzzyFilter,
    formatByteSize: formatByteSize,
  };

  if (typeof window !== 'undefined') {
    window.crit = window.crit || {};
    window.crit.repoBrowse = api;
  }
  if (typeof module === 'object' && module.exports) {
    module.exports = api;
  }
})();
