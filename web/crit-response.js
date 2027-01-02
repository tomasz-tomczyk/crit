// crit-response.js — the Finish review split control in the header, the
// Finish review dialog (Approve / Request changes / Comment plus an optional
// summary) and the response history list in the comments panel. Shared by
// code-review (app.js) and live-mode (live-mode.js).
//
// Reads: window.crit.commentCard (bot author unit) and
// window.crit.commentCardHelpers (relative time) when they are loaded.
// init() takes the mode's finish function and an open-comment getter, so this
// module does not know about uiState.
//
// The markup and class names are shared with crit-web's review page; keep
// index.html, setFinishButton and buildHistoryItem in step with it.
(function () {
  'use strict';

  var STATES = [
    { value: 'approved', label: 'Approve', hint: 'Ready to go', key: 'a', verb: 'approved' },
    { value: 'changes_requested', label: 'Request changes', hint: 'Must be fixed first', key: 'r', verb: 'requested changes' },
    { value: 'commented', label: 'Comment', hint: 'Feedback, no verdict', key: 'c', verb: 'commented' },
  ];

  var SVG_NS = 'http://www.w3.org/2000/svg';
  var INK = { class: 'crit-response-icon-ink', fill: 'none', 'stroke-width': '1.7', 'stroke-linecap': 'round' };
  var ICON_SHAPES = {
    approved: [
      ['circle', { cx: '8', cy: '8', r: '7', fill: 'currentColor' }],
      ['path', Object.assign({ d: 'M5 8.3l2 2 4-4.4', 'stroke-linejoin': 'round' }, INK)],
    ],
    changes_requested: [
      ['circle', { cx: '8', cy: '8', r: '7', fill: 'currentColor' }],
      ['path', Object.assign({ d: 'M5.6 5.6l4.8 4.8M10.4 5.6l-4.8 4.8' }, INK)],
    ],
    commented: [
      ['path', {
        d: 'M3 2.75h10A1.25 1.25 0 0 1 14.25 4v6.5A1.25 1.25 0 0 1 13 11.75H7.5L4.5 14v-2.25H3A1.25 1.25 0 0 1 1.75 10.5V4A1.25 1.25 0 0 1 3 2.75z',
        fill: 'none', stroke: 'currentColor', 'stroke-width': '1.5', 'stroke-linejoin': 'round',
      }],
    ],
  };

  function findState(value) {
    for (var i = 0; i < STATES.length; i++) {
      if (STATES[i].value === value) return STATES[i];
    }
    return null;
  }

  // stateLabel is the verdict label: "Approve", "Request changes", "Comment".
  function stateLabel(value) {
    var s = findState(value);
    return s ? s.label : String(value || '');
  }

  // describeResponse is the one-line text: "Ana approved round 3".
  function describeResponse(r) {
    var s = findState(r && r.state);
    var who = (r && r.author) || 'Reviewer';
    var verb = s ? s.verb : 'responded';
    var round = r && r.review_round >= 1 ? ' round ' + r.review_round : '';
    return who + ' ' + verb + round;
  }

  // defaultState matches the server's inference for a finish without a
  // state: approved when nothing is open, otherwise commented. Request
  // changes is never the default.
  function defaultState(pending) {
    return pending > 0 ? 'commented' : 'approved';
  }

  // canSend: Approve can always be sent; Comment and Request changes need an
  // open comment or a summary.
  function canSend(state, pending, body) {
    return state === 'approved' || pending > 0 || String(body || '').trim() !== '';
  }

  // isMac picks the key hint on the submit button (⌘↵ or Ctrl ↵).
  function isMac(nav) {
    var n = nav || {};
    return /Mac|iPhone|iPad|iPod/.test(n.platform || n.userAgent || '');
  }

  // newestFirst returns a copy of the responses, latest submission first.
  // Responses are stored oldest first, so a reverse keeps ties stable.
  function newestFirst(responses) {
    return (Array.isArray(responses) ? responses.slice() : []).reverse();
  }

  // finishHeading is the waiting dialog heading after a finish.
  function finishHeading(state, approved) {
    if (approved) return 'Approved';
    if (state === 'changes_requested') return 'Changes requested';
    return 'Review Complete';
  }

  // finishAnnouncement is the live-region text after a finish.
  function finishAnnouncement(state) {
    return 'Review finished: ' + stateLabel(state) + '. Waiting for agent.';
  }

  function buildIcon(state) {
    var svg = document.createElementNS(SVG_NS, 'svg');
    var attrs = { class: 'crit-response-icon', viewBox: '0 0 16 16', width: '16', height: '16', 'aria-hidden': 'true' };
    Object.keys(attrs).forEach(function (k) { svg.setAttribute(k, attrs[k]); });
    (ICON_SHAPES[state] || ICON_SHAPES.commented).forEach(function (shape) {
      var el = document.createElementNS(SVG_NS, shape[0]);
      Object.keys(shape[1]).forEach(function (k) { el.setAttribute(k, shape[1][k]); });
      svg.appendChild(el);
    });
    return svg;
  }

  function span(className, text) {
    var el = document.createElement('span');
    el.className = className;
    if (text != null) el.textContent = text;
    return el;
  }

  // ===== Header split control =====

  // setFinishButton renders the main half of the split control. opts:
  //   pending — open comments, shown in the count pill and used for the
  //             default verdict in the title.
  //   waiting — after a finish: "Waiting for agent" with a spinner, both
  //             halves aria-disabled (not disabled, so focus stays put).
  // A project-prompt warning (data-prompt-trust-title) wins over the title.
  function setFinishButton(btn, opts) {
    if (!btn) return;
    var o = opts || {};
    var pending = Math.max(0, o.pending | 0);
    var toggle = document.getElementById('responseToggle');
    var children = [];
    if (o.waiting) {
      var spinner = span('crit-response-spinner');
      spinner.setAttribute('aria-hidden', 'true');
      children.push(spinner, span('crit-response-button-label', 'Waiting for agent'));
    } else {
      children.push(span('crit-response-button-label', 'Finish review'));
      var counter = span('crit-response-counter', String(pending));
      counter.setAttribute('aria-hidden', 'true');
      counter.hidden = pending === 0;
      children.push(counter);
      if (pending > 0) {
        children.push(span('crit-sr-only', ', ' + pending + (pending === 1 ? ' pending comment' : ' pending comments')));
      }
    }
    btn.replaceChildren.apply(btn, children);
    // A re-render while a finish is sent (a panel refresh, an SSE update)
    // keeps the busy lock; setBusy(false) lifts it.
    btn.disabled = btn.getAttribute('aria-busy') === 'true';
    btn.classList.add('btn-primary');
    btn.dataset.finishTitle = o.waiting ? 'Waiting for agent' : 'Finish as ' + stateLabel(defaultState(pending));
    btn.title = btn.dataset.promptTrustTitle || btn.dataset.finishTitle;
    [btn, toggle].forEach(function (el) {
      if (!el) return;
      if (o.waiting) el.setAttribute('aria-disabled', 'true');
      else el.removeAttribute('aria-disabled');
    });
  }

  // ===== History list =====

  function buildHistoryItem(r) {
    var state = r.state || 'unknown';
    var li = document.createElement('li');
    li.className = 'crit-response-item crit-response-item--' + state;
    li.dataset.responseId = r.id || '';
    li.appendChild(buildIcon(state));

    var head = document.createElement('p');
    head.className = 'crit-response-item-head';
    var name = span('crit-author-name', r.author || 'Reviewer');
    var card = window.crit && window.crit.commentCard;
    if (card && card.appendAuthor) card.appendAuthor(head, r, name, '');
    else head.appendChild(name);
    // Spaces between the parts keep the text readable ("Ana approved
    // round 3"); the flex layout ignores them.
    function add(el) {
      head.appendChild(document.createTextNode(' '));
      head.appendChild(el);
    }

    var s = findState(r.state);
    add(span('crit-response-verb crit-response-verb--' + state, s ? s.verb : 'responded'));
    if (r.review_round >= 1) add(span('crit-response-round', 'round ' + r.review_round));

    if (r.origin === 'web') {
      var origin = span('crit-response-origin', 'via web');
      origin.title = 'Submitted on crit-web';
      add(origin);
    }

    if (r.submitted_at) {
      var time = document.createElement('time');
      time.className = 'crit-response-time';
      time.dateTime = r.submitted_at;
      time.title = new Date(r.submitted_at).toLocaleString();
      var helpers = window.crit && window.crit.commentCardHelpers;
      time.textContent = helpers ? helpers.formatTime(r.submitted_at) : r.submitted_at;
      add(time);
    }
    li.appendChild(head);

    if (r.body) {
      var body = document.createElement('p');
      body.className = 'crit-response-body';
      body.textContent = r.body;
      li.appendChild(body);
    }
    return li;
  }

  // renderHistory fills the history section, newest first, and hides it
  // when there are no responses yet.
  function renderHistory(section, responses) {
    if (!section) return;
    var list = section.querySelector('.crit-response-list');
    if (!list) return;
    var ordered = newestFirst(responses);
    list.replaceChildren.apply(list, ordered.map(buildHistoryItem));
    section.hidden = ordered.length === 0;
    var count = section.querySelector('.crit-response-history-count');
    if (count) count.textContent = String(ordered.length);
  }

  // loadHistory fetches GET /api/responses and renders it. Errors leave the
  // current list in place. Init, finish and comments-changed can all call it;
  // only the latest call renders, so a slow older answer cannot win.
  var historySeq = 0;
  async function loadHistory(section) {
    if (!section) return;
    var seq = ++historySeq;
    try {
      var resp = await fetch('/api/responses');
      if (!resp.ok) throw new Error('GET /api/responses: HTTP ' + resp.status);
      var list = await resp.json();
      if (seq !== historySeq) return;
      renderHistory(section, list);
    } catch (err) {
      console.warn('crit: loading responses failed', err);
    }
  }

  // ===== Finish dialog =====

  // mirrorDisabled keeps the caret in step with the main half when a mode
  // locks it ("Session complete" sets disabled and drops btn-primary).
  function mirrorDisabled(finishBtn, toggle) {
    function sync() {
      toggle.disabled = finishBtn.disabled;
      toggle.classList.toggle('btn-primary', finishBtn.classList.contains('btn-primary'));
    }
    sync();
    new MutationObserver(sync).observe(finishBtn, { attributes: true, attributeFilter: ['disabled', 'class'] });
  }

  function isInert(el) {
    return el.disabled || el.getAttribute('aria-disabled') === 'true';
  }

  // setBusy shows that a finish is being sent: both header halves and the
  // dialog's submit button are disabled with aria-busy. Turning it off
  // enables them again; the caller re-applies any lock it owns (a stopped
  // session).
  function setBusy(on) {
    ['finishBtn', 'responseToggle', 'responseSubmit'].forEach(function (id) {
      var el = document.getElementById(id);
      if (!el) return;
      el.disabled = !!on;
      if (on) el.setAttribute('aria-busy', 'true');
      else el.removeAttribute('aria-busy');
    });
  }

  // showFinishError is set by init: it opens the dialog with a message in
  // its error line. A toast would sit behind the modal dialog.
  var showFinishError = function () { return false; };
  // resetDraft is set by init: it clears the summary and the picked verdict
  // after a finish succeeds.
  var resetDraft = function () {};

  // init wires the Finish dialog. opts:
  //   onSubmit({state, body}) — the mode's finish; called after the dialog closes.
  //   getUnresolvedCount()    — open comments, for the default verdict.
  function init(opts) {
    var o = opts || {};
    var dialog = document.getElementById('responseDialog');
    var toggle = document.getElementById('responseToggle');
    var finishBtn = document.getElementById('finishBtn');
    if (!dialog || !toggle || !finishBtn || dialog.dataset.critBound) return;
    dialog.dataset.critBound = '1';
    var form = dialog.querySelector('form');
    var summary = dialog.querySelector('textarea');
    var error = dialog.querySelector('.crit-response-error');
    var emptyMessage = error.textContent.trim();
    var picked = false;

    mirrorDisabled(finishBtn, toggle);

    if (!isMac(navigator)) {
      dialog.querySelectorAll('.crit-response-mod').forEach(function (k) { k.textContent = 'Ctrl ↵'; });
    }

    function pending() {
      return typeof o.getUnresolvedCount === 'function' ? o.getUnresolvedCount() : 0;
    }
    function radioFor(value) {
      return form.querySelector('input[name="state"][value="' + value + '"]');
    }
    function checkedRadio() {
      return form.querySelector('input[name="state"]:checked');
    }
    function showError(message) {
      error.textContent = message || emptyMessage;
      error.hidden = false;
      summary.setAttribute('aria-invalid', 'true');
      summary.setAttribute('aria-describedby', error.id);
      summary.focus();
    }
    function clearError() {
      error.hidden = true;
      summary.removeAttribute('aria-invalid');
      summary.removeAttribute('aria-describedby');
    }

    function show() {
      if (!picked) {
        var radio = radioFor(defaultState(pending()));
        if (radio) radio.checked = true;
      }
      toggle.setAttribute('aria-expanded', 'true');
      if (!dialog.open) dialog.showModal();
    }

    function open() {
      if (isInert(toggle)) return;
      show();
      var checked = checkedRadio();
      if (checked) checked.focus();
    }

    // A failed finish reopens the dialog with the error, keeping the
    // verdict and summary the reader sent.
    showFinishError = function (message) {
      show();
      showError(message);
      return true;
    };

    toggle.addEventListener('click', open);
    dialog.addEventListener('close', function () {
      toggle.setAttribute('aria-expanded', 'false');
      toggle.focus();
    });
    dialog.querySelector('[data-response-close]').addEventListener('click', function () {
      dialog.close();
    });
    // A click on the backdrop (the dialog element itself) closes it.
    dialog.addEventListener('click', function (e) {
      if (e.target === dialog) dialog.close();
    });
    form.addEventListener('change', function (e) {
      if (e.target && e.target.name === 'state') {
        picked = true;
        clearError();
      }
    });
    summary.addEventListener('input', clearError);
    if (window.crit && window.crit.shared && window.crit.shared.attachMarkdownShortcuts) {
      window.crit.shared.attachMarkdownShortcuts(summary);
    }

    dialog.addEventListener('keydown', function (e) {
      // The page's own shortcuts (d deletes a comment) must not run under
      // the modal. Escape still closes it: that is the dialog's default action.
      e.stopPropagation();
      var target = e.target;
      if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) {
        e.preventDefault();
        form.requestSubmit();
        return;
      }
      if (e.key === 'Enter' && target && target.name === 'state' && !e.shiftKey && !e.altKey) {
        e.preventDefault();
        form.requestSubmit();
        return;
      }
      if (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey || target === summary) return;
      var key = String(e.key || '').toLowerCase();
      for (var i = 0; i < STATES.length; i++) {
        if (STATES[i].key !== key) continue;
        var radio = radioFor(STATES[i].value);
        if (!radio) return;
        e.preventDefault();
        radio.checked = true;
        radio.focus();
        picked = true;
        clearError();
        return;
      }
    });

    form.addEventListener('submit', function (e) {
      e.preventDefault();
      var checked = checkedRadio();
      if (!checked) return;
      var body = summary.value.trim();
      if (!canSend(checked.value, pending(), body)) {
        showError();
        return;
      }
      // The summary and the verdict stay until the finish succeeds
      // (resetDraft), so a failed send can be tried again as it was.
      dialog.close();
      clearError();
      if (typeof o.onSubmit === 'function') o.onSubmit({ state: checked.value, body: body });
    });

    resetDraft = function () {
      summary.value = '';
      picked = false;
      clearError();
      // A finish from elsewhere (crit-web) ends this draft: an open dialog
      // would submit an empty summary into a finished round.
      if (dialog.open) dialog.close();
    };
  }

  var api = {
    STATES: STATES,
    stateLabel: stateLabel,
    describeResponse: describeResponse,
    defaultState: defaultState,
    canSend: canSend,
    isMac: isMac,
    newestFirst: newestFirst,
    finishHeading: finishHeading,
    finishAnnouncement: finishAnnouncement,
    setFinishButton: setFinishButton,
    setBusy: setBusy,
    showFinishError: function (message) { return showFinishError(message); },
    resetDraft: function () { resetDraft(); },
    buildHistoryItem: buildHistoryItem,
    renderHistory: renderHistory,
    loadHistory: loadHistory,
    init: init,
  };
  if (typeof window !== 'undefined') {
    window.crit = window.crit || {};
    window.crit.response = api;
  }
  if (typeof module === 'object' && module.exports) {
    module.exports = api;
  }
})();
