// crit-response.js — the Finish review dialog (Comment / Approve / Request
// changes plus an optional summary) and the response history list in the
// comments panel. Shared by code-review (app.js) and live-mode (live-mode.js).
//
// Reads: nothing at load. init() takes the mode's finish function and an
// unresolved-count getter, so this module does not know about uiState.
//
// The markup is shared with crit-web (crit-response-* classes); keep the
// structure in index.html and buildHistoryItem in step with crit-web's
// review page.
(function () {
  'use strict';

  var STATES = [
    {
      value: 'commented',
      label: 'Comment',
      hint: 'Submit general feedback without explicit approval.',
      verb: 'commented',
    },
    {
      value: 'approved',
      label: 'Approve',
      hint: 'Give your approval. Open comments become last changes for the agent, with no new review round.',
      verb: 'approved',
    },
    {
      value: 'changes_requested',
      label: 'Request changes',
      hint: 'Feedback that must be addressed before approval.',
      verb: 'requested changes',
    },
  ];

  function findState(value) {
    for (var i = 0; i < STATES.length; i++) {
      if (STATES[i].value === value) return STATES[i];
    }
    return null;
  }

  // stateLabel is the button-style label: "Comment", "Approve", "Request changes".
  function stateLabel(value) {
    var s = findState(value);
    return s ? s.label : String(value || '');
  }

  // describeResponse is the one-line history text: "Ana approved round 3".
  function describeResponse(r) {
    var s = findState(r && r.state);
    var who = (r && r.author) || 'Reviewer';
    var verb = s ? s.verb : 'responded';
    var round = r && r.review_round >= 1 ? ' round ' + r.review_round : '';
    return who + ' ' + verb + round;
  }

  // defaultState matches the server's inference for a finish without a
  // state: approved when nothing is open, otherwise commented.
  function defaultState(unresolved) {
    return unresolved > 0 ? 'commented' : 'approved';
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

  // ===== History list =====

  function buildHistoryItem(r) {
    var li = document.createElement('li');
    li.className = 'crit-response-item crit-response-item--' + (r.state || 'unknown');
    li.dataset.responseId = r.id || '';

    var head = document.createElement('div');
    head.className = 'crit-response-item-head';

    var state = document.createElement('span');
    state.className = 'crit-response-state-badge crit-response-state-badge--' + (r.state || 'unknown');
    state.textContent = stateLabel(r.state);
    head.appendChild(state);

    var text = document.createElement('span');
    text.className = 'crit-response-item-text';
    text.textContent = describeResponse(r);
    head.appendChild(text);

    if (r.author_type === 'service_account' && window.crit && window.crit.commentCard) {
      window.crit.commentCard.appendBotBadge(head, r);
    }

    if (r.origin === 'web') {
      var origin = document.createElement('span');
      origin.className = 'crit-response-origin';
      origin.textContent = 'web';
      origin.title = 'Submitted on crit-web';
      head.appendChild(origin);
    }

    if (r.submitted_at) {
      var time = document.createElement('time');
      time.className = 'crit-response-time';
      time.dateTime = r.submitted_at;
      time.title = new Date(r.submitted_at).toLocaleString();
      var helpers = window.crit && window.crit.commentCardHelpers;
      time.textContent = helpers ? helpers.relativeTime(r.submitted_at) : r.submitted_at;
      head.appendChild(time);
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

  function selectedState(form) {
    var checked = form.querySelector('input[name="state"]:checked');
    return checked ? checked.value : '';
  }

  // mirrorDisabled keeps the dialog toggle in step with the Finish button,
  // which each mode disables while it waits for the agent.
  function mirrorDisabled(finishBtn, toggle) {
    function sync() {
      toggle.disabled = finishBtn.disabled;
      toggle.classList.toggle('btn-primary', finishBtn.classList.contains('btn-primary'));
    }
    sync();
    new MutationObserver(sync).observe(finishBtn, { attributes: true, attributeFilter: ['disabled', 'class'] });
  }

  // init wires the Finish dialog. opts:
  //   onSubmit({state, body}) — the mode's finish; called after the dialog closes.
  //   getUnresolvedCount()    — open comments, to preselect the default state.
  function init(opts) {
    var o = opts || {};
    var dialog = document.getElementById('responseDialog');
    var toggle = document.getElementById('responseToggle');
    var finishBtn = document.getElementById('finishBtn');
    if (!dialog || !toggle || !finishBtn || dialog.dataset.critBound) return;
    dialog.dataset.critBound = '1';
    var form = dialog.querySelector('form');
    var summary = dialog.querySelector('textarea');

    mirrorDisabled(finishBtn, toggle);

    function open() {
      if (toggle.disabled) return;
      var unresolved = typeof o.getUnresolvedCount === 'function' ? o.getUnresolvedCount() : 0;
      var radio = form.querySelector('input[name="state"][value="' + defaultState(unresolved) + '"]');
      if (radio) radio.checked = true;
      toggle.setAttribute('aria-expanded', 'true');
      dialog.showModal();
      summary.focus();
    }

    toggle.addEventListener('click', open);
    dialog.addEventListener('close', function () {
      toggle.setAttribute('aria-expanded', 'false');
    });
    dialog.querySelector('[data-response-cancel]').addEventListener('click', function () {
      dialog.close();
    });
    // A click on the backdrop (the dialog element itself) closes it.
    dialog.addEventListener('click', function (e) {
      if (e.target === dialog) dialog.close();
    });
    summary.addEventListener('keydown', function (e) {
      if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) {
        e.preventDefault();
        form.requestSubmit();
      }
    });
    form.addEventListener('submit', function (e) {
      e.preventDefault();
      var state = selectedState(form);
      if (!state) return;
      var body = summary.value.trim();
      dialog.close();
      summary.value = '';
      if (typeof o.onSubmit === 'function') o.onSubmit({ state: state, body: body });
    });
  }

  var api = {
    STATES: STATES,
    stateLabel: stateLabel,
    describeResponse: describeResponse,
    defaultState: defaultState,
    newestFirst: newestFirst,
    finishHeading: finishHeading,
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
